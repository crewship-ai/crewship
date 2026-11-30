//go:build unix

package memory

import (
	"context"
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
		t.Skip("this process bypasses directory permissions")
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
	req.DeniedWrite = func(_ context.Context, content []byte) error {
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
	req.DeniedWrite = func(_ context.Context, content []byte) error {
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
