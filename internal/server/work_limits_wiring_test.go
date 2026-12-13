package server

import (
	"io"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/work"
)

// The work ledger's server total and the orchestrator's run cap are one
// number: orchestrator.max_concurrent_runs (or its env override).
func TestBuildOrchestrator_AlignsWorkLedgerServerTotal(t *testing.T) {
	t.Setenv("CREWSHIP_MAX_CONCURRENT_RUNS", "")
	t.Cleanup(func() { work.ConfigureServerTotal(0) })
	cfg := config.Default()
	cfg.Orchestrator.MaxConcurrentRuns = 16
	orch, _ := buildOrchestrator(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), &runtimeIdleHookContainer{}, nil)
	if orch.MaxConcurrentRuns() != 16 {
		t.Fatalf("orchestrator cap = %d, want 16", orch.MaxConcurrentRuns())
	}
	if got := work.SerialAgentLimits(); got.ServerTotal != 16 || got.ServerChatReserv != 4 {
		t.Fatalf("ledger limits = %+v, want server total 16 with reserve 4", got)
	}
	if got := work.DefaultLimits().ServerTotal; got != 16 {
		t.Fatalf("ledger default server total = %d, want 16", got)
	}
}
