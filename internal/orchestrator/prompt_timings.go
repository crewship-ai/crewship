package orchestrator

import (
	"context"
	"sync/atomic"
	"time"
)

// promptTimings splits the "prompt" phase of the agent launch timings into its
// slow parts. It holds counts and durations only, never content. A nil
// *promptTimings ignores every call.
type promptTimings struct {
	memoryReads    atomic.Int64 // container execs that read or list memory files
	memoryReadTime atomic.Int64 // their total duration
	history        atomic.Int64 // conversation history, including the summary
	summary        atomic.Int64 // the summarizer call alone
	recall         atomic.Int64 // episodic recall
}

type promptTimingsKey struct{}

func withPromptTimings(ctx context.Context, t *promptTimings) context.Context {
	return context.WithValue(ctx, promptTimingsKey{}, t)
}

func promptTimingsFrom(ctx context.Context) *promptTimings {
	t, _ := ctx.Value(promptTimingsKey{}).(*promptTimings)
	return t
}

func (t *promptTimings) memoryRead(started time.Time) {
	if t != nil {
		t.memoryReads.Add(1)
		t.memoryReadTime.Add(int64(time.Since(started)))
	}
}

func (t *promptTimings) historyDone(started time.Time, summary time.Duration) {
	if t != nil {
		t.history.Add(int64(time.Since(started)))
		t.summary.Add(int64(summary))
	}
}

func (t *promptTimings) recallDone(started time.Time) {
	if t != nil {
		t.recall.Add(int64(time.Since(started)))
	}
}

// attrs returns the measurements as slog key/value pairs.
func (t *promptTimings) attrs() []any {
	ms := func(v *atomic.Int64) int64 { return time.Duration(v.Load()).Milliseconds() }
	return []any{
		"prompt_memory_reads", t.memoryReads.Load(),
		"prompt_memory_read_ms", ms(&t.memoryReadTime),
		"prompt_history_ms", ms(&t.history),
		"prompt_summary_ms", ms(&t.summary),
		"prompt_recall_ms", ms(&t.recall),
	}
}
