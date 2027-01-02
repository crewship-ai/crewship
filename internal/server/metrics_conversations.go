package server

// Conversation notification signals: is the outbox backing up, how big and
// how slow are the dispatcher's batches, and does the WebSocket hub drop
// frames? Labels come from closed sets; nothing carries an id.

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/groupchatnotify"
)

func (s *Server) collectConversationNotifyMetrics(ctx context.Context, b *strings.Builder, hostname string) {
	var depth, age float64
	if s.db != nil {
		// Served by the partial index idx_workspace_conversation_outbox_pending.
		var n int64
		var oldest sql.NullString
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),MIN(created_at) FROM workspace_conversation_outbox WHERE delivered_at IS NULL`).Scan(&n, &oldest)
		if err != nil {
			s.logger.Warn("metrics: conversation outbox depth failed", "error", err)
		} else {
			depth = float64(n)
			if oldest.Valid {
				if t, perr := time.Parse(time.RFC3339, oldest.String); perr == nil {
					age = max(0, time.Since(t).Seconds())
				}
			}
		}
	}
	writePromMetric(b, "crewshipd_conversation_outbox_pending",
		"Conversation notification events not yet acknowledged by the dispatcher", "gauge", hostname,
		[]promSample{{value: depth}})
	writePromMetric(b, "crewshipd_conversation_outbox_oldest_pending_seconds",
		"Age of the oldest unacknowledged conversation notification event, 0 when none", "gauge", hostname,
		[]promSample{{value: age}})

	m := groupchatnotify.Metrics()
	writePromMetric(b, "crewshipd_conversation_notify_passes_total",
		"Dispatcher batches that projected or acknowledged events, by result", "counter", hostname, []promSample{
			{labels: map[string]string{"result": "ok"}, value: float64(m.PassesOK)},
			{labels: map[string]string{"result": "error"}, value: float64(m.PassesFailed)},
		})
	writePromMetric(b, "crewshipd_conversation_notify_events_total",
		"Outbox events the dispatcher projected into the inbox", "counter", hostname,
		[]promSample{{value: float64(m.Events)}})
	writePromMetric(b, "crewshipd_conversation_notify_last_batch_events",
		"Events projected by the dispatcher's last successful batch", "gauge", hostname,
		[]promSample{{value: float64(m.LastBatch)}})
	writePromMetric(b, "crewshipd_conversation_notify_broadcasts_total",
		"Per-user conversation invalidations handed to the WebSocket hub, by outcome", "counter", hostname, []promSample{
			{labels: map[string]string{"outcome": "sent"}, value: float64(m.Broadcasts)},
			{labels: map[string]string{"outcome": "coalesced"}, value: float64(m.BroadcastsCoalesced)},
		})
	writePromHistogram(b, "crewshipd_conversation_notify_pass_seconds",
		"Duration of a dispatcher batch, write admission wait and broadcasts included", hostname,
		[]promHistogram{{"dispatcher", "conversation", m.PassDuration}})
}
