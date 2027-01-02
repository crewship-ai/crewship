package api

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/work"
)

// A dispatcher can park an unconfirmed stop and return while Run is still
// unwinding. The scheduled and webhook handlers release their runtime use
// after closing the output buffer, including its last write to the log.
type restartTestContainer struct {
	*stoppableContainer
	gate    provider.RuntimeUseGate
	stopped bool // guarded by cliMu
}

var _ provider.CrewRuntimeUseProvider = (*restartTestContainer)(nil)

func (c *restartTestContainer) AcquireCrewRuntimeUse(ctx context.Context, cfg provider.CrewConfig) (*provider.RuntimeUse, error) {
	id, err := c.EnsureCrewRuntime(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return c.RetainCrewRuntimeUse(ctx, cfg.ID, id)
}

func (c *restartTestContainer) RetainCrewRuntimeUse(ctx context.Context, crew, id string) (*provider.RuntimeUse, error) {
	release, err := c.gate.Use(ctx)
	if err != nil {
		return nil, err
	}
	return provider.NewRuntimeUse(crew, id, release), nil
}

// A closed run store prevents the stop signal from reaching the fake CLI.
// Shut down the fixture itself after the assertions. The detached watcher
// needs evidence of container termination when it cannot read the run.
func (c *restartTestContainer) shutdown() error {
	c.cliMu.Lock()
	defer c.cliMu.Unlock()
	if c.working != nil {
		if err := c.working.Close(); err != nil {
			return err
		}
		c.working = nil
	}
	c.stopped = true
	return nil
}

func (c *restartTestContainer) ContainerStatus(ctx context.Context, id string) (*provider.ContainerStatus, error) {
	c.cliMu.Lock()
	defer c.cliMu.Unlock()
	if c.stopped {
		return &provider.ContainerStatus{State: "stopped"}, nil
	}
	return c.stoppableContainer.ContainerStatus(ctx, id)
}

// The server goes down right after a cancel. While the run records are open, the
// dispatcher itself settles the work. Once they are closed it can only put the
// work aside; the next server proves the end, and everything has to follow:
// the task, the history and the agent.
func TestCancelledWorkSurvivesTheEndOfTheServer(t *testing.T) {
	for _, source := range []string{"schedule", "webhook", "assignment"} {
		for _, recordsClosed := range []bool{false, true} {
			name := source + "/records open"
			if recordsClosed {
				name = source + "/records closed"
			}
			t.Run(name, func(t *testing.T) {
				rig := newParallelVerticalRig(t)
				p := &restartTestContainer{stoppableContainer: &stoppableContainer{started: make(chan struct{})}}
				p.db, p.ws, p.agent = rig.db, rig.wsID, rig.agentID
				records, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
				if err != nil {
					t.Fatal(err)
				}
				closed := false
				rig.router.webhookHandler.container = p
				// Join only at teardown: neither restart may depend on the old
				// server finishing its writes. Keep TempDir cleanup strict.
				t.Cleanup(func() {
					if rig.stopDispatcher != nil {
						rig.stopDispatcher()
					}
					if err := p.shutdown(); err != nil {
						t.Errorf("stop fixture: %v", err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					release, err := p.gate.Exclusive(ctx)
					if err != nil {
						t.Errorf("runtime still using the fixture at teardown: %v", err)
					} else {
						defer release()
					}
					rig.close()
					rig.router.logWriter.Close()
					if !closed {
						if err := records.Close(); err != nil {
							t.Error(err)
						}
					}
				})
				o := orchestrator.New(p, records, quietLogger())
				o.SetIPCConfig(rig.baseURL, "vertical-internal-token")
				rig.router.webhookHandler.orch = o
				rig.router.assignmentHandler.orch, rig.router.assignmentHandler.provisioner = o, nil
				workID := ""
				if source == "schedule" {
					workID = acceptScheduledInRig(t, rig).WorkID
				}
				start := func() (func(), func(string)) {
					stop, hint, err := rig.router.StartAgentWorkDispatcher(context.Background(), quietLogger(), nil, 4096, 2)
					if err != nil {
						t.Fatal(err)
					}
					rig.stopDispatcher = stop
					return stop, hint
				}
				stop, hint := start()
				switch source {
				case "webhook":
					workID = rig.deliver(`{"event":"cancel"}`).WorkID
				case "assignment":
					workID = assignInRig(t, rig)
				}
				hint(workID)
				select {
				case <-p.started:
				case <-time.After(20 * time.Second):
					t.Fatal("the agent did not start")
				}
				rig.waitForState(workID, work.StateRunning)
				runID := rig.attemptRunID(workID)

				if recordsClosed {
					if err := records.Close(); err != nil {
						t.Fatal(err)
					}
					closed = true
				}
				if _, err := rig.store.RequestCancel(t.Context(), workID, source, "issue stopped"); err != nil {
					t.Fatal(err)
				}
				stop()

				want := work.StateCancelled
				if recordsClosed {
					want = work.StateNeedsReconciliation
				}
				if item := rig.waitForState(workID, work.StateCancelled, work.StateNeedsReconciliation, work.StateFailed); item.State != want {
					t.Fatalf("the server left the work %s (%s), want %s", item.State, item.StateReason, want)
				}
				if recordsClosed {
					// The next server proves the end at boot and says so.
					if settled, err := rig.store.SettleCancelledRun(t.Context(), runID, orchestrator.WorkCancelOrigin); err != nil || !settled {
						t.Fatalf("settle: %v %v", settled, err)
					}
				}
				for range 2 {
					stop, _ = start()
					deadline := time.Now().Add(10 * time.Second)
					for rig.count(`SELECT COUNT(*) FROM work_attempts WHERE run_id=? AND run_projected_at IS NOT NULL`, runID) != 1 ||
						(source == "assignment" && rig.count(`SELECT COUNT(*) FROM assignments WHERE status='CANCELLED' AND work_projected_at IS NOT NULL`) != 1) {
						if time.Now().After(deadline) {
							t.Fatal("the cancelled run was not carried over")
						}
						time.Sleep(20 * time.Millisecond)
					}
					stop()
					if n := rig.count(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type IN ('run.cancelled','run.failed','run.completed')`, runID); n != 1 {
						t.Fatalf("the run has %d ends", n)
					}
					if n := rig.count(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type='run.cancelled'`, runID); n != 1 {
						t.Fatal("the run did not end as cancelled")
					}
					if n := rig.count(`SELECT COUNT(*) FROM work_attempts WHERE work_id=?`, workID); n != 1 {
						t.Fatalf("%d attempts; cancelled work must not be repeated", n)
					}
					if n := rig.count(`SELECT COUNT(*) FROM work_items WHERE agent_id=? AND state IN ('starting','running','needs_reconciliation')`, rig.agentID); n != 0 {
						t.Fatal("the agent is still held")
					}
					if n := rig.count(`SELECT COUNT(*) FROM agents WHERE id=? AND status IN ('RUNNING','STOPPED')`, rig.agentID); n != 0 {
						t.Fatal("the agent is not free")
					}
				}
			})
		}
	}
}
