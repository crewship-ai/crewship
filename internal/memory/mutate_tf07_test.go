package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// T-F07 (STUDY-AGENT-FORK-PARALLELISM §8, §6.7): a memory write publishes only
// under an authority checked after all of its I/O except the rename. Loss of
// authority is injected at three points (between the check and the
// publication, between the publication and the confirmation, after the
// confirmation), and for each the test asserts what the file, the anchor, the
// readers and recovery after a restart see. Time never sleeps: the lease is a
// fake clock the hooks move.

// tf07Fixture is a mutate fixture whose canonical file lives in an agent
// memory directory, so the three readers that matter can be pointed at it:
// the prompt builder (which reads the canonical path verbatim from the
// container, orchestrator/memory.go buildAgentMemoryBlockDetailed),
// memory.read (Dispatcher.handleRead) and the FTS index (Engine.Search).
type tf07Fixture struct {
	*mutateFixture
	actx AgentContext
}

func newTF07Fixture(t *testing.T) *tf07Fixture {
	t.Helper()
	actx := testAgentCtx(t)
	f := &mutateFixture{
		db:        testutil.MigratedSQLDB(t),
		dir:       actx.AgentMemoryDir,
		path:      filepath.Join(actx.AgentMemoryDir, "AGENT.md"),
		auditPath: "agent:alice/AGENT.md",
		blobRoot:  filepath.Join(t.TempDir(), "versions"),
	}
	return &tf07Fixture{mutateFixture: f, actx: actx}
}

// readersSee reports, for each reader, whether token is visible to it.
func (f *tf07Fixture) readersSee(t *testing.T, token string) map[string]bool {
	t.Helper()
	seen := map[string]bool{}

	raw, err := os.ReadFile(f.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prompt read: %v", err)
	}
	seen["prompt"] = strings.Contains(string(raw), token)

	res, err := NewDispatcher(f.actx).Dispatch(context.Background(), ToolCall{
		Name: "memory.read",
		Args: json.RawMessage(`{"tier":"AGENT"}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("memory.read: %v %+v", err, res)
	}
	seen["memory.read"] = strings.Contains(res.Content, token)

	eng, err := New(f.actx.AgentMemoryDir, DefaultConfig())
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	defer eng.Close()
	if err := eng.Reindex(); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	hits, err := eng.Search(context.Background(), token, 10)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	// Tokens are single words no other content shares, so any hit is one.
	seen["fts"] = len(hits) > 0
	return seen
}

func (f *tf07Fixture) assertNoReaderSees(t *testing.T, token string) {
	t.Helper()
	for reader, ok := range f.readersSee(t, token) {
		if ok {
			t.Errorf("%s sees %q, which was never published", reader, token)
		}
	}
}

func (f *tf07Fixture) assertEveryReaderSees(t *testing.T, token string) {
	t.Helper()
	seen := f.readersSee(t, token)
	for _, reader := range []string{"prompt", "memory.read", "fts"} {
		if !seen[reader] {
			t.Errorf("%s does not see the published %q", reader, token)
		}
	}
}

func (f *tf07Fixture) tempfiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.") {
			out = append(out, e.Name())
		}
	}
	return out
}

// fakeLease is a lease-backed authority on a fake clock: it holds while the
// lease outlives the clock by more than the publication margin, exactly as
// the API's authorizeRun does (memory.LeaseValidForPublication), and it can
// be revoked outright (a re-claim under a newer generation).
type fakeLease struct {
	now     time.Time
	expires time.Time
	revoked bool
	calls   int
}

var errLeaseLost = errors.New("run is not the current live attempt: lease lost")

func (l *fakeLease) authorize(context.Context) error {
	l.calls++
	if l.revoked || !LeaseValidForPublication(l.now, l.expires, DefaultPublicationLeaseMargin) {
		return errLeaseLost
	}
	return nil
}

func (l *fakeLease) recoverAuthorize(ctx context.Context, _ IntentAuthority) error {
	return l.authorize(ctx)
}

func newFakeLease() *fakeLease {
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	return &fakeLease{now: start, expires: start.Add(time.Minute)}
}

// seeded writes the base every case starts from and returns its revision.
func (f *tf07Fixture) seeded(t *testing.T) int64 {
	t.Helper()
	f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
	rev, _ := f.anchor(t)
	return rev
}

// restart is boot recovery with the given authority: what a new process does
// with whatever the old one left in the ledger.
func (f *tf07Fixture) restart(t *testing.T, authority RunAuthority) (recovered, fenced int) {
	t.Helper()
	recovered, fenced, err := RecoverPendingAuthorized(context.Background(), f.db, f.blobRoot, f.dir, authority)
	if err != nil {
		t.Fatalf("boot recovery: %v", err)
	}
	return recovered, fenced
}

// Point 1: authority lost between the permission check and the publication.
// The tempfile is already durable when the fence runs; the fence refuses, the
// tempfile is removed, nothing is renamed, the intent is settled, no reader
// sees the content and a restart does not complete it.
func TestTF07_LostBetweenCheckAndPublication(t *testing.T) {
	for _, loss := range []struct {
		name string
		lose func(*fakeLease)
	}{
		{"re-claimed under a newer generation", func(l *fakeLease) { l.revoked = true }},
		{"lease expired", func(l *fakeLease) { l.now = l.expires.Add(time.Second) }},
		{"lease inside the publication margin", func(l *fakeLease) {
			l.now = l.expires.Add(-DefaultPublicationLeaseMargin + time.Millisecond)
		}},
	} {
		t.Run(loss.name, func(t *testing.T) {
			f := newTF07Fixture(t)
			rev := f.seeded(t)
			_, seedSHA := f.anchor(t)
			lease := newFakeLease()

			req := f.req("op_late", OpReplace, "seed\nzqunpublished\n")
			req.ExpectedRevision = rev
			req.Authorize = lease.authorize
			var tempAtFence []string
			req.testHook = func(step string) error {
				switch step {
				case "after_prepare":
					tempAtFence = f.tempfiles(t)
					loss.lose(lease)
				case "after_authorize", "after_rename":
					t.Fatalf("reached %s after authority was lost", step)
				}
				return nil
			}
			if _, err := f.mutate(t, req); !errors.Is(err, errLeaseLost) || errors.Is(err, ErrAuthorityUnavailable) {
				t.Fatalf("err = %v, want the definitive lease refusal", err)
			}
			if len(tempAtFence) != 1 {
				t.Fatalf("tempfiles at the fence = %v, want exactly the prepared one", tempAtFence)
			}
			if left := f.tempfiles(t); len(left) != 0 {
				t.Fatalf("a refused publication left %v behind", left)
			}
			if f.onDisk(t) != "seed\n" {
				t.Fatalf("file = %q", f.onDisk(t))
			}
			if r, s := f.anchor(t); r != rev || s != seedSHA {
				t.Fatalf("anchor moved to (%d, %s)", r, s)
			}
			if got := mutationState(t, f.mutateFixture, "op_late"); got != mutationStateConflicted {
				t.Fatalf("intent = %q, want conflicted", got)
			}
			f.assertNoReaderSees(t, "zqunpublished")

			// Restart. Even an authority that would now say yes does not
			// revive a settled intent.
			if recovered, _ := f.restart(t, func(context.Context, IntentAuthority) error { return nil }); recovered != 0 {
				t.Fatalf("restart completed a fenced intent (%d)", recovered)
			}
			if f.onDisk(t) != "seed\n" {
				t.Fatalf("file after restart = %q", f.onDisk(t))
			}
			f.assertNoReaderSees(t, "zqunpublished")

			// A retry under the same operation id does not publish it either.
			lease.revoked, lease.now = false, lease.expires.Add(-time.Minute)
			req.testHook = nil
			if res, err := f.mutate(t, req); err == nil && res.Rejection == nil {
				t.Fatalf("retry of a fenced operation published: %+v", res)
			}
			f.assertNoReaderSees(t, "zqunpublished")
		})
	}
}

// Point 1, process death: the writer dies with the tempfile durable and the
// fence not yet run (a real crash removes nothing), and the run loses its
// authority while it is down. The stray tempfile is not a reader's input and
// a restart does not publish the intent.
func TestTF07_CrashBeforeFenceThenAuthorityLost(t *testing.T) {
	f := newTF07Fixture(t)
	rev := f.seeded(t)
	lease := newFakeLease()

	req := f.req("op_crash", OpReplace, "seed\nzqunpublished\n")
	req.ExpectedRevision = rev
	req.Authorize = lease.authorize
	req.testHook = crashAt("after_prepare")
	if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("crash: %v", err)
	}
	// The simulated crash unwinds through the deferred discard; a killed
	// process would not. Put back what it would have left.
	stray := filepath.Join(f.dir, "AGENT.md.tmp.00000000deadbeef")
	if err := os.WriteFile(stray, []byte("seed\nzqunpublished\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mutationState(t, f.mutateFixture, "op_crash"); got != mutationStateIntent {
		t.Fatalf("intent = %q, want pending", got)
	}
	f.assertNoReaderSees(t, "zqunpublished")

	lease.now = lease.expires.Add(time.Second)
	recovered, fenced := f.restart(t, lease.recoverAuthorize)
	if recovered != 0 || fenced != 1 {
		t.Fatalf("restart = recovered %d, fenced %d; want 0, 1", recovered, fenced)
	}
	if f.onDisk(t) != "seed\n" || mutationState(t, f.mutateFixture, "op_crash") != mutationStateConflicted {
		t.Fatalf("file %q, intent %q", f.onDisk(t), mutationState(t, f.mutateFixture, "op_crash"))
	}
	f.assertNoReaderSees(t, "zqunpublished")
}

// Recovery's own publication has the same fence: the run still holds its
// authority when recovery starts but loses it before the republish. Recovery
// checks it again with the tempfile durable, so the rename does not happen
// and nothing is left behind.
func TestTF07_RecoveryFenceAfterPrepare(t *testing.T) {
	f := newTF07Fixture(t)
	rev := f.seeded(t)

	req := f.req("op_crash", OpReplace, "seed\nzqunpublished\n")
	req.ExpectedRevision = rev
	req.testHook = crashAt("after_intent")
	if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("crash: %v", err)
	}

	calls := 0
	recovered, fenced := f.restart(t, func(context.Context, IntentAuthority) error {
		calls++
		if calls > 1 {
			return errLeaseLost
		}
		return nil
	})
	if calls != 2 || recovered != 0 || fenced != 1 {
		t.Fatalf("authority asked %d times, recovered %d, fenced %d; want 2, 0, 1", calls, recovered, fenced)
	}
	if left := f.tempfiles(t); len(left) != 0 {
		t.Fatalf("recovery left %v behind", left)
	}
	if f.onDisk(t) != "seed\n" || mutationState(t, f.mutateFixture, "op_crash") != mutationStateConflicted {
		t.Fatalf("file %q, intent %q", f.onDisk(t), mutationState(t, f.mutateFixture, "op_crash"))
	}
	f.assertNoReaderSees(t, "zqunpublished")
}

// Point 2: authority lost between the publication and the confirmation. The
// rename happened under an authority verified with only the rename left, so
// the write is the run's and is recorded: in-process the confirmation goes
// through, and after a crash at that point a restart confirms it even though
// the run's authority is gone by then.
func TestTF07_LostBetweenPublicationAndConfirm(t *testing.T) {
	t.Run("in process", func(t *testing.T) {
		f := newTF07Fixture(t)
		rev := f.seeded(t)
		lease := newFakeLease()
		req := f.req("op_pub", OpReplace, "seed\nzqpublished\n")
		req.ExpectedRevision = rev
		req.Authorize = lease.authorize
		req.testHook = func(step string) error {
			if step == "after_rename" {
				lease.revoked = true
			}
			return nil
		}
		res, err := f.mutate(t, req)
		if err != nil || res.Revision != rev+1 {
			t.Fatalf("published write: %v, revision %d", err, res.Revision)
		}
		if lease.calls != 2 {
			t.Fatalf("Authorize called %d times, want 2 (nothing re-checks after the rename)", lease.calls)
		}
		if got := mutationState(t, f.mutateFixture, "op_pub"); got != mutationStateConfirmed {
			t.Fatalf("intent = %q, want confirmed", got)
		}
		f.assertEveryReaderSees(t, "zqpublished")
	})

	t.Run("crash before confirm, restart without authority", func(t *testing.T) {
		f := newTF07Fixture(t)
		rev := f.seeded(t)
		lease := newFakeLease()
		req := f.req("op_pub", OpReplace, "seed\nzqpublished\n")
		req.ExpectedRevision = rev
		req.Authorize = lease.authorize
		req.testHook = func(step string) error {
			switch step {
			case "after_rename":
				lease.revoked = true
			case "before_confirm":
				return errSimulatedCrash
			}
			return nil
		}
		if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
			t.Fatalf("crash: %v", err)
		}
		recovered, fenced := f.restart(t, lease.recoverAuthorize)
		if recovered != 1 || fenced != 0 {
			t.Fatalf("restart = recovered %d, fenced %d; want 1, 0", recovered, fenced)
		}
		if r, _ := f.anchor(t); r != rev+1 {
			t.Fatalf("revision = %d, want %d", r, rev+1)
		}
		if got := mutationState(t, f.mutateFixture, "op_pub"); got != mutationStateConfirmed {
			t.Fatalf("intent = %q, want confirmed", got)
		}
		f.assertEveryReaderSees(t, "zqpublished")
	})
}

// Point 3: authority lost after the confirmation. The recorded write stays,
// a restart has nothing to do, and the next write under the lost authority is
// refused at the permission check without leaving an intent.
func TestTF07_LostAfterConfirm(t *testing.T) {
	f := newTF07Fixture(t)
	rev := f.seeded(t)
	lease := newFakeLease()
	req := f.req("op_pub", OpReplace, "seed\nzqpublished\n")
	req.ExpectedRevision = rev
	req.Authorize = lease.authorize
	f.mustMutate(t, req)
	lease.revoked = true

	if recovered, fenced := f.restart(t, lease.recoverAuthorize); recovered != 0 || fenced != 0 {
		t.Fatalf("restart touched a confirmed write: recovered %d, fenced %d", recovered, fenced)
	}
	f.assertEveryReaderSees(t, "zqpublished")

	next := f.req("op_after", OpReplace, "seed\nzqpublished\nzqafterloss\n")
	next.ExpectedRevision = rev + 1
	next.Authorize = lease.authorize
	if _, err := f.mutate(t, next); !errors.Is(err, errLeaseLost) {
		t.Fatalf("write after loss: %v", err)
	}
	if got := mutationState(t, f.mutateFixture, "op_after"); got != "" {
		t.Fatalf("a write refused at the permission check left an intent (%q)", got)
	}
	f.assertNoReaderSees(t, "zqafterloss")
	f.assertEveryReaderSees(t, "zqpublished")
}

// The fence on the lease clock: the clock moves while the tempfile is being
// prepared (the hook stands in for a slow write and fsync). A fence that still
// has more than the margin left passes and the write is recorded; one inside
// the margin (lease not yet expired) or past expiry is refused.
func TestTF07_FenceAgainstLeaseExpiry(t *testing.T) {
	for _, c := range []struct {
		name    string
		atFence func(expires time.Time) time.Time
		publish bool
	}{
		{"just outside the margin", func(e time.Time) time.Time { return e.Add(-DefaultPublicationLeaseMargin - time.Nanosecond) }, true},
		{"at the margin", func(e time.Time) time.Time { return e.Add(-DefaultPublicationLeaseMargin) }, false},
		{"inside the margin", func(e time.Time) time.Time { return e.Add(-time.Nanosecond) }, false},
		{"at expiry", func(e time.Time) time.Time { return e }, false},
		{"after expiry", func(e time.Time) time.Time { return e.Add(time.Second) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newTF07Fixture(t)
			rev := f.seeded(t)
			lease := newFakeLease()
			req := f.req("op_edge", OpReplace, "seed\nzqedge\n")
			req.ExpectedRevision = rev
			req.Authorize = lease.authorize
			req.testHook = func(step string) error {
				if step == "after_prepare" {
					lease.now = c.atFence(lease.expires)
				}
				return nil
			}
			res, err := f.mutate(t, req)
			if c.publish {
				if err != nil || res.Revision != rev+1 {
					t.Fatalf("publication with valid authority: %v, revision %d", err, res.Revision)
				}
				if got := mutationState(t, f.mutateFixture, "op_edge"); got != mutationStateConfirmed {
					t.Fatalf("intent = %q, want confirmed", got)
				}
				f.assertEveryReaderSees(t, "zqedge")
				return
			}
			if !errors.Is(err, errLeaseLost) {
				t.Fatalf("err = %v, want the lease refusal", err)
			}
			if got := mutationState(t, f.mutateFixture, "op_edge"); got != mutationStateConflicted {
				t.Fatalf("intent = %q, want conflicted", got)
			}
			if r, _ := f.anchor(t); r != rev {
				t.Fatalf("revision = %d, want %d", r, rev)
			}
			f.assertNoReaderSees(t, "zqedge")
		})
	}
}

// Only the rename follows the fence: once after_authorize is reached the
// tempfile is complete and the canonical file is still the base. A crash
// there leaves the intent pending (recovery decides from the base hash and
// asks the authority), never a half-published file.
func TestTF07_NothingButTheRenameFollowsTheFence(t *testing.T) {
	f := newTF07Fixture(t)
	rev := f.seeded(t)
	req := f.req("op_x", OpReplace, "seed\nzqfenced\n")
	req.ExpectedRevision = rev
	var order []string
	req.Authorize = func(context.Context) error { order = append(order, "authorize"); return nil }
	req.testHook = func(step string) error {
		order = append(order, step)
		if step == "after_authorize" {
			if f.onDisk(t) != "seed\n" {
				t.Errorf("canonical file changed before the rename: %q", f.onDisk(t))
			}
			tmp := f.tempfiles(t)
			if len(tmp) != 1 {
				t.Fatalf("tempfiles at the fence = %v", tmp)
			}
			body, err := os.ReadFile(filepath.Join(f.dir, tmp[0]))
			if err != nil || string(body) != "seed\nzqfenced\n" {
				t.Errorf("prepared tempfile = %q, %v", body, err)
			}
			return errSimulatedCrash
		}
		return nil
	}
	if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("crash: %v", err)
	}
	want := "authorize,before_intent,after_intent,after_prepare,authorize,after_authorize"
	if got := strings.Join(order, ","); got != want {
		t.Fatalf("order = %s, want %s", got, want)
	}
	if got := mutationState(t, f.mutateFixture, "op_x"); got != mutationStateIntent {
		t.Fatalf("intent = %q, want pending", got)
	}
	f.assertNoReaderSees(t, "zqfenced")
}
