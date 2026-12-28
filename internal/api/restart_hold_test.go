package api

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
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
}

func (p *unknownStartContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if cfg.BeforeStart == nil { // only the agent's own process has it
		return p.stoppableContainer.Exec(ctx, cfg)
	}
	p.startsMu.Lock()
	defer p.startsMu.Unlock()
	p.starts++
	if p.starts > 1 {
		return nil, provider.ErrExecNotStarted
	}
	if err := cfg.BeforeStart("agent-exec"); err != nil {
		return nil, errors.Join(provider.ErrExecNotStarted, err)
	}
	return nil, &provider.ExecStartUnknownError{ExecID: "agent-exec", Err: errors.New("exec attach: EOF")}
}

func (p *unknownStartContainer) SettleExec(context.Context, string, string) error {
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
	for _, source := range []string{"schedule", "webhook", "webhook fourth claim"} {
		t.Run(source, func(t *testing.T) {
			rig := newVerticalRig(t)
			p := &unknownStartContainer{stoppableContainer: stoppableContainer{started: make(chan struct{})}}
			p.db, p.ws, p.agent = rig.db, rig.wsID, rig.agentID
			records, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer records.Close()
			server := func() (func(), func(string)) {
				o := orchestrator.New(p, records, quietLogger())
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
			// A claim commits starting before authorization. Hold the fourth
			// webhook decision so the final read observes that exact boundary.
			var entered, release chan struct{}
			if source == "webhook fourth claim" {
				entered, release = make(chan struct{}), make(chan struct{})
				decisions := 0
				rig.router.webhookAuthorizer = NewWebhookAuthorizer(rig.db)
				rig.router.webhookAuthorizer.beforeDecide = func(ctx context.Context) {
					decisions++
					if decisions == 4 {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
						}
					}
				}
			}
			_, hint = server()
			second := next("second")
			if second == first {
				t.Fatal("no new work was accepted")
			}
			hint(second)
			for until := time.Now().Add(8 * time.Second); time.Now().Before(until) && p.asked() == 1; time.Sleep(50 * time.Millisecond) {
			}
			if entered != nil {
				select {
				case <-entered:
				case <-time.After(20 * time.Second):
					t.Fatal("the fourth webhook claim did not reach authorization")
				}
			}
			got, err := rig.store.Get(t.Context(), second)
			if release != nil {
				close(release)
				if err == nil && (got.State != work.StateStarting || got.Attempts != 4) {
					t.Fatalf("held claim: got %s after %d attempts, want starting after 4", got.State, got.Attempts)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			// The eight-second observation can end during the dispatcher's
			// two-second poll. A claim records starting before the runtime
			// answers. Only let that same claim settle, never a later retry.
			generation := got.Generation
			for deadline := time.Now().Add(2 * time.Second); got.State == work.StateStarting && p.asked() == 1 && time.Now().Before(deadline); {
				time.Sleep(20 * time.Millisecond)
				got, err = rig.store.Get(t.Context(), second)
				if err != nil {
					t.Fatal(err)
				}
				if got.Generation != generation {
					t.Fatal("a later attempt replaced the starting claim before it was observed waiting")
				}
			}
			t.Logf("the next work is %s (%s) after %d attempts; starts %d", got.State, got.StateReason, got.Attempts, p.asked())
			if p.asked() != 1 {
				t.Error("a second process was asked for although the first may still appear")
			}
			if got.State != work.StateQueued && got.State != work.StateRetryWait {
				t.Errorf("the next work does not wait for the agent: %s", got.State)
			}
		})
	}
}
