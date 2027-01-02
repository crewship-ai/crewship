package memory

import (
	"context"
	"errors"
	"testing"
)

var errAuthorityLost = errors.New("attempt lost its authority")

// TestMutate_AuthorityLostBeforePublicationPublishesNothing is INV-6 /
// T-F07: a run that passed the permission check but lost its attempt
// authority before the rename must not publish, and recovery must not
// publish its parked intent on its behalf later.
func TestMutate_AuthorityLostBeforePublicationPublishesNothing(t *testing.T) {
	f := newMutateFixture(t)
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	rev, sha := f.anchor(t)

	lost := false
	req := f.req("op_fenced", OpReplace, "late writer\n")
	req.ExpectedRevision = rev
	req.Authorize = func(context.Context) error {
		if lost {
			return errAuthorityLost
		}
		return nil
	}
	// The lease expires (or the item is re-claimed) after the first check
	// and after the intent is durable, i.e. right before the rename.
	req.testHook = func(step string) error {
		if step == "after_intent" {
			lost = true
		}
		return nil
	}
	if _, err := f.mutate(t, req); !errors.Is(err, errAuthorityLost) {
		t.Fatalf("want the lost-authority refusal, got %v", err)
	}
	if got := f.onDisk(t); got != "seed\n" {
		t.Fatalf("a fenced run published: %q", got)
	}
	if r, s := f.anchor(t); r != rev || s != sha {
		t.Fatalf("anchor moved for a fenced run: (%d, %s)", r, s)
	}
	assertPending(t, f, 0)

	recovered, _, err := RecoverPending(context.Background(), f.db, f.blobRoot)
	if err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	if recovered != 0 {
		t.Fatalf("recovery completed a fenced intent (%d)", recovered)
	}
	if got := f.onDisk(t); got != "seed\n" {
		t.Fatalf("recovery published a fenced intent: %q", got)
	}

	// The key is not wedged: the next authorised writer goes through.
	next := f.req("op_next", OpReplace, "current writer\n")
	next.ExpectedRevision = rev
	f.mustMutate(t, next)
	if got := f.onDisk(t); got != "current writer\n" {
		t.Fatalf("next writer = %q", got)
	}
}

// TestMutate_AuthorityIsCheckedAgainBeforeRename pins the second check: a
// write whose authority holds at both checks publishes normally.
func TestMutate_AuthorityIsCheckedAgainBeforeRename(t *testing.T) {
	f := newMutateFixture(t)
	calls := 0
	req := f.req("op_ok", OpReplace, "fresh\n")
	req.Authorize = func(context.Context) error { calls++; return nil }
	f.mustMutate(t, req)
	if calls != 2 {
		t.Fatalf("Authorize called %d times, want 2 (permission check and pre-publication fence)", calls)
	}
	if got := f.onDisk(t); got != "fresh\n" {
		t.Fatalf("file = %q", got)
	}
}
