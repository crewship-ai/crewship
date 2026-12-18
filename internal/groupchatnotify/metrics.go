package groupchatnotify

// Process-wide counters of the conversation notification dispatcher, rendered
// on /metrics by internal/server. There is one dispatcher per server, and the
// counters carry no identifiers.

import (
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

type dispatcherMetrics struct {
	passesOK, passesFailed atomic.Uint64
	// events counts outbox events projected; with passesOK it gives the
	// average batch size.
	events atomic.Uint64
	// broadcasts counts (user, conversation) invalidation pairs handed to
	// the hub; broadcastsCoalesced those skipped because the same pair was
	// already sent in the batch.
	broadcasts, broadcastsCoalesced atomic.Uint64
	lastBatch                       atomic.Int64
	duration                        database.DurationHistogram
}

var metrics dispatcherMetrics

// recordPass records a pass that did work or failed. Idle passes are not
// recorded, so the duration histogram describes batches, not the ticker.
func (m *dispatcherMetrics) recordPass(started time.Time, batch int, err error) {
	if err != nil {
		m.passesFailed.Add(1)
	} else {
		m.passesOK.Add(1)
		m.lastBatch.Store(int64(batch))
	}
	m.duration.Observe(time.Since(started))
}

// MetricsSnapshot is what the dispatcher has recorded since the process
// started.
type MetricsSnapshot struct {
	PassesOK, PassesFailed          uint64
	Events                          uint64
	Broadcasts, BroadcastsCoalesced uint64
	// LastBatch is the number of events the last successful pass projected.
	LastBatch int64
	// PassDuration runs from the start of a pass, admission wait included, to
	// the end of its broadcasts.
	PassDuration database.HistogramSnapshot
}

// Metrics returns the dispatcher counters.
func Metrics() MetricsSnapshot {
	return MetricsSnapshot{
		PassesOK:            metrics.passesOK.Load(),
		PassesFailed:        metrics.passesFailed.Load(),
		Events:              metrics.events.Load(),
		Broadcasts:          metrics.broadcasts.Load(),
		BroadcastsCoalesced: metrics.broadcastsCoalesced.Load(),
		LastBatch:           metrics.lastBatch.Load(),
		PassDuration:        metrics.duration.Snapshot(),
	}
}
