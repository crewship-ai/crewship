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

// Batch bounds. One write transaction projects up to batchEvents outbox events
// and stops early once batchRecipients recipient rows have been projected, so
// a burst in a large public channel cannot hold SQLite's single writer for
// long. At dev1's measured 7-8 ms per write transaction (mostly the FULL
// fsync at commit), batching turns ~2 transactions per message into ~1 per
// batch.
const (
	batchEvents     = 50
	batchRecipients = 2000
	// coalesceDelay lets a burst of messages that woke the dispatcher land
	// before it takes the writer, so one transaction projects them together.
	// It is the latency floor of a live notification while the dispatcher is
	// idle; under backlog the next batch starts immediately.
	coalesceDelay = 100 * time.Millisecond
	// tickInterval drives channel activity projection and recovers events
	// written by another process, or before this dispatcher was listening.
	tickInterval = time.Second
	// drainPassLimit bounds Drain under a writer that never stops.
	drainPassLimit = 1000
	// shutdownAckTimeout bounds the final acknowledgement at shutdown. Missing
	// it only means those events are projected and broadcast again on start.
	shutdownAckTimeout = 2 * time.Second
)

type Dispatcher struct {
	db     *sql.DB
	store  *groupchat.Store
	hub    Hub
	logger *slog.Logger

	// pendingAck holds events whose projection committed and whose
	// invalidations were all handed to the hub. They are acknowledged in the
	// next write transaction, together with the next batch's projection, so a
	// steady stream costs one transaction per batch. A crash before that only
	// replays them, which the projection tolerates (see Drain).
	pendingAck []string
	// maxEvents and maxRecipients are batchEvents and batchRecipients;
	// tests shrink them.
	maxEvents, maxRecipients int
}

func New(db *sql.DB, hub Hub, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{db: db, store: groupchat.New(db), hub: hub, logger: logger, maxEvents: batchEvents, maxRecipients: batchRecipients}
}

// Run drains on startup, whenever a committed message wakes it, and every
// tickInterval, recovering a process that died after accepting a message. A
// full batch is followed by the next one without waiting. The caller owns and
// joins this goroutine.
func (d *Dispatcher) Run(ctx context.Context) {
	wake, stopWake := groupchat.OutboxWake(d.db)
	defer stopWake()
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	defer d.flushOnShutdown(ctx)
	activityDue := true
	for {
		if activityDue {
			activityDue = false
			if err := d.store.ProjectActivity(ctx); err != nil && ctx.Err() == nil {
				d.logger.Warn("channel activity projection delayed", "error", err)
			}
		}
		more, err := d.pass(ctx)
		if err != nil && ctx.Err() == nil {
			d.logger.Warn("conversation notifications delayed", "error", err)
		}
		if ctx.Err() != nil {
			return
		}
		if err == nil && more {
			// Backlog: keep draining, but do not starve activity projection.
			select {
			case <-ticker.C:
				activityDue = true
			default:
			}
			continue
		}
		if err != nil {
			// A failing store is retried on the tick, not on every message.
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				activityDue = true
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			activityDue = true
		case <-wake:
			timer := time.NewTimer(coalesceDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

// Drain projects and acknowledges everything pending, then returns. It is safe
// to replay: a recipient's last_sequence prevents old events from resurrecting
// read items or overwriting a newer notification, and an event is acknowledged
// only after its projection committed and every invalidation for it reached
// the hub.
func (d *Dispatcher) Drain(ctx context.Context) error {
	for range drainPassLimit {
		more, err := d.pass(ctx)
		if err != nil {
			return err
		}
		if !more {
			break
		}
	}
	return d.flushAcks(ctx)
}

// pass runs one batch: acknowledge the previous batch and project the next in
// one write transaction, then broadcast after the commit, with no database
// connection held. more reports that the batch was cut short by a bound, so
// further events are already waiting.
func (d *Dispatcher) pass(ctx context.Context) (more bool, err error) {
	started := time.Now()
	acked := d.pendingAck
	var events []groupchat.Event
	var batch []projected
	recipients := 0
	err = groupchat.WithWriteTransaction(ctx, d.db, func(conn *sql.Conn) error {
		batch, recipients = batch[:0], 0
		if len(acked) > 0 {
			if err := groupchat.AcknowledgeEventsIn(ctx, conn, acked); err != nil {
				return err
			}
		}
		var err error
		if events, err = groupchat.PendingEventsIn(ctx, conn, d.maxEvents); err != nil {
			return err
		}
		for _, event := range events {
			userIDs, err := d.projectInTransaction(ctx, conn, event)
			if err != nil {
				return err
			}
			batch = append(batch, projected{event.ID, event.ConversationID, userIDs})
			if recipients += len(userIDs); recipients >= d.maxRecipients {
				break
			}
		}
		return nil
	})
	if err != nil {
		// Rolled back: the previous batch is still unacknowledged and stays
		// queued for the next transaction.
		metrics.recordPass(started, 0, err)
		return false, err
	}
	d.pendingAck = nil
	if len(acked) > 0 || len(batch) > 0 {
		defer func() { metrics.recordPass(started, len(batch), err) }()
	}
	metrics.events.Add(uint64(len(batch)))
	if err = d.broadcast(ctx, batch); err != nil {
		return false, err
	}
	for _, p := range batch {
		d.pendingAck = append(d.pendingAck, p.eventID)
	}
	return len(events) == d.maxEvents || len(batch) < len(events), nil
}

type projected struct {
	eventID, conversationID string
	userIDs                 []string
}

// broadcast sends each (user, conversation) invalidation once per batch. The
// payload names only the conversation and clients refetch on it, so ten
// messages in one room within a batch need one pair of frames per member, not
// ten. A blocked hub delays only this loop: no connection or transaction is
// held here.
func (d *Dispatcher) broadcast(ctx context.Context, batch []projected) error {
	if d.hub == nil {
		return nil
	}
	type key struct{ user, conversation string }
	sent := map[key]bool{}
	for _, p := range batch {
		payload := map[string]string{"conversation_id": p.conversationID}
		for _, uid := range p.userIDs {
			k := key{uid, p.conversationID}
			if sent[k] {
				metrics.broadcastsCoalesced.Add(1)
				continue
			}
			if err := d.hub.BroadcastChannelContext(ctx, "user", uid, "conversation.updated", payload); err != nil {
				return err
			}
			if err := d.hub.BroadcastChannelContext(ctx, "user", uid, "inbox.updated", payload); err != nil {
				return err
			}
			sent[k] = true
			metrics.broadcasts.Add(1)
		}
	}
	return nil
}

// flushAcks acknowledges the delivered batch without projecting another.
func (d *Dispatcher) flushAcks(ctx context.Context) error {
	if len(d.pendingAck) == 0 {
		return nil
	}
	acked := d.pendingAck
	err := groupchat.WithWriteTransaction(ctx, d.db, func(conn *sql.Conn) error {
		return groupchat.AcknowledgeEventsIn(ctx, conn, acked)
	})
	if err == nil {
		d.pendingAck = nil
	}
	return err
}

func (d *Dispatcher) flushOnShutdown(ctx context.Context) {
	if len(d.pendingAck) == 0 {
		return
	}
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownAckTimeout)
	defer cancel()
	if err := d.flushAcks(flushCtx); err != nil {
		d.logger.Info("conversation notifications will be replayed after restart", "events", len(d.pendingAck), "error", err)
	}
}

func (d *Dispatcher) projectInTransaction(ctx context.Context, conn *sql.Conn, event groupchat.Event) ([]string, error) {
	var workspaceID, authorID, content, authorName string
	var sequence int64
	err := conn.QueryRowContext(ctx, `SELECT c.workspace_id, COALESCE(m.author_user_id,''),m.sequence,m.content,COALESCE(NULLIF(u.full_name,''),'')
 FROM workspace_conversations c JOIN workspaces w ON w.id=c.workspace_id
 JOIN workspace_conversation_messages m ON m.conversation_id=c.id AND m.id=?
 LEFT JOIN users u ON u.id=m.author_user_id
 WHERE c.id=? AND c.deleted_at IS NULL AND w.deleted_at IS NULL`, event.MessageID, event.ConversationID).Scan(&workspaceID, &authorID, &sequence, &content, &authorName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, `SELECT wm.user_id,u.email, COALESCE(cm.last_read_sequence,0),COALESCE(cm.muted,0)
 FROM workspace_members wm JOIN users u ON u.id=wm.user_id JOIN workspace_conversations c ON c.workspace_id=wm.workspace_id
 LEFT JOIN workspace_conversation_members cm ON cm.conversation_id=c.id AND cm.user_id=wm.user_id
 WHERE c.id=? AND ((c.kind='channel' AND c.visibility='public') OR (cm.user_id IS NOT NULL AND (c.kind<>'channel' OR cm.is_member=1)))`, event.ConversationID)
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
		// Name the sender only: neither the conversation title nor the message
		// text is copied into the inbox projection, both can be private.
		title, body := "New conversation activity", "Open the conversation to read new messages."
		if authorName != "" {
			title = "New message from " + authorName
			body = authorName + " wrote in a conversation you take part in. Open it to read the message."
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
