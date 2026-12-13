package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
)

// authorityUnavailable separates "nobody could tell" from a verdict.
func TestAuthorityUnavailable_Classification(t *testing.T) {
	verdict := errors.New("run is not the current live attempt")
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"sentinel", ErrAuthorityUnavailable, true},
		{"wrapped sentinel", fmt.Errorf("verify: %w", ErrAuthorityUnavailable), true},
		{"double wrapped", fmt.Errorf("a: %w", fmt.Errorf("b: %w", ErrAuthorityUnavailable)), true},
		{"cancelled", context.Canceled, true},
		{"wrapped deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), true},
		{"joined with a verdict", errors.Join(verdict, context.Canceled), true},
		{"plain verdict", verdict, false},
		{"conflict", ErrMemoryConflict, false},
		{"text that only looks transient", errors.New("memory_authority_unavailable"), false},
	} {
		if got := authorityUnavailable(c.err); got != c.want {
			t.Errorf("%s: authorityUnavailable(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

func mutationState(t *testing.T, f *mutateFixture, opID string) string {
	t.Helper()
	var state string
	err := f.db.QueryRow(`SELECT state FROM memory_mutations WHERE operation_id = ?`, opID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return state
}

// The fence (second Authorize call) for each kind of answer: what the caller
// gets, whether anything is published, and what the durable intent becomes.
func TestMutate_FenceAnswerMatrix(t *testing.T) {
	verdict := errors.New("lease expired")
	for _, c := range []struct {
		name          string
		fence         error
		wantRetryable bool
		wantState     string
	}{
		{"held", nil, false, mutationStateConfirmed},
		{"verdict", verdict, false, mutationStateConflicted},
		{"unavailable", fmt.Errorf("%w: busy", ErrAuthorityUnavailable), true, mutationStateIntent},
		{"cancelled", context.Canceled, true, mutationStateIntent},
		{"deadline", context.DeadlineExceeded, true, mutationStateIntent},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newMutateFixture(t)
			f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
			calls := 0
			req := f.req("op_x", OpReplace, "next\n")
			req.ExpectedRevision = 1
			req.Authorize = func(context.Context) error {
				calls++
				if calls == 2 {
					return c.fence
				}
				return nil
			}
			_, err := f.mutate(t, req)
			switch {
			case c.fence == nil:
				if err != nil || f.onDisk(t) != "next\n" {
					t.Fatalf("held fence: %v, file %q", err, f.onDisk(t))
				}
			case c.wantRetryable:
				if !errors.Is(err, ErrAuthorityUnavailable) {
					t.Fatalf("err = %v, want ErrAuthorityUnavailable", err)
				}
			default:
				if !errors.Is(err, verdict) || errors.Is(err, ErrAuthorityUnavailable) {
					t.Fatalf("err = %v, want the verdict and not retryable", err)
				}
			}
			if c.fence != nil && f.onDisk(t) != "seed\n" {
				t.Fatalf("published under a fence that did not hold: %q", f.onDisk(t))
			}
			if got := mutationState(t, f, "op_x"); got != c.wantState {
				t.Fatalf("intent state = %q, want %q", got, c.wantState)
			}
		})
	}
}

// A refusal at the permission check (the first Authorize call) happens before
// any intent: nothing is recorded, nothing published.
func TestMutate_PermissionRefusalRecordsNoIntent(t *testing.T) {
	f := newMutateFixture(t)
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	req := f.req("op_refused", OpReplace, "never\n")
	req.ExpectedRevision = 1
	refused := errors.New("not this agent's run")
	req.Authorize = func(context.Context) error { return refused }
	if _, err := f.mutate(t, req); !errors.Is(err, refused) {
		t.Fatalf("err = %v", err)
	}
	if got := mutationState(t, f, "op_refused"); got != "" {
		t.Fatalf("a refused permission check left an intent in state %q", got)
	}
	if f.onDisk(t) != "seed\n" {
		t.Fatalf("file = %q", f.onDisk(t))
	}
}

// A write fenced by a verdict cannot be completed by a retry under the same
// operation id: the settled intent is never published.
func TestMutate_FencedOperationRetryDoesNotPublish(t *testing.T) {
	f := newMutateFixture(t)
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	lost := false
	req := f.req("op_fenced", OpReplace, "late\n")
	req.ExpectedRevision = 1
	req.Authorize = func(context.Context) error {
		if lost {
			return errors.New("re-claimed under a newer generation")
		}
		return nil
	}
	req.testHook = func(step string) error {
		if step == "after_intent" {
			lost = true
		}
		return nil
	}
	if _, err := f.mutate(t, req); err == nil {
		t.Fatal("fenced write succeeded")
	}
	lost = false
	req.testHook = nil
	if res, err := f.mutate(t, req); err == nil && res.Rejection == nil {
		t.Fatalf("retry of a fenced operation published: %+v", res)
	}
	if f.onDisk(t) != "seed\n" {
		t.Fatalf("file = %q", f.onDisk(t))
	}
}

// Step 2 of the next write to the key fences a crashed intent through
// RecoverAuthorize: the recorded run, actor and generation are what is asked
// about; a verdict settles the old intent and lets the new write proceed from
// the base; an unavailable answer fails the new write and keeps the old
// intent pending.
func TestMutate_RecoveryStepFencesTheCrashedIntent(t *testing.T) {
	crash := func(t *testing.T, f *mutateFixture) {
		t.Helper()
		f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
		req := f.req("op_crash", OpReplace, "orphan\n")
		req.ExpectedRevision = 1
		req.RunID, req.Generation, req.ActorID = "run_old", 42, "alice"
		req.testHook = crashAt("after_intent")
		if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
			t.Fatalf("crash: %v", err)
		}
	}

	t.Run("verdict", func(t *testing.T) {
		f := newMutateFixture(t)
		crash(t, f)
		var asked []IntentAuthority
		next := f.req("op_new", OpReplace, "new\n")
		next.ExpectedRevision = 1
		next.RecoverAuthorize = func(_ context.Context, in IntentAuthority) error {
			asked = append(asked, in)
			return errors.New("run ended")
		}
		res, err := f.mutate(t, next)
		if err != nil || res.Rejection != nil {
			t.Fatalf("new write after a fenced intent: %v %+v", err, res.Rejection)
		}
		want := IntentAuthority{WorkspaceID: "ws_test", ActorType: "agent", ActorID: "alice", RunID: "run_old", Generation: 42}
		if len(asked) != 1 || asked[0] != want {
			t.Fatalf("asked %+v, want exactly %+v", asked, want)
		}
		if f.onDisk(t) != "new\n" || mutationState(t, f, "op_crash") != mutationStateConflicted {
			t.Fatalf("file %q, old intent %q", f.onDisk(t), mutationState(t, f, "op_crash"))
		}
		if rev, _ := f.anchor(t); rev != 2 {
			t.Fatalf("revision = %d, want 2 (the orphan never counted)", rev)
		}
	})

	t.Run("unavailable", func(t *testing.T) {
		f := newMutateFixture(t)
		crash(t, f)
		next := f.req("op_new", OpReplace, "new\n")
		next.ExpectedRevision = 1
		next.RecoverAuthorize = func(context.Context, IntentAuthority) error {
			return fmt.Errorf("%w: locked", ErrAuthorityUnavailable)
		}
		if _, err := f.mutate(t, next); !errors.Is(err, ErrAuthorityUnavailable) {
			t.Fatalf("err = %v, want ErrAuthorityUnavailable", err)
		}
		if f.onDisk(t) != "seed\n" || mutationState(t, f, "op_crash") != mutationStateIntent {
			t.Fatalf("file %q, old intent %q", f.onDisk(t), mutationState(t, f, "op_crash"))
		}
	})

	t.Run("nil fails closed", func(t *testing.T) {
		f := newMutateFixture(t)
		crash(t, f)
		next := f.req("op_new", OpReplace, "new\n")
		next.ExpectedRevision = 1
		if _, err := f.mutate(t, next); !errors.Is(err, ErrAuthorityUnavailable) {
			t.Fatalf("err = %v, want ErrAuthorityUnavailable: a writer without an authority must not replay a run's intent", err)
		}
		if f.onDisk(t) != "seed\n" || mutationState(t, f, "op_crash") != mutationStateIntent {
			t.Fatalf("file %q, old intent %q, want the seed and the intent pending", f.onDisk(t), mutationState(t, f, "op_crash"))
		}
	})

	t.Run("nil uses the installed default", func(t *testing.T) {
		f := newMutateFixture(t)
		crash(t, f)
		var asked []IntentAuthority
		SetDefaultRecoverAuthority(func(_ context.Context, in IntentAuthority) error {
			asked = append(asked, in)
			return errors.New("run ended")
		})
		t.Cleanup(func() { SetDefaultRecoverAuthority(nil) })
		next := f.req("op_new", OpReplace, "new\n")
		next.ExpectedRevision = 1
		if _, err := f.mutate(t, next); err != nil {
			t.Fatalf("new write after the default fenced the intent: %v", err)
		}
		if len(asked) != 1 || asked[0].RunID != "run_old" {
			t.Fatalf("default authority asked %+v, want run_old once", asked)
		}
		if f.onDisk(t) != "new\n" || mutationState(t, f, "op_crash") != mutationStateConflicted {
			t.Fatalf("file %q, old intent %q", f.onDisk(t), mutationState(t, f, "op_crash"))
		}
	})
}

// An intent no run wrote (run_id empty: a person, the consolidator) is not
// fenced: boot recovery republishes it without asking.
func TestRecoverPendingAuthorized_IntentWithoutRunIsNotAsked(t *testing.T) {
	f := newMutateFixture(t)
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	req := f.req("op_user", OpReplace, "by a person\n")
	req.ExpectedRevision = 1
	req.ActorType, req.ActorID, req.RunID, req.Generation = "user", "u1", "", 0
	req.testHook = crashAt("after_intent")
	if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("crash: %v", err)
	}
	asked := false
	recovered, conflicted, err := RecoverPendingAuthorized(t.Context(), f.db, f.blobRoot, f.dir,
		func(context.Context, IntentAuthority) error { asked = true; return errors.New("revoked") })
	if err != nil || recovered != 1 || conflicted != 0 || asked {
		t.Fatalf("recovery = %d, %d, %v, asked %v; want 1, 0, nil, false", recovered, conflicted, err, asked)
	}
	if f.onDisk(t) != "by a person\n" {
		t.Fatalf("file = %q", f.onDisk(t))
	}
}
