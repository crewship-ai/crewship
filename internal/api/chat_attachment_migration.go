package api

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Moving chat attachments uploaded before the blob store out of the agent's
// output tree (stage C2).
//
// A chat attachment stored as `output` lives in the crew container's /output
// mount, which every run of every agent of the crew can read. New uploads go
// to the content-addressed blob store; this moves the old ones there too, one
// workspace at a time, on an administrator's explicit request.
//
// It only ever COPIES. The file in the agent's tree is left where it is:
// removing those files is a separate step, approved on its own, once the copy
// has been verified on real data. Until then an old message that names the
// /output path still finds its file.
//
// A row moves only when every check holds:
//
//   - its storage key is exactly <crew>/<agent>/attachments/<chat>/<id>/<file>
//     for the chat's current agent, the id is the row's and the file name is
//     the row's, so the reference old messages carry
//     (attachments/<chat>/<id>/<file>) resolves to the blob row afterwards;
//   - the bytes read from the tree have the row's size and sha256;
//   - the blob, read back after it is written, has the same sha256;
//   - the row is still the same stored output row when it is switched.
//
// Anything else is reported with a reason and left as it was.

const (
	chatAttachmentMigrationDefaultLimit = 100
	chatAttachmentMigrationMaxLimit     = 500
	chatAttachmentMigrationMaxReported  = 200
)

// Reasons a row was not moved.
const (
	migrationSkipAgentGone    = "agent_gone"
	migrationSkipLayout       = "layout"
	migrationSkipMissing      = "missing"
	migrationSkipHashMismatch = "hash_mismatch"
	migrationSkipBlobVerify   = "blob_verify_failed"
	migrationSkipChanged      = "changed"
	migrationSkipReadFailed   = "read_failed"
	migrationSkipStoreFailed  = "store_failed"
	migrationSkipTooLarge     = "too_large"
	migrationSkipBadDigest    = "bad_digest"
	migrationOutcomeMoved     = "moved"
	migrationOutcomeWouldMove = "would_move"
)

// chatAttachmentMigrationBeforeSwitch, when set by a test, runs after the
// blob is written and verified and before the row is switched.
var chatAttachmentMigrationBeforeSwitch func(attachmentID string)

type chatAttachmentMigrationSkip struct {
	ID     string `json:"id"`
	ChatID string `json:"chat_id"`
	Reason string `json:"reason"`
}

type chatAttachmentMigrationResult struct {
	DryRun bool `json:"dry_run"`
	// Examined is the number of output rows looked at in this call.
	Examined int `json:"examined"`
	// Moved (or, in a dry run, WouldMove) rows passed every check.
	Moved     int `json:"moved"`
	WouldMove int `json:"would_move"`
	// Skipped counts the rows left as they were, by reason.
	Skipped map[string]int `json:"skipped"`
	// Remaining is the number of stored output chat rows in the workspace
	// after this call, including the skipped ones.
	Remaining int `json:"remaining"`
	// Rows lists the skipped rows (at most 200), so each can be looked at.
	Rows       []chatAttachmentMigrationSkip `json:"rows"`
	DurationMs int64                         `json:"duration_ms"`
	// NextAfter is the last row examined when the batch was full: pass it as
	// `after` to examine the rows behind it. Empty when the call reached the
	// end of the workspace's output rows.
	NextAfter string `json:"next_after"`
}

type chatOutputRow struct {
	id, chatID, filename, storageKey, digest string
	size                                     int64
	crewID, slug                             sql.NullString
}

// MigrateChatAttachmentsToBlobs handles
// POST /api/v1/admin/attachments/chat-blob-migration.
//
// It examines up to `limit` stored output chat rows of the caller's workspace,
// oldest first, starting behind the row named by `after` when given.
// `dry_run` defaults to true: a dry run reads and checks every file exactly as
// a real run would and writes nothing. Rows that were skipped stay `output`.
// A full batch returns `next_after`, so rows that are always skipped (a
// deleted agent, an old layout) cannot hide the rows behind them; a call
// without `after` starts from the oldest again.
func (h *ProxyHandler) MigrateChatAttachmentsToBlobs(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusBadRequest, "workspace required")
		return
	}
	if h.storagePath == "" {
		replyError(w, http.StatusServiceUnavailable, "Attachment storage is not configured on this instance")
		return
	}
	q := r.URL.Query()
	dryRun := true
	if raw := strings.TrimSpace(q.Get("dry_run")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			replyError(w, http.StatusBadRequest, "dry_run must be true or false")
			return
		}
		dryRun = v
	}
	limit := chatAttachmentMigrationDefaultLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > chatAttachmentMigrationMaxLimit {
			replyError(w, http.StatusBadRequest, fmt.Sprintf("limit must be between 1 and %d", chatAttachmentMigrationMaxLimit))
			return
		}
		limit = v
	}

	after := strings.TrimSpace(q.Get("after"))
	if after != "" {
		// A cursor that names nothing would silently start over.
		var known int
		if err := h.db.QueryRowContext(r.Context(), `SELECT count(*) FROM attachments WHERE id = ? AND workspace_id = ?`,
			after, workspaceID).Scan(&known); err != nil {
			replyInternalError(w, h.logger, "look up the migration cursor", err)
			return
		}
		if known == 0 {
			replyError(w, http.StatusBadRequest, "after does not name an attachment of this workspace; start again without it")
			return
		}
	}

	started := time.Now()
	rows, err := h.chatOutputRows(r.Context(), workspaceID, after, limit)
	if err != nil {
		replyInternalError(w, h.logger, "list chat output attachments", err)
		return
	}
	res := chatAttachmentMigrationResult{DryRun: dryRun, Skipped: map[string]int{}, Rows: []chatAttachmentMigrationSkip{}}
	for _, row := range rows {
		if err := r.Context().Err(); err != nil {
			break
		}
		res.Examined++
		outcome := h.migrateChatOutputRow(r.Context(), workspaceID, row, dryRun)
		switch outcome {
		case migrationOutcomeMoved:
			res.Moved++
		case migrationOutcomeWouldMove:
			res.WouldMove++
		default:
			res.Skipped[outcome]++
			if len(res.Rows) < chatAttachmentMigrationMaxReported {
				res.Rows = append(res.Rows, chatAttachmentMigrationSkip{ID: row.id, ChatID: row.chatID, Reason: outcome})
			}
		}
	}
	if err := h.db.QueryRowContext(r.Context(), `SELECT count(*) FROM attachments
		WHERE workspace_id = ? AND owner_type = ? AND storage = ? AND state = ?`,
		workspaceID, string(attachmentOwnerChat), attachmentStorageOutput, attachmentStateStored).Scan(&res.Remaining); err != nil {
		replyInternalError(w, h.logger, "count chat output attachments", err)
		return
	}
	if len(rows) == limit && res.Examined == limit {
		res.NextAfter = rows[len(rows)-1].id
	}
	res.DurationMs = time.Since(started).Milliseconds()
	h.logger.Info("chat attachment blob migration",
		"workspace_id", workspaceID, "dry_run", dryRun, "examined", res.Examined,
		"moved", res.Moved, "would_move", res.WouldMove, "skipped", res.Skipped,
		"remaining", res.Remaining, "duration_ms", res.DurationMs)
	writeJSON(w, http.StatusOK, res)
}

// chatOutputRows lists the workspace's stored output chat rows in
// (created_at, id) order, behind the row `after` when it is given. The cursor
// row is looked up by id alone, so it keeps working after that row moved to
// the blob store. The caller has checked that it exists.
func (h *ProxyHandler) chatOutputRows(ctx context.Context, workspaceID, after string, limit int) ([]chatOutputRow, error) {
	rs, err := h.db.QueryContext(ctx, `
		WITH cursor AS (
			SELECT created_at, id FROM attachments WHERE id = ? AND workspace_id = ?
		)
		SELECT a.id, a.chat_id, a.filename, a.storage_key, a.sha256, a.size_bytes, ag.crew_id, ag.slug
		FROM attachments a
		LEFT JOIN chats c ON c.id = a.chat_id AND c.workspace_id = a.workspace_id
		LEFT JOIN agents ag ON ag.id = c.agent_id AND ag.workspace_id = a.workspace_id AND ag.deleted_at IS NULL
		LEFT JOIN cursor cur ON 1 = 1
		WHERE a.workspace_id = ? AND a.owner_type = ? AND a.storage = ? AND a.state = ?
		  AND (cur.id IS NULL OR a.created_at > cur.created_at OR (a.created_at = cur.created_at AND a.id > cur.id))
		ORDER BY a.created_at, a.id
		LIMIT ?`,
		after, workspaceID,
		workspaceID, string(attachmentOwnerChat), attachmentStorageOutput, attachmentStateStored, limit)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var out []chatOutputRow
	for rs.Next() {
		var row chatOutputRow
		var chatID sql.NullString
		if err := rs.Scan(&row.id, &chatID, &row.filename, &row.storageKey, &row.digest, &row.size, &row.crewID, &row.slug); err != nil {
			return nil, err
		}
		row.chatID = chatID.String
		out = append(out, row)
	}
	return out, rs.Err()
}

// migrateChatOutputRow moves one row and returns its outcome.
func (h *ProxyHandler) migrateChatOutputRow(ctx context.Context, workspaceID string, row chatOutputRow, dryRun bool) string {
	if !row.crewID.Valid || !row.slug.Valid || row.crewID.String == "" || row.slug.String == "" || row.chatID == "" {
		return migrationSkipAgentGone
	}
	scope := chatAttachmentScope{crewID: row.crewID.String, slug: row.slug.String}
	if !chatOutputKeyMigratable(row, scope) {
		return migrationSkipLayout
	}
	if !isAttachmentDigest(row.digest) {
		return migrationSkipBadDigest
	}
	if row.size < 0 || row.size > maxChatAttachmentBytes {
		return migrationSkipTooLarge
	}

	data, outcome := h.readChatOutputFile(ctx, scope.crewID, row.storageKey)
	if outcome != "" {
		return outcome
	}
	if int64(len(data)) != row.size || attachmentDigest(data) != row.digest {
		return migrationSkipHashMismatch
	}
	if dryRun {
		return migrationOutcomeWouldMove
	}

	// The blob write, the read-back and the switch run under the blob's lock,
	// so a concurrent refcounted unlink of the same bytes cannot remove the
	// blob between the write and the row naming it.
	unlock := lockAttachmentBlob(workspaceID, row.digest)
	switched := false
	defer func() {
		unlock()
		if !switched {
			unlinkAttachmentBlobIfUnreferenced(context.WithoutCancel(ctx), h.db, h.logger, h.storagePath, workspaceID, row.digest)
		}
	}()
	if _, _, err := storeAttachmentBlob(h.storagePath, workspaceID, data); err != nil {
		h.logger.Warn("chat attachment migration: write blob", "attachment_id", row.id, "error", err)
		return migrationSkipStoreFailed
	}
	back, err := readAttachmentBlobUpTo(h.storagePath, workspaceID, row.digest, maxChatAttachmentBytes)
	if err != nil || int64(len(back)) != row.size || attachmentDigest(back) != row.digest {
		return migrationSkipBlobVerify
	}
	if chatAttachmentMigrationBeforeSwitch != nil {
		chatAttachmentMigrationBeforeSwitch(row.id)
	}
	// legacy_output_key keeps where the copy in the tree is, so deleting the
	// attachment later removes that copy as well.
	res, err := h.db.ExecContext(ctx, `UPDATE attachments SET storage = ?, storage_key = ?, legacy_output_key = ?
		WHERE id = ? AND workspace_id = ? AND owner_type = ? AND chat_id = ?
		  AND storage = ? AND state = ? AND storage_key = ? AND sha256 = ? AND filename = ?`,
		attachmentStorageBlob, attachmentStorageKey(workspaceID, row.digest), row.storageKey,
		row.id, workspaceID, string(attachmentOwnerChat), row.chatID,
		attachmentStorageOutput, attachmentStateStored, row.storageKey, row.digest, row.filename)
	if err != nil {
		h.logger.Warn("chat attachment migration: switch row", "attachment_id", row.id, "error", err)
		return migrationSkipStoreFailed
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return migrationSkipChanged
	}
	switched = true
	return migrationOutcomeMoved
}

// chatOutputKeyMigratable: the key is exactly the chat's current agent's
// <crew>/<agent>/attachments/<chat>/<id>/<file>, with the row's id and file
// name, so the reference old messages carry still names this row as a blob.
// Two-segment keys from before the id segment, and keys left under another
// crew or agent name, stay where they are.
func chatOutputKeyMigratable(row chatOutputRow, scope chatAttachmentScope) bool {
	if !chatAttachmentKeyInChat(row.storageKey, row.chatID, scope) {
		return false
	}
	want := scope.crewID + "/" + scope.slug + "/attachments/" + row.chatID + "/" + row.id + "/" + row.filename
	return row.storageKey == want && !strings.Contains(row.filename, "/")
}

// readChatOutputFile reads one file of the agent's tree through crewshipd,
// bounded by the attachment ceiling. It returns an outcome when it could not.
func (h *ProxyHandler) readChatOutputFile(ctx context.Context, crewID, storageKey string) ([]byte, string) {
	resp, err := h.ipcGet(ctx, fmt.Sprintf("/crews/%s/files/download?path=%s", url.PathEscape(crewID), url.QueryEscape(storageKey)))
	if err != nil {
		return nil, migrationSkipReadFailed
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, migrationSkipMissing
	}
	if resp.StatusCode != http.StatusOK {
		return nil, migrationSkipReadFailed
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxChatAttachmentBytes+1))
	if err != nil {
		return nil, migrationSkipReadFailed
	}
	if len(data) > maxChatAttachmentBytes {
		return nil, migrationSkipTooLarge
	}
	return data, ""
}
