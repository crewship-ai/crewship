package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

// chatStartKeyRetention is how long a first-send key is kept. A key only
// matters while its client may still retry the same Send — a double click, a
// lost answer, a retry after a failed file — which is seconds to hours. A
// week covers a laptop closed mid-send over a long weekend.
const chatStartKeyRetention = 7 * 24 * time.Hour

// chatStartRetentionInterval: the pass is two indexed statements and a short
// loop, and nothing a person sees depends on its timing.
const chatStartRetentionInterval = time.Hour

// chatStartRetentionBatch bounds one pass's abandoned-chat deletes. A var so tests can shrink it.
var chatStartRetentionBatch = 200

// StartChatStartRetention expires first-send keys — once now, then every
// interval until ctx is done. The same shape as StartAttachmentBlobGC.
func StartChatStartRetention(ctx context.Context, db *sql.DB, logger *slog.Logger, storageRoot string, interval time.Duration) {
	if db == nil {
		return
	}
	if interval <= 0 {
		interval = chatStartRetentionInterval
	}
	done := beginBackgroundWork()
	go func() {
		defer done()
		runChatStartRetentionPass(ctx, db, logger, storageRoot)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				runChatStartRetentionPass(ctx, db, logger, storageRoot)
			}
		}
	}()
}

func runChatStartRetentionPass(ctx context.Context, db *sql.DB, logger *slog.Logger, storageRoot string) {
	wr, err := quiesce.EnterWait(ctx)
	if err != nil {
		return
	}
	defer wr.Leave()
	if _, _, err := expireChatStartRequests(wr.Context(), db, logger, storageRoot, chatStartKeyRetention, time.Now()); err != nil {
		logger.Warn("chat start retention pass failed", "error", err)
	}
	// Chat send receipts have their own retention window and keep nonterminal work.
	if _, err := chatqueue.ExpireAcceptedSends(wr.Context(), db, time.Now().Add(-chatqueue.AcceptanceRetention)); err != nil {
		logger.Warn("chat send acceptance retention pass failed", "error", err)
	}
}

// expireChatStartRequests uses the receipt window for accepted keys and the
// shorter retention argument for abandoned first-send drafts.
//
// A key whose chat got its first message, or whose first message was queued
// (the person was told so and the chat is listed), is simply deleted: the
// chat is an ordinary chat and stays. A key whose chat never got one is an abandoned
// Send (a file or the workbook import failed and the person left): that chat
// was never shown (chatStartVisibleSQL) and holds nothing the person sent, so
// it goes with its key, together with its stored files. A chat that turns
// out to hold anything else — a message after all, a delegation, private
// artifact provenance, any row whose foreign key does not cascade — is left
// alone with its key, marked skipped, and a later pass looks again after the
// chats it has not tried yet: candidates are read never-skipped first, then
// least recently skipped, so refused chats cannot fill every batch.
func expireChatStartRequests(ctx context.Context, db *sql.DB, logger *slog.Logger, storageRoot string, retention time.Duration, now time.Time) (expired, abandoned int, err error) {
	cutoff := now.UTC().Add(-retention).Format("2006-01-02T15:04:05.000Z")
	acceptedCutoff := now.UTC().Add(-chatqueue.AcceptanceRetention).Format("2006-01-02T15:04:05.000Z")
	res, err := db.ExecContext(ctx, `DELETE FROM chat_start_requests AS s
		WHERE s.created_at < ?
		  AND (s.message_id IS NOT NULL OR s.queued_item_id IS NOT NULL
		       OR EXISTS (SELECT 1 FROM conversation_messages m WHERE m.session_id = s.chat_id))
		  AND NOT EXISTS (SELECT 1 FROM chat_queued_messages q WHERE q.chat_id = s.chat_id)
		  AND NOT EXISTS (SELECT 1 FROM chat_credential_waits c WHERE c.chat_id = s.chat_id)
		  AND NOT EXISTS (
		      SELECT 1 FROM work_items w
		      WHERE w.session_id != '' AND w.session_id = s.chat_id AND w.source = 'chat'
		        AND w.terminal_at IS NULL)
		  AND NOT EXISTS (
		      SELECT 1 FROM chat_send_acceptances a
		      WHERE a.chat_id = s.chat_id
		        AND (a.message_id = s.message_id OR a.queued_item_id = s.queued_item_id
		             OR (s.message_id IS NULL AND s.queued_item_id IS NULL)))`, acceptedCutoff)
	if err != nil {
		return 0, 0, err
	}
	n, _ := res.RowsAffected()
	expired = int(n)

	rows, err := db.QueryContext(ctx, `
		SELECT s.chat_id, c.workspace_id, a.crew_id, a.slug
		FROM chat_start_requests s
		JOIN chats c ON c.id = s.chat_id
		LEFT JOIN agents a ON a.id = c.agent_id
		WHERE s.created_at < ? AND s.message_id IS NULL AND s.queued_item_id IS NULL
		  AND NOT EXISTS (SELECT 1 FROM conversation_messages m WHERE m.session_id = s.chat_id)
		  AND NOT EXISTS (SELECT 1 FROM chat_send_acceptances a WHERE a.chat_id = s.chat_id)
		  AND NOT EXISTS (SELECT 1 FROM chat_queued_messages q WHERE q.chat_id = s.chat_id)
		  AND NOT EXISTS (SELECT 1 FROM chat_credential_waits c WHERE c.chat_id = s.chat_id)
		  AND NOT EXISTS (
		      SELECT 1 FROM work_items w WHERE w.session_id != '' AND w.session_id = s.chat_id
		      AND w.source = 'chat' AND w.terminal_at IS NULL)
		ORDER BY COALESCE(s.retention_skipped_at, ''), s.created_at, s.chat_id
		LIMIT ?`, cutoff, chatStartRetentionBatch)
	if err != nil {
		return expired, 0, err
	}
	type candidate struct {
		chatID, workspaceID string
		crewID, slug        sql.NullString
	}
	var found []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.chatID, &c.workspaceID, &c.crewID, &c.slug); err != nil {
			_ = rows.Close()
			return expired, 0, err
		}
		found = append(found, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return expired, 0, err
	}
	if err := rows.Close(); err != nil {
		return expired, 0, err
	}
	for _, c := range found {
		ok, blobDigests, err := deleteAbandonedStartChat(ctx, db, c.workspaceID, c.chatID, cutoff)
		if err != nil {
			logger.Warn("chat start retention: keep abandoned chat", "chat_id", c.chatID, "error", err)
		}
		if err != nil || !ok {
			// Refused (in use, or changed under the lock): move it behind
			// the rest so the next pass reaches the chats after it.
			if _, serr := db.ExecContext(ctx, `UPDATE chat_start_requests SET retention_skipped_at = ? WHERE chat_id = ?`,
				now.UTC().Format("2006-01-02T15:04:05.000Z"), c.chatID); serr != nil {
				logger.Warn("chat start retention: mark skipped", "chat_id", c.chatID, "error", serr)
			}
			continue
		}
		{
			abandoned++
			removeChatAttachmentDir(storageRoot, logger, c.crewID, c.slug, c.chatID)
			reclaimAttachmentDigests(ctx, db, logger, storageRoot, c.workspaceID, blobDigests)
		}
	}
	return expired, abandoned, nil
}

var errAbandonedChatInUse = errors.New("chat is in use")

// deleteAbandonedStartChat deletes one never-sent chat in a transaction that
// re-checks, under the write lock, that it is still never-sent and still
// abandoned. The key goes by its ON DELETE CASCADE, and so do its attachment
// rows; the digests of its blob-stored attachments are returned so the caller
// can reclaim their blobs after the commit.
func deleteAbandonedStartChat(ctx context.Context, db *sql.DB, workspaceID, chatID, cutoff string) (bool, []string, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var still bool
	if err := tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM chat_start_requests WHERE chat_id = ? AND created_at < ? AND message_id IS NULL AND queued_item_id IS NULL)
		AND NOT EXISTS (SELECT 1 FROM chat_start_requests WHERE chat_id = ? AND (created_at >= ? OR message_id IS NOT NULL OR queued_item_id IS NOT NULL))
		AND NOT EXISTS (SELECT 1 FROM conversation_messages WHERE session_id = ?)
		AND NOT EXISTS (SELECT 1 FROM assignments WHERE chat_id = ?)
		AND NOT EXISTS (SELECT 1 FROM chat_send_acceptances WHERE chat_id = ?)
		AND NOT EXISTS (SELECT 1 FROM chat_queued_messages WHERE chat_id = ?)
		AND NOT EXISTS (SELECT 1 FROM chat_credential_waits WHERE chat_id = ?)
		AND NOT EXISTS (
		    SELECT 1 FROM work_items WHERE session_id != '' AND session_id = ?
		    AND source = 'chat' AND terminal_at IS NULL)`,
		chatID, cutoff, chatID, cutoff, chatID, chatID, chatID, chatID, chatID, chatID).Scan(&still); err != nil {
		return false, nil, err
	}
	if !still {
		return false, nil, nil
	}
	private, err := chataudience.ResolvePrivateArtifactContext(ctx, tx, workspaceID, chatID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if errors.Is(err, chataudience.ErrPrivateArtifactContext) || (err == nil && private.Sealed) {
		return false, nil, errAbandonedChatInUse
	}
	if err != nil {
		return false, nil, err
	}
	digests, err := chatAttachmentBlobDigests(ctx, tx, workspaceID, chatID)
	if err != nil {
		return false, nil, err
	}
	for _, q := range []string{
		`DELETE FROM chat_read_cursors WHERE chat_id = ?`,
		`DELETE FROM chats WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, chatID); err != nil {
			return false, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, nil, err
	}
	return true, digests, nil
}
