package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"
)

// slowAnswer is longer than the two seconds the checks used to wait.
const slowAnswer = 2500 * time.Millisecond

// answerAfter is a membership check on a busy server.
func answerAfter(wait time.Duration, member bool, err error) func(context.Context, string, string) (bool, error) {
	return func(ctx context.Context, _, _ string) (bool, error) {
		select {
		case <-time.After(wait):
			return member, err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

func TestAuthorityCheck_WaitsForABusyServer(t *testing.T) {
	in := RunInput{WorkspaceID: "ws_test", InvokingUserID: "human", AuthorCrewID: "crew_a", Mode: ModeRun}
	t.Run("the member is confirmed late", func(t *testing.T) {
		t.Parallel()
		if err := (&Executor{memberCheck: answerAfter(slowAnswer, true, nil)}).checkInvokingUser(t.Context(), in); err != nil {
			t.Fatalf("a member was refused: %v", err)
		}
	})
	t.Run("a removed member is refused late", func(t *testing.T) {
		t.Parallel()
		if err := (&Executor{memberCheck: answerAfter(slowAnswer, false, nil)}).checkInvokingUser(t.Context(), in); !errors.Is(err, ErrInvokingUserNotMember) {
			t.Fatalf("removed member: %v", err)
		}
	})
	// The other two checks read the database themselves, so its only
	// connection is taken for that long.
	for name, check := range map[string]func(context.Context, *RunStore, *Executor) error{
		"the author crew is read late": func(ctx context.Context, _ *RunStore, e *Executor) error {
			return e.checkAuthorCrew(ctx, in)
		},
		"the assigned issues are read late": func(ctx context.Context, runs *RunStore, _ *Executor) error {
			_, err := runs.hasAssignedIssues(ctx, "ws_test", "crew_a", "agent_lead")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := assignedIssueFixture(t)
			db.SetMaxOpenConns(1)
			runs, exec := NewRunStore(db), &Executor{store: NewStore(db)}
			if err := check(t.Context(), runs, exec); err != nil {
				t.Fatalf("the check itself: %v", err)
			}
			busy, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			time.AfterFunc(slowAnswer, func() { _ = busy.Close() })
			if err := check(t.Context(), runs, exec); err != nil {
				t.Fatalf("on a busy server: %v", err)
			}
		})
	}
}

// Waiting longer must not let anything through that was not confirmed.
func TestAuthorityCheck_RefusesWithoutAnAnswer(t *testing.T) {
	in := RunInput{WorkspaceID: "ws_test", InvokingUserID: "human", Mode: ModeRun}
	check := func(ctx context.Context, member func(context.Context, string, string) (bool, error)) (time.Duration, error) {
		start := time.Now()
		err := (&Executor{memberCheck: member}).checkInvokingUser(ctx, in)
		return time.Since(start), err
	}
	broken := errors.New("no such table: workspace_members")
	if took, err := check(t.Context(), answerAfter(0, true, broken)); !errors.Is(err, broken) || took > time.Second {
		t.Errorf("a lasting error: %v after %s, want it at once", err, took)
	}
	late, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if _, err := check(late, answerAfter(time.Hour, true, nil)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("no answer in time: %v, want a refusal", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	if took, err := check(cancelled, answerAfter(time.Hour, true, nil)); !errors.Is(err, context.Canceled) || took > 5*time.Second {
		t.Errorf("cancelled: %v after %s, want it at once", err, took)
	}
}

// A run cancelled while a step waits for the check ends as cancelled.
func TestAuthorityCheck_CancelEndsTheRun(t *testing.T) {
	db := openFactoryTestDB(t)
	defer db.Close()
	mustExec(t, db, `INSERT INTO users(id) VALUES('human')`)
	mustExec(t, db, `CREATE TABLE workspace_members (workspace_id TEXT, user_id TEXT, access_mode TEXT NOT NULL DEFAULT 'trusted')`)
	mustExec(t, db, `INSERT INTO workspace_members(workspace_id,user_id) VALUES ('ws_test','human')`)
	runner := newMockRunner()
	deps := fullExecutorDeps(t, db, runner)
	p := saveResumePipeline(t, deps.Store, "cancelled-in-check", resumeLinearDSL)
	exec := NewWiredExecutor(deps)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checks := 0
	exec.memberCheck = func(ctx context.Context, _, _ string) (bool, error) {
		if checks++; checks < 3 { // the start of the run and of its body
			return true, nil
		}
		time.AfterFunc(50*time.Millisecond, cancel)
		<-ctx.Done()
		return false, ctx.Err()
	}
	start := time.Now()
	res, err := exec.Run(ctx, RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", InvokingUserID: "human", Mode: ModeRun})
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the run ended %s after the cancel", took)
	}
	if res == nil || res.Status != "CANCELLED" || len(runner.calls) != 0 || checks != 3 {
		t.Errorf("result = %+v, err = %v, agent calls = %d, checks = %d, want a run cancelled in the third check and no call", res, err, len(runner.calls), checks)
	}
}
