//go:build unix

package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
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
	req.DeniedWrite = func(_ context.Context, expectedSHA string, content []byte) error {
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
	req.DeniedWrite = func(_ context.Context, _ string, content []byte) error {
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
	req.DeniedWrite = func(context.Context, string, []byte) error { return errors.New("exec interrupted") }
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
	next.DeniedWrite = func(_ context.Context, _ string, content []byte) error {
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
	req.DeniedWrite = func(ctx context.Context, expectedSHA string, content []byte) error {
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
