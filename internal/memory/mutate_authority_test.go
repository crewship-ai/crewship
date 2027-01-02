package memory

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// TestMutate_TransientAuthorityFailureKeepsTheWriteRetryable is the review
// finding on step 8a: a check that could not be made (the ledger read failed)
// is not a loss of authority. The intent must not be settled as conflicted,
// the error must say it is retryable, and a retry under the SAME operation id
// must complete the write, not answer memory_conflict forever.
func TestMutate_TransientAuthorityFailureKeepsTheWriteRetryable(t *testing.T) {
	f := newMutateFixture(t)
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	rev, _ := f.anchor(t)

	busy := false
	authorize := func(context.Context) error {
		if busy {
			return fmt.Errorf("%w: database is locked", ErrAuthorityUnavailable)
		}
		return nil
	}
	var recoveredFor []IntentAuthority
	recoverAuthorize := func(_ context.Context, in IntentAuthority) error {
		recoveredFor = append(recoveredFor, in)
		return nil
	}

	req := f.req("op_retry", OpReplace, "kept\n")
	req.ExpectedRevision = rev
	req.Authorize = authorize
	req.RecoverAuthorize = recoverAuthorize
	req.testHook = func(step string) error {
		if step == "after_intent" {
			busy = true
		}
		return nil
	}
	if _, err := f.mutate(t, req); !errors.Is(err, ErrAuthorityUnavailable) {
		t.Fatalf("want a retryable authority error, got %v", err)
	}
	if got := f.onDisk(t); got != "seed\n" {
		t.Fatalf("published without a verified authority: %q", got)
	}
	var state string
	if err := f.db.QueryRow(`SELECT state FROM memory_mutations WHERE operation_id = 'op_retry'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != mutationStateIntent {
		t.Fatalf("intent state = %q, want it still pending (not conflicted)", state)
	}

	// The database recovers; the caller retries the identical request.
	busy = false
	req.testHook = nil
	res, err := f.mutate(t, req)
	if err != nil {
		t.Fatalf("retry under the same operation id: %v", err)
	}
	if !res.Idempotent || res.Revision != rev+1 {
		t.Fatalf("retry result = idempotent %v revision %d, want the completed original at %d", res.Idempotent, res.Revision, rev+1)
	}
	if got := f.onDisk(t); got != "kept\n" {
		t.Fatalf("file = %q", got)
	}
	// Recovery asks twice: before any work, and again as the publication
	// fence once the tempfile is durable. Both ask about the recorded run.
	want := IntentAuthority{WorkspaceID: "ws_test", ActorType: "agent", ActorID: "alice", RunID: "run_1", Generation: 1}
	if len(recoveredFor) != 2 || recoveredFor[0] != want || recoveredFor[1] != want {
		t.Fatalf("recovery checked authority for %+v, want the recorded run_1 at generation 1, twice", recoveredFor)
	}
	assertPending(t, f, 0)
}

// TestMutate_ContextErrorAtTheFenceIsNotAConflict: a cancelled or timed out
// request is the same "nobody could tell" as a busy database.
func TestMutate_ContextErrorAtTheFenceIsNotAConflict(t *testing.T) {
	f := newMutateFixture(t)
	calls := 0
	req := f.req("op_ctx", OpAppend, "x\n")
	req.Authorize = func(context.Context) error {
		calls++
		if calls == 2 {
			return fmt.Errorf("verify run generation: %w", context.DeadlineExceeded)
		}
		return nil
	}
	if _, err := f.mutate(t, req); !errors.Is(err, ErrAuthorityUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want ErrAuthorityUnavailable wrapping the deadline, got %v", err)
	}
	assertPending(t, f, 1)
}

// TestRecoverPending_LostAuthorityDoesNotPublish: a writer crashed after its
// durable intent and before the rename, and its run lost its authority while
// the process was down. Boot recovery must not publish the intent on that
// run's behalf; it settles it as conflicted and leaves file and anchor alone.
func TestRecoverPending_LostAuthorityDoesNotPublish(t *testing.T) {
	f := newMutateFixture(t)
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	rev, sha := f.anchor(t)

	req := f.req("op_crash", OpReplace, "orphan\n")
	req.ExpectedRevision = rev
	req.RunID, req.Generation = "run_lost", 7
	req.testHook = crashAt("after_intent")
	if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("create pending intent: %v", err)
	}

	revoked := errors.New("run is not the current live attempt")
	var seen IntentAuthority
	recovered, conflicted, err := RecoverPendingAuthorized(t.Context(), f.db, f.blobRoot, f.dir,
		func(_ context.Context, in IntentAuthority) error { seen = in; return revoked })
	if err != nil || recovered != 0 || conflicted != 1 {
		t.Fatalf("recovery = %d recovered, %d conflicted, %v; want 0, 1, nil", recovered, conflicted, err)
	}
	if seen.RunID != "run_lost" || seen.Generation != 7 {
		t.Fatalf("authority asked about %+v, want the recorded run_lost at generation 7", seen)
	}
	if got := f.onDisk(t); got != "seed\n" {
		t.Fatalf("recovery published for a run without authority: %q", got)
	}
	if r, s := f.anchor(t); r != rev || s != sha {
		t.Fatalf("anchor moved: (%d, %s)", r, s)
	}
	assertPending(t, f, 0)

	// The key is not wedged.
	next := f.req("op_next", OpReplace, "next\n")
	next.ExpectedRevision = rev
	f.mustMutate(t, next)
}

// TestRecoverPending_UnavailableAuthorityLeavesTheIntentPending: boot recovery
// that cannot read the authority fails closed without settling anything.
func TestRecoverPending_UnavailableAuthorityLeavesTheIntentPending(t *testing.T) {
	f := newMutateFixture(t)
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	req := f.req("op_crash", OpReplace, "orphan\n")
	req.ExpectedRevision = 1
	req.testHook = crashAt("after_intent")
	if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("create pending intent: %v", err)
	}
	_, _, err := RecoverPendingAuthorized(t.Context(), f.db, f.blobRoot, f.dir,
		func(context.Context, IntentAuthority) error { return ErrAuthorityUnavailable })
	if !errors.Is(err, ErrAuthorityUnavailable) {
		t.Fatalf("recovery = %v, want ErrAuthorityUnavailable", err)
	}
	if got := f.onDisk(t); got != "seed\n" {
		t.Fatalf("file = %q", got)
	}
	assertPending(t, f, 1)

	// Authority readable and held: the intent is published.
	recovered, conflicted, err := RecoverPendingAuthorized(t.Context(), f.db, f.blobRoot, f.dir,
		func(context.Context, IntentAuthority) error { return nil })
	if err != nil || recovered != 1 || conflicted != 0 || f.onDisk(t) != "orphan\n" {
		t.Fatalf("recovery = %d, %d, %v, file %q", recovered, conflicted, err, f.onDisk(t))
	}
}

// TestRecoverPending_RenamedIntentIsConfirmedWithoutARecheck pins the other
// half of the rule: bytes already renamed into place were published under the
// authority checked immediately before the rename, so recovery records them
// rather than leaving file and anchor disagreeing.
func TestRecoverPending_RenamedIntentIsConfirmedWithoutARecheck(t *testing.T) {
	f := newMutateFixture(t)
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	req := f.req("op_crash", OpReplace, "renamed\n")
	req.ExpectedRevision = 1
	req.testHook = crashAt("after_rename")
	if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("create renamed intent: %v", err)
	}
	asked := false
	recovered, _, err := RecoverPendingAuthorized(t.Context(), f.db, f.blobRoot, f.dir,
		func(context.Context, IntentAuthority) error { asked = true; return errors.New("revoked") })
	if err != nil || recovered != 1 || asked {
		t.Fatalf("recovery = %d, %v, authority asked %v; want 1, nil, false", recovered, err, asked)
	}
	if rev, sha := f.anchor(t); rev != 2 || sha != hashOf("renamed\n") {
		t.Fatalf("anchor = (%d, %s), want revision 2 at the renamed bytes", rev, sha)
	}
}
