package orchestrator

import (
	"log/slog"
	"testing"
)

func TestMaxConcurrentRuns_ReportsResolvedCap(t *testing.T) {
	t.Setenv("CREWSHIP_MAX_CONCURRENT_RUNS", "")
	if got := New(nil, nil, slog.Default(), WithMaxConcurrentRuns(16)).MaxConcurrentRuns(); got != 16 {
		t.Fatalf("MaxConcurrentRuns() = %d, want 16", got)
	}
	t.Setenv("CREWSHIP_MAX_CONCURRENT_RUNS", "3")
	if got := New(nil, nil, slog.Default(), WithMaxConcurrentRuns(16)).MaxConcurrentRuns(); got != 3 {
		t.Fatalf("MaxConcurrentRuns() with env override = %d, want 3", got)
	}
}
