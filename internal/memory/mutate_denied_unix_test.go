//go:build unix

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// denyHostWrites leaves dir readable but not writable for this process, the
// way rootless Podman leaves a memory tree owned by the container's mapped uid.
func denyHostWrites(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	if f, err := os.Create(filepath.Join(dir, ".probe")); err == nil {
		_ = f.Close()
		_ = os.Remove(filepath.Join(dir, ".probe"))
		t.Fatal("run as an unprivileged user: this process bypasses directory permissions")
	}
}

func TestMutateRootedPublishesThroughDeniedWriteWhenHostIsRefused(t *testing.T) {
	f := newMutateFixture(t)
	parent := filepath.Join(f.dir, "agent")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	f.path = filepath.Join(parent, "AGENT.md")
	seed := f.req("seed", OpReplace, "inside\n")
	seed.StorageRoot = f.dir
	if _, err := MutateRooted(context.Background(), f.db, seed); err != nil {
		t.Fatal(err)
	}
	// A fresh tree has no in-tree sentinel the host could still open.
	if err := os.Remove(f.path + ".lock"); err != nil {
		t.Fatal(err)
	}
	denyHostWrites(t, parent)

	var published []string
	req := f.req("denied", OpAppend, "next\n")
	req.StorageRoot = f.dir
	req.DeniedWrite = func(_ context.Context, expectedSHA string, content []byte, fence func() error) error {
		if err := fence(); err != nil {
			return err
		}
		if expectedSHA != sha256Hex([]byte("inside\n")) {
			t.Fatalf("fallback base hash = %q", expectedSHA)
		}
		published = append(published, string(content))
		// Stand in for the container: it may write where the host may not.
		_ = os.Chmod(parent, 0o755)
		defer func() { _ = os.Chmod(parent, 0o555) }()
		return os.WriteFile(f.path, content, 0o644)
	}
	res, err := MutateRooted(context.Background(), f.db, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(published) != 1 || published[0] != "inside\nnext\n" {
		t.Fatalf("container publications = %q", published)
	}
	if got, _ := os.ReadFile(f.path); string(got) != "inside\nnext\n" || res.ContentSHA256 == "" {
		t.Fatalf("on disk %q, result %+v", got, res)
	}
	if _, err := os.Stat(deniedLockPath(f.dir, f.path)); err != nil {
		t.Fatalf("host lock sentinel: %v", err)
	}
	again, err := MutateRooted(context.Background(), f.db, req)
	if err != nil || !again.Idempotent || len(published) != 1 {
		t.Fatalf("retry: %+v %v, publications %d", again, err, len(published))
	}
}

func TestMutateRootedCreatesADeniedParentThroughDeniedWrite(t *testing.T) {
	f := newMutateFixture(t)
	root := filepath.Join(f.dir, "agent")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	denyHostWrites(t, root)
	f.path = filepath.Join(root, "daily", "2026-11-30.md")
	var published []string
	req := f.req("daily", OpAppend, "shipped\n")
	req.StorageRoot = f.dir
	req.DeniedWrite = func(_ context.Context, _ string, content []byte, fence func() error) error {
		if err := fence(); err != nil {
			return err
		}
		published = append(published, string(content))
		return nil
	}
	if _, err := MutateRooted(context.Background(), f.db, req); err != nil {
		t.Fatal(err)
	}
	if len(published) != 1 || published[0] != "shipped\n" {
		t.Fatalf("container publications = %q", published)
	}
}

func TestMutateRootedKeepsADeniedWriteAnErrorWithoutAContainerWriter(t *testing.T) {
	f := newMutateFixture(t)
	parent := filepath.Join(f.dir, "agent")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	f.path = filepath.Join(parent, "AGENT.md")
	denyHostWrites(t, parent)
	req := f.req("refused", OpAppend, "lost\n")
	req.StorageRoot = f.dir
	_, err := MutateRooted(context.Background(), f.db, req)
	if err == nil || !HostAccessDenied(err) {
		t.Fatalf("err = %v, want a host access denial", err)
	}
}

func TestRecoverPendingLeavesADeniedIntentForInlineRecovery(t *testing.T) {
	f := newMutateFixture(t)
	parent := filepath.Join(f.dir, "agent")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	f.path = filepath.Join(parent, "AGENT.md")
	seed := f.req("seed", OpReplace, "inside\n")
	seed.StorageRoot = f.dir
	if _, err := MutateRooted(context.Background(), f.db, seed); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path + ".lock"); err != nil {
		t.Fatal(err)
	}
	denyHostWrites(t, parent)

	// The container publication is interrupted after the intent.
	req := f.req("interrupted", OpAppend, "next\n")
	req.StorageRoot = f.dir
	req.DeniedWrite = func(context.Context, string, []byte, func() error) error { return errors.New("exec interrupted") }
	if _, err := MutateRooted(context.Background(), f.db, req); err == nil {
		t.Fatal("interrupted publication reported success")
	}
	var pending int
	if err := f.db.QueryRow(`SELECT count(*) FROM memory_mutations WHERE state='intent'`).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending intents = %d %v", pending, err)
	}

	// Boot recovery cannot write the tree and has no container: it must
	// neither fail nor touch the intent.
	if _, _, err := RecoverPendingUnderRoot(context.Background(), f.db, f.blobRoot, f.dir); err != nil {
		t.Fatalf("boot recovery: %v", err)
	}
	if err := f.db.QueryRow(`SELECT count(*) FROM memory_mutations WHERE state='intent'`).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending intents after boot = %d %v", pending, err)
	}

	// The next mutation completes it inline through the container.
	var published []string
	next := f.req("after-boot", OpAppend, "later\n")
	next.StorageRoot = f.dir
	next.RecoverAuthorize = func(context.Context, IntentAuthority) error { return nil }
	next.DeniedWrite = func(_ context.Context, _ string, content []byte, fence func() error) error {
		if err := fence(); err != nil {
			return err
		}
		published = append(published, string(content))
		_ = os.Chmod(parent, 0o755)
		defer func() { _ = os.Chmod(parent, 0o555) }()
		return os.WriteFile(f.path, content, 0o644)
	}
	if _, err := MutateRooted(context.Background(), f.db, next); err != nil {
		t.Fatal(err)
	}
	if len(published) != 2 || published[0] != "inside\nnext\n" || published[1] != "inside\nnext\nlater\n" {
		t.Fatalf("publications = %q", published)
	}
}

func TestMutateRootedRejectsStaleDelegatedWrite(t *testing.T) {
	f := newMutateFixture(t)
	parent := filepath.Join(f.dir, "agent")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	f.path = filepath.Join(parent, "AGENT.md")
	seed := f.req("seed", OpReplace, "base\n")
	seed.StorageRoot = f.dir
	if _, err := MutateRooted(t.Context(), f.db, seed); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path + ".lock"); err != nil {
		t.Fatal(err)
	}
	denyHostWrites(t, parent)

	req := f.req("stale", OpAppend, "UI update\n")
	req.StorageRoot = f.dir
	req.ExpectedSHA256 = sha256Hex([]byte("base\n"))
	local := []byte("base\nlocal update\n")
	req.DeniedWrite = func(ctx context.Context, expectedSHA string, content []byte, fence func() error) error {
		if err := fence(); err != nil {
			return err
		}
		if err := os.Chmod(parent, 0o755); err != nil {
			return err
		}
		defer func() { _ = os.Chmod(parent, 0o555) }()
		// The local writer commits between the host's read and publication.
		if err := PublishRootedCAS(ctx, f.dir, f.path, req.ExpectedSHA256, local); err != nil {
			return err
		}
		return PublishRootedCAS(ctx, f.dir, f.path, expectedSHA, content)
	}
	res, err := MutateRooted(t.Context(), f.db, req)
	if !errors.Is(err, ErrMemoryConflict) || res.MutationID == "" || res.ContentSHA256 != "" {
		t.Fatalf("stale write receipt %+v, error %v", res, err)
	}
	if got, err := os.ReadFile(f.path); err != nil || string(got) != string(local) {
		t.Fatalf("local update lost: %q, %v", got, err)
	}
	var state string
	if err := f.db.QueryRow("SELECT state FROM memory_mutations WHERE id = ?", res.MutationID).Scan(&state); err != nil || state != mutationStateConflicted {
		t.Fatalf("stale intent state %q, error %v", state, err)
	}
}

func TestDeniedDailyRestart(t *testing.T) {
	for _, mode := range []string{"refused", "legacy-live", "legacy-expired"} {
		t.Run(mode, func(t *testing.T) {
			f := newMutateFixture(t)
			parent := filepath.Join(f.dir, "agent")
			if err := os.Mkdir(parent, 0755); err != nil {
				t.Fatal(err)
			}
			f.path = filepath.Join(parent, "daily", "2026-12-18.md")
			denyHostWrites(t, parent)
			req := f.req("daily", OpAppend, "note\n")
			req.StorageRoot = f.dir
			req.DeniedWrite = func(context.Context, string, []byte, func() error) error { return ErrPublicationUnsupported }
			if mode != "refused" {
				req.testHook = crashAt("after_intent")
			}
			_, err := MutateRooted(t.Context(), f.db, req)
			if mode == "refused" && !errors.Is(err, ErrPublicationUnsupported) || mode != "refused" && !errors.Is(err, errSimulatedCrash) {
				t.Fatalf("first write: %v", err)
			}
			checks := 0
			authority := func(context.Context, IntentAuthority) error {
				checks++
				if mode == "legacy-expired" {
					return errors.New("expired")
				}
				return nil
			}
			_, _, err = RecoverPendingAuthorized(t.Context(), f.db, f.blobRoot, f.dir, authority)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Dir(f.path)); !os.IsNotExist(err) {
				t.Fatal("boot created a daily directory")
			}
			if mode == "refused" && checks != 0 || mode != "refused" && checks == 0 {
				t.Fatalf("authority checks: %d", checks)
			}
			if mode == "legacy-live" {
				assertPending(t, f, 1)
				req.testHook = nil
				req.RecoverAuthorize = authority
				req.DeniedWrite = func(ctx context.Context, sha string, content []byte, fence func() error) error {
					if err := os.Chmod(parent, 0755); err != nil {
						return err
					}
					return PublishRootedCASAuthorized(ctx, f.dir, f.path, sha, content, fence)
				}
				res, err := MutateRooted(t.Context(), f.db, req)
				if err != nil || !res.Idempotent || f.onDisk(t) != "note\n" {
					t.Fatalf("resume: %+v %v", res, err)
				}
			} else {
				var state string
				if err := f.db.QueryRow("SELECT state FROM memory_mutations WHERE operation_id='daily'").Scan(&state); err != nil || state != "conflicted" {
					t.Fatalf("state=%s err=%v", state, err)
				}
			}
			assertPending(t, f, 0)
		})
	}
}

func TestDelegatedFenceAfterLockAndPrepare(t *testing.T) {
	for _, mode := range []string{"write", "recover", "success"} {
		t.Run(mode, func(t *testing.T) {
			f := newMutateFixture(t)
			parent := filepath.Join(f.dir, "agent")
			if err := os.Mkdir(parent, 0755); err != nil {
				t.Fatal(err)
			}
			f.path = filepath.Join(parent, "AGENT.md")
			seed := f.req("seed", OpReplace, "base\n")
			seed.StorageRoot = f.dir
			if _, err := MutateRooted(t.Context(), f.db, seed); err != nil {
				t.Fatal(err)
			}
			// Deliberately keep the writable lock in the read-only directory.
			denyHostWrites(t, parent)
			req := f.req("pending", OpAppend, "edit\n")
			req.StorageRoot = f.dir
			expired := errors.New("lease expired")
			var lost atomic.Bool
			checked := false
			check := func(context.Context) error {
				if lost.Load() {
					checked = true
					tmp, _ := filepath.Glob(f.path + ".tmp.*")
					if len(tmp) != 1 {
						t.Errorf("fence must see one prepared file, got %v", tmp)
					}
					return expired
				}
				return nil
			}
			req.Authorize = check
			req.RecoverAuthorize = func(ctx context.Context, _ IntentAuthority) error { return check(ctx) }
			req.DeniedWrite = func(ctx context.Context, sha string, content []byte, fence func() error) error {
				if err := os.Chmod(parent, 0755); err != nil {
					return err
				}
				local := NewFileLock(f.path + ".lock")
				bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				if err := local.LockContext(bounded); err != nil {
					return err
				}
				done := make(chan error, 1)
				go func() { done <- PublishRootedCASAuthorized(bounded, f.dir, f.path, sha, content, fence) }()
				select {
				case err := <-done:
					_ = local.Unlock()
					t.Fatalf("passed a held lock: %v", err)
				case <-time.After(40 * time.Millisecond):
				}
				lost.Store(mode != "success")
				if err := local.Unlock(); err != nil {
					t.Fatal(err)
				}
				return <-done
			}
			if mode == "recover" {
				req.testHook = crashAt("after_intent")
				if _, err := MutateRooted(t.Context(), f.db, req); !errors.Is(err, errSimulatedCrash) {
					t.Fatal(err)
				}
				req.testHook = nil
				// Boot can lock but cannot prepare a tempfile or delegate.
				n, c, err := RecoverPendingAuthorized(t.Context(), f.db, f.blobRoot, f.dir, req.RecoverAuthorize)
				if err != nil || n != 0 || c != 0 || f.onDisk(t) != "base\n" {
					t.Fatalf("read-only boot: %d recovered, %d conflicts, %v", n, c, err)
				}
				assertPending(t, f, 1)
			}
			_, err := MutateRooted(t.Context(), f.db, req)
			if mode == "success" {
				if err != nil || f.onDisk(t) != "base\nedit\n" {
					t.Fatalf("handoff: %v", err)
				}
			} else {
				if !checked || !errors.Is(err, expired) && !errors.Is(err, ErrMemoryConflict) || f.onDisk(t) != "base\n" {
					t.Fatalf("late publication: checked=%v err=%v", checked, err)
				}
			}
			if tmp, _ := filepath.Glob(f.path + ".tmp.*"); len(tmp) != 0 {
				t.Fatal("leaked temp")
			}
			assertPending(t, f, 0)
		})
	}
}

// A writable directory permits rename even when the host cannot open the
// existing canonical lock. The host sentinel alone cannot exclude local edits.
func TestRecoveryWithInaccessibleCanonicalLock(t *testing.T) {
	for _, mode := range []string{"resume", "concurrent-edit", "already-renamed", "drift", "expired"} {
		t.Run(mode, func(t *testing.T) {
			f := newMutateFixture(t)
			ctx := t.Context()
			if err := os.WriteFile(f.path, []byte("base\n"), 0600); err != nil {
				t.Fatal(err)
			}
			req := f.req("redo", OpAppend, "note\n")
			req.StorageRoot = f.dir
			req.testHook = crashAt("after_intent")
			if mode == "already-renamed" {
				req.testHook = crashAt("after_rename")
			}
			if _, err := MutateRooted(ctx, f.db, req); !errors.Is(err, errSimulatedCrash) {
				t.Fatalf("interrupt: %v", err)
			}
			lock := f.path + ".lock"
			if err := os.Chmod(lock, 0); err != nil {
				t.Fatal(err)
			}
			if probe, err := os.OpenFile(lock, os.O_RDWR, 0); err == nil {
				probe.Close()
				t.Fatal("run as an unprivileged user: lock permissions bypassed")
			} else if !HostAccessDenied(err) {
				t.Fatal(err)
			}

			want, confirmed, conflicts := "base\n", 0, 0
			switch mode {
			case "already-renamed":
				want, confirmed = "base\nnote\n", 1
			case "drift":
				want, conflicts = "local\n", 1
				if err := os.WriteFile(f.path, []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
			case "expired":
				conflicts = 1
			}
			req.RecoverAuthorize = func(context.Context, IntentAuthority) error {
				if mode == "expired" {
					return errors.New("expired")
				}
				return nil
			}
			n, c, err := RecoverPendingAuthorized(ctx, f.db, f.blobRoot, f.dir, req.RecoverAuthorize)
			if err != nil || n != confirmed || c != conflicts || f.onDisk(t) != want {
				t.Fatalf("boot confirmed=%d conflicts=%d disk=%q err=%v", n, c, f.onDisk(t), err)
			}
			assertPending(t, f, 1-confirmed-conflicts)
			if confirmed+conflicts != 0 {
				return
			}

			req.testHook = nil
			req.Authorize = func(context.Context) error { return nil }
			req.DeniedWrite = func(context.Context, string, []byte, func() error) error { return ErrPublicationUnsupported }
			if err := RecoverOperationRooted(ctx, f.db, req); !errors.Is(err, ErrPublicationUnsupported) || f.onDisk(t) != want {
				t.Fatalf("old sidecar: %v, disk=%q", err, f.onDisk(t))
			}
			assertPending(t, f, 1)
			req.DeniedWrite = func(ctx context.Context, sha string, content []byte, fence func() error) error {
				// Stand in for the crew uid that has access to the lock.
				if err := os.Chmod(lock, 0600); err != nil {
					return err
				}
				if mode == "concurrent-edit" {
					if err := PublishRootedCAS(ctx, f.dir, f.path, sha256Hex([]byte("base\n")), []byte("local\n")); err != nil {
						t.Fatal(err)
					}
				}
				return PublishRootedCASAuthorized(ctx, f.dir, f.path, sha, content, fence)
			}
			err = RecoverOperationRooted(ctx, f.db, req)
			if mode == "concurrent-edit" {
				if !errors.Is(err, ErrMemoryConflict) || f.onDisk(t) != "local\n" {
					t.Fatalf("local edit: %v, disk=%q", err, f.onDisk(t))
				}
			} else if err != nil || f.onDisk(t) != "base\nnote\n" {
				t.Fatalf("resume: %v, disk=%q", err, f.onDisk(t))
			}
			assertPending(t, f, 0)
		})
	}
}
