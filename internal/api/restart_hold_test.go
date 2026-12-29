package api

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/work"
)

// unknownStartContainer loses the answer to the first start of an agent, and
// cannot rule out that its process appears later.
type unknownStartContainer struct {
	stoppableContainer
	startsMu sync.Mutex
	starts   int
	released atomic.Bool
}

func (p *unknownStartContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if cfg.BeforeStart == nil { // only the agent's own process has it
		return p.stoppableContainer.Exec(ctx, cfg)
	}
	p.startsMu.Lock()
	defer p.startsMu.Unlock()
	p.starts++
	if p.starts > 1 {
		if !p.released.Load() {
			return nil, provider.ErrExecNotStarted
		}
		if err := cfg.BeforeStart("next-exec"); err != nil {
			return nil, errors.Join(provider.ErrExecNotStarted, err)
		}
		return &provider.ExecResult{ExecID: "next-exec", Reader: io.NopCloser(strings.NewReader(`{"type":"result","subtype":"success","result":"done"}` + "\n"))}, nil
	}
	if err := cfg.BeforeStart("agent-exec"); err != nil {
		return nil, errors.Join(provider.ErrExecNotStarted, err)
	}
	return nil, &provider.ExecStartUnknownError{ExecID: "agent-exec", Err: errors.New("exec attach: EOF")}
}

func (p *unknownStartContainer) SettleExec(context.Context, string, string) error {
	if p.released.Load() {
		return nil
	}
	return errors.New("it may still start")
}

func (p *unknownStartContainer) asked() int {
	p.startsMu.Lock()
	defer p.startsMu.Unlock()
	return p.starts
}

// The real way of a schedule and a webhook: their agent's start is unknown, a
// person closes the work, the server restarts and the next work is due.
func TestNextWorkAfterAnUnknownStartAndARestart(t *testing.T) {
	for _, source := range []string{"schedule", "webhook"} {
		t.Run(source, func(t *testing.T) {
			rig := newVerticalRig(t)
			p := &unknownStartContainer{stoppableContainer: stoppableContainer{started: make(chan struct{})}}
			p.db, p.ws, p.agent = rig.db, rig.wsID, rig.agentID
			records, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer records.Close()
			var current *orchestrator.Orchestrator
			server := func() (func(), func(string)) {
				o := orchestrator.New(p, records, quietLogger())
				current = o
				o.SetIPCConfig(rig.baseURL, "vertical-internal-token")
				rig.router.webhookHandler.orch = o
				stop, hint, err := rig.router.StartAgentWorkDispatcher(context.Background(), quietLogger(), nil, 4096, 2)
				if err != nil {
					t.Fatal(err)
				}
				rig.stopDispatcher = stop
				return stop, hint
			}
			next := func(n string) string {
				if source == "schedule" {
					ago := time.Minute
					if n == "first" {
						ago = 3 * time.Minute
					}
					return acceptScheduledDueInRig(t, rig, ago).WorkID
				}
				return rig.deliver(`{"event":"` + n + `"}`).WorkID
			}
			stop, hint := server()
			first := next("first")
			hint(first)
			item := rig.waitForState(first, work.StateNeedsReconciliation)
			if p.asked() != 1 {
				t.Fatalf("%d starts", p.asked())
			}
			if err := rig.store.Resolve(t.Context(), first, item.Generation, work.StateFailed, "user", "checked"); err != nil {
				t.Fatal(err)
			}
			stop()
			_, hint = server()
			second := next("second")
			if second == first {
				t.Fatal("no new work was accepted")
			}
			// Advance eligibility only, leaving the real claim, authorization,
			// runtime and attempt accounting in charge of every transition.
			advance := func(generation int64) {
				t.Helper()
				if _, err := rig.db.ExecContext(t.Context(), "UPDATE work_items SET eligible_at = ? WHERE id = ? AND generation = ? AND state IN ('queued','retry_wait')", "2000-01-01T00:00:00Z", second, generation); err != nil {
					t.Fatal(err)
				}
				hint(second)
			}
			hint(second)
			var generation int64
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				got, err := rig.store.Get(t.Context(), second)
				if err != nil {
					t.Fatal(err)
				}
				if got.State.Terminal() || got.State == work.StateNeedsReconciliation || p.asked() != 1 || time.Now().After(deadline) {
					t.Fatalf("while held: %s (%s), generation %d, attempts %d, starts %d", got.State, got.StateReason, got.Generation, got.Attempts, p.asked())
				}
				if got.Generation <= generation || (got.State != work.StateQueued && got.State != work.StateRetryWait) {
					continue
				}
				generation = got.Generation
				t.Logf("held: %s generation %d attempts %d starts %d", got.State, generation, got.Attempts, p.asked())
				if generation > work.MaxAttempts {
					if got.State != work.StateQueued || got.Attempts != 0 {
						t.Fatal("waiting spent the retry budget")
					}
					break
				}
				advance(generation)
			}
			p.released.Store(true)
			current.ReleaseRecoveredStarts(t.Context()) // the server recovery sweep
			advance(generation)
			done := rig.waitForState(second, work.StateSucceeded, work.StateFailed, work.StateNeedsReconciliation)
			t.Logf("released: %s generation %d attempts %d starts %d", done.State, done.Generation, done.Attempts, p.asked())
			if done.State != work.StateSucceeded || done.Attempts != 1 || p.asked() != 2 {
				t.Fatalf("want exactly one successful start after release, got %s (%s), attempts %d starts %d", done.State, done.StateReason, done.Attempts, p.asked())
			}
		})
	}
}
