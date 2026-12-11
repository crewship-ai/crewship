package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/quiesce"
)

// A recovered instance boots with the "queue" hold set. The boot resume scan
// must leave every in-flight run alone (not resumed, not stamped
// interrupted) while the hold lasts, and a scan after the hold is resumed
// must re-enter the run, so nothing is dropped.
func TestResumeInterruptedRuns_RespectsQueueHold(t *testing.T) {
	db := openResumeTestDB(t)
	defer db.Close()
	ctx := context.Background()

	store := NewStore(db)
	runStore := NewRunStore(db)
	p := saveResumePipeline(t, store, "resume-held", resumeLinearDSL)
	insertInFlightRun(t, runStore, &RunRecord{
		ID:              "run_resume_held",
		WorkspaceID:     "ws_test",
		PipelineID:      p.ID,
		PipelineSlug:    p.Slug,
		Status:          RunStatusRunning,
		Mode:            ModeRun,
		CurrentStepID:   "b",
		StepOutputsJSON: `{"a":"restored-output-a"}`,
	})

	runner := newMockRunner()
	runner.outputsBySlug["s_b"] = []string{"output-b"}
	runner.outputsBySlug["s_c"] = []string{"output-c"}
	exec := NewExecutor(store, NewResolver(db), runner, &captureEmitter{}).WithRunStore(runStore)

	previous := quiesce.DefaultHolds().List()
	quiesce.DefaultHolds().Replace([]quiesce.Hold{{Key: quiesce.HoldQueue, Reason: "test"}})
	t.Cleanup(func() { quiesce.DefaultHolds().Replace(previous) })

	resumed, interrupted, err := exec.ResumeInterruptedRuns(ctx, slog.Default())
	if !errors.Is(err, ErrResumeQueueHeld) {
		t.Fatalf("resume scan under hold: err = %v, want ErrResumeQueueHeld", err)
	}
	if resumed != 0 || interrupted != 0 {
		t.Fatalf("under hold: resumed=%d interrupted=%d, want 0/0", resumed, interrupted)
	}
	rec, err := runStore.Get(ctx, "run_resume_held")
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if rec.Status != RunStatusRunning {
		t.Fatalf("run status under hold = %q, want %q (untouched)", rec.Status, RunStatusRunning)
	}
	runner.mu.Lock()
	calls := len(runner.calls)
	runner.mu.Unlock()
	if calls != 0 {
		t.Fatalf("runner called %d time(s) under the queue hold, want 0", calls)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := WaitQueueHoldReleased(waitCtx, 10*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitQueueHoldReleased under hold = %v, want deadline exceeded", err)
	}

	released := make(chan error, 1)
	go func() { released <- WaitQueueHoldReleased(ctx, 10*time.Millisecond) }()
	quiesce.DefaultHolds().Replace(previous)
	select {
	case err := <-released:
		if err != nil {
			t.Fatalf("WaitQueueHoldReleased after resume = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitQueueHoldReleased did not return after the hold was resumed")
	}

	resumed, interrupted, err = exec.ResumeInterruptedRuns(ctx, slog.Default())
	if err != nil {
		t.Fatalf("resume scan after hold: %v", err)
	}
	if resumed != 1 || interrupted != 0 {
		t.Fatalf("after hold: resumed=%d interrupted=%d, want 1/0", resumed, interrupted)
	}
	waitForRunStatus(t, runStore, "run_resume_held", RunStatusCompleted, 5*time.Second)
}
