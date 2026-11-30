// Package groupchatnotify projects durable conversation events into the inbox
// and identity-scoped realtime invalidations. Conversation contents never enter
// the projection, so a revoked participant cannot read private text in history.
package groupchatnotify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/groupchat"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

type Hub interface {
	BroadcastChannelContext(context.Context, string, string, string, any) error
}

type Dispatcher struct {
	db     *sql.DB
	store  *groupchat.Store
	hub    Hub
	logger *slog.Logger
}

func New(db *sql.DB, hub Hub, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{db: db, store: groupchat.New(db), hub: hub, logger: logger}
}

// Run drains on startup and periodically thereafter, recovering a process that
// died after accepting a message. The caller owns and joins this goroutine.
func (d *Dispatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := d.store.ProjectActivity(ctx); err != nil && ctx.Err() == nil {
			d.logger.Warn("channel activity projection delayed", "error", err)
		}
		if err := d.Drain(ctx); err != nil && ctx.Err() == nil {
			d.logger.Warn("conversation notifications delayed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Drain is safe to replay. A recipient's last_sequence prevents old events
// from resurrecting read items or overwriting a newer notification.
func (d *Dispatcher) Drain(ctx context.Context) error {
	events, err := d.store.PendingEvents(ctx, 100)
	if err != nil {
		return err
	}
	for _, event := range events {
		recipients, err := d.project(ctx, event)
		if err != nil {
			return err
		}
		for _, uid := range recipients {
			if d.hub == nil {
				continue
			}
			payload := map[string]string{"conversation_id": event.ConversationID}
			if err := d.hub.BroadcastChannelContext(ctx, "user", uid, "conversation.updated", payload); err != nil {
				return err
			}
			if err := d.hub.BroadcastChannelContext(ctx, "user", uid, "inbox.updated", payload); err != nil {
				return err
			}
		}
		if err := d.store.AcknowledgeEvent(ctx, event.ID); err != nil {
			return err
		}
	}
	return nil
}

func (d *Dispatcher) project(ctx context.Context, event groupchat.Event) ([]string, error) {
	var userIDs []string
	err := groupchat.WithWriteTransaction(ctx, d.db, func(conn *sql.Conn) error {
		var err error
		userIDs, err = d.projectInTransaction(ctx, conn, event)
		return err
	})
	return userIDs, err
}

func (d *Dispatcher) projectInTransaction(ctx context.Context, conn *sql.Conn, event groupchat.Event) ([]string, error) {
	var workspaceID, authorID, content, roomTitle, authorName string
	var sequence int64
	err := conn.QueryRowContext(ctx, `SELECT c.workspace_id, COALESCE(m.author_user_id,''),m.sequence,m.content,COALESCE(c.title,''),COALESCE(NULLIF(u.full_name,''),'')
 FROM workspace_conversations c JOIN workspaces w ON w.id=c.workspace_id
 JOIN workspace_conversation_messages m ON m.conversation_id=c.id AND m.id=?
 LEFT JOIN users u ON u.id=m.author_user_id
 WHERE c.id=? AND c.deleted_at IS NULL AND w.deleted_at IS NULL`, event.MessageID, event.ConversationID).Scan(&workspaceID, &authorID, &sequence, &content, &roomTitle, &authorName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, `SELECT wm.user_id,u.email, COALESCE(cm.last_read_sequence,0),COALESCE(cm.muted,0)
 FROM workspace_members wm JOIN users u ON u.id=wm.user_id JOIN workspace_conversations c ON c.workspace_id=wm.workspace_id
 LEFT JOIN workspace_conversation_members cm ON cm.conversation_id=c.id AND cm.user_id=wm.user_id
 WHERE c.id=? AND (c.kind='channel' OR cm.user_id IS NOT NULL)`, event.ConversationID)
	if err != nil {
		return nil, err
	}
	type recipient struct {
		id, email string
		read      int64
		muted     bool
	}
	var recipients []recipient
	for rows.Next() {
		var r recipient
		if err := rows.Scan(&r.id, &r.email, &r.read, &r.muted); err != nil {
			rows.Close()
			return nil, err
		}
		recipients = append(recipients, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	mentions := map[string]bool{}
	if authorID != "" {
		for _, word := range strings.Fields(content) {
			word = strings.Trim(word, ".,!?;:()[]")
			if strings.HasPrefix(word, "@") {
				mentions[strings.ToLower(strings.TrimPrefix(word, "@"))] = true
			}
		}
	}
	now := tsformat.Format(time.Now())
	var userIDs []string
	for _, recipient := range recipients {
		userIDs = append(userIDs, recipient.id)
		if recipient.id == authorID || recipient.read >= sequence || recipient.muted {
			continue
		}
		mentioned := mentions[strings.ToLower(recipient.email)]
		source := groupchat.InboxSource(event.ConversationID, recipient.id, mentioned)
		// Name the conversation and the sender, never the message text: the
		// inbox projection stays free of message content.
		title, body := "New conversation activity", "Open the conversation to read new messages."
		if roomTitle != "" {
			title = "New messages in " + roomTitle
		}
		if authorName != "" && roomTitle != "" {
			body = authorName + " wrote in " + roomTitle + ". Open the conversation to read it."
		} else if authorName != "" {
			body = authorName + " sent a message. Open the conversation to read it."
		}
		payloadFields := map[string]any{"conversation_id": event.ConversationID, "chat_url": groupchat.URL(event.ConversationID), "last_sequence": sequence}
		if mentioned {
			title = "You were mentioned in a conversation"
			if authorName != "" {
				body = authorName + " mentioned you. Open the conversation to read it."
			}
			payloadFields["subkind"] = "mention"
		}
		payload, err := json.Marshal(payloadFields)
		if err != nil {
			return nil, err
		}
		// Workspace-scoped like every inbox id (#2274) — see
		// internal/inbox writer.go's Insert.
		id := "ibx_" + workspaceID + "_message_" + source
		result, err := conn.ExecContext(ctx, `INSERT INTO inbox_items
   (id,workspace_id,kind,source_id,target_user_id,title,body_md,sender_type,state,priority,blocking,payload_json,created_at,updated_at)
   VALUES (?,?,'message',?,?,?,?,'system','unread','medium',0,?,?,?)
   ON CONFLICT(workspace_id,kind,source_id) DO UPDATE SET
    title=excluded.title,body_md=excluded.body_md,payload_json=excluded.payload_json,state='unread',read_at=NULL,read_by_user_id=NULL,
    resolved_at=NULL,resolved_by_user_id=NULL,resolved_action=NULL,created_at=excluded.created_at,updated_at=excluded.updated_at
   WHERE COALESCE(CAST(json_extract(inbox_items.payload_json,'$.last_sequence') AS INTEGER),0) < ?`,
			id, workspaceID, source, recipient.id, title, body, string(payload), now, now, sequence)
		if err != nil {
			return nil, fmt.Errorf("project conversation inbox: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if changed > 0 {
			// Scoped by workspace like the upsert above it: the dedupe
			// key is (workspace_id, kind, source_id), and an unscoped
			// scalar subquery could resolve another workspace's item and
			// delete ITS markers (#2274).
			if _, err := conn.ExecContext(ctx, `DELETE FROM inbox_item_reads WHERE inbox_item_id=(SELECT id FROM inbox_items WHERE workspace_id=? AND kind='message' AND source_id=?)`, workspaceID, source); err != nil {
				return nil, err
			}
		}
	}
	return userIDs, nil
}
