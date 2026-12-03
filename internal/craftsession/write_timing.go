package craftsession

import (
	"context"
	"log/slog"
	"time"
)

type writeTimingKey struct{}

// WithWriteTiming enables metadata-only phase timing for an authorized Sheet write.
func WithWriteTiming(ctx context.Context) context.Context {
	return context.WithValue(ctx, writeTimingKey{}, true)
}

func RecordWritePhase(ctx context.Context, phase string, count int, elapsed time.Duration) {
	if ctx.Value(writeTimingKey{}) == true {
		slog.InfoContext(ctx, "sheet write phase", "phase", phase, "count", count, "ms", float64(elapsed)/float64(time.Millisecond))
	}
}
