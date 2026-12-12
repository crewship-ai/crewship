package localfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func tempProvider(t *testing.T) *Provider {
	t.Helper()
	p, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("new localfs provider: %v", err)
	}
	return p
}

func TestWriteAndRead(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()

	content := "hello world"
	if err := p.Write(ctx, "test.txt", bytes.NewReader([]byte(content))); err != nil {
		t.Fatal(err)
	}

	r, err := p.Read(ctx, "test.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	data, _ := io.ReadAll(r)
	if string(data) != content {
		t.Fatalf("expected %q, got %q", content, data)
	}
}

func TestWriteNestedPath(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()

	if err := p.Write(ctx, "a/b/c.txt", bytes.NewReader([]byte("nested"))); err != nil {
		t.Fatal(err)
	}

	exists, err := p.Exists(ctx, "a/b/c.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("expected file to exist")
	}
}

func TestList(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()

	if err := p.Write(ctx, "a.txt", bytes.NewReader([]byte("a"))); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(ctx, "b.txt", bytes.NewReader([]byte("b"))); err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureDir(ctx, "subdir"); err != nil {
		t.Fatal(err)
	}

	files, err := p.List(ctx, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(files))
	}
}

func TestListEmpty(t *testing.T) {
	p := tempProvider(t)
	files, err := p.List(context.Background(), "nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	if files != nil {
		t.Fatalf("expected nil, got %v", files)
	}
}

func TestDelete(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()

	if err := p.Write(ctx, "del.txt", bytes.NewReader([]byte("delete me"))); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, "del.txt"); err != nil {
		t.Fatal(err)
	}

	exists, err := p.Exists(ctx, "del.txt")
	if err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("expected file to not exist after delete")
	}
}

func TestPathTraversal(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()

	_, err := p.Read(ctx, "../../etc/passwd")
	if err == nil {
		t.Fatal("expected path traversal error")
	}
}

func TestEnsureDir(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()

	if err := p.EnsureDir(ctx, "a/b/c"); err != nil {
		t.Fatal(err)
	}

	full := filepath.Join(p.basePath, "a", "b", "c")
	info, err := os.Stat(full)
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() {
		t.Fatal("expected directory")
	}
}

func TestExists(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()

	exists, _ := p.Exists(ctx, "nope.txt")
	if exists {
		t.Fatal("expected false for missing file")
	}

	if err := p.Write(ctx, "yes.txt", bytes.NewReader([]byte("y"))); err != nil {
		t.Fatal(err)
	}
	exists, _ = p.Exists(ctx, "yes.txt")
	if !exists {
		t.Fatal("expected true for existing file")
	}
}

var guardedTestNames = []string{".codex/auth.json", ".mcp.json"}

func TestReadGuardedRefusesAGuardedFileUnderAnyName(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()
	if err := p.Write(ctx, "crew1/other/.codex/auth.json", bytes.NewReader([]byte("secret"))); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(ctx, "crew1/agent/report.md", bytes.NewReader([]byte("report"))); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(p.basePath, "crew1", "agent")
	if err := os.Symlink("../other/.codex/auth.json", filepath.Join(agentDir, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(p.basePath, "crew1", "other", ".codex", "auth.json"), filepath.Join(agentDir, "hard.txt")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"crew1/other/.codex/auth.json", "crew1/agent/alias.txt", "crew1/agent/hard.txt"} {
		r, err := p.ReadGuarded(ctx, name, guardedTestNames)
		if err == nil {
			r.Close()
		}
		if !errors.Is(err, ErrGuardedFile) {
			t.Errorf("%s: err = %v, want ErrGuardedFile", name, err)
		}
	}
	r, err := p.ReadGuarded(ctx, "crew1/agent/report.md", guardedTestNames)
	if err != nil {
		t.Fatalf("ordinary file: %v", err)
	}
	defer r.Close()
	if b, _ := io.ReadAll(r); string(b) != "report" {
		t.Fatalf("content = %q", b)
	}
}

func TestReadGuardedRefusesHistoricRunConfigAndAliases(t *testing.T) {
	p := tempProvider(t)
	ctx := t.Context()
	const config = "crew1/agent/runs/run-fixture/.mcp.json"
	const ordinary = "crew1/agent/runs/run-fixture/docs/.mcp.json"
	for _, name := range []string{config, ordinary} {
		if err := p.Write(ctx, name, bytes.NewReader([]byte("synthetic fixture"))); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(p.basePath, config), filepath.Join(p.basePath, "crew1/alias.json")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{config, "crew1/alias.json"} {
		r, err := p.ReadGuarded(ctx, name, guardedTestNames)
		if r != nil {
			r.Close()
		}
		if !errors.Is(err, ErrGuardedFile) {
			t.Fatalf("%s: got %v, want guarded error", name, err)
		}
	}
	r, err := p.ReadGuarded(ctx, ordinary, guardedTestNames)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}

func TestReadGuardedCancellationDoesNotServeBytes(t *testing.T) {
	p := tempProvider(t)
	ctx, cancel := context.WithCancel(t.Context())
	const file = "crew1/agent/report.txt"
	if err := p.Write(ctx, file, bytes.NewReader([]byte("ordinary fixture"))); err != nil {
		t.Fatal(err)
	}
	cancel()
	r, err := p.ReadGuarded(ctx, file, guardedTestNames)
	if r != nil {
		r.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want cancelled scan", err)
	}
}

func TestReadGuardedServesAnOrdinaryFileThroughALink(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()
	if err := p.Write(ctx, "crew1/agent/real.txt", bytes.NewReader([]byte("data"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", filepath.Join(p.basePath, "crew1", "agent", "alias.txt")); err != nil {
		t.Fatal(err)
	}
	r, err := p.ReadGuarded(ctx, "crew1/agent/alias.txt", guardedTestNames)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if b, _ := io.ReadAll(r); string(b) != "data" {
		t.Fatalf("content = %q", b)
	}
}

func TestReadGuardedRefusesALinkOutOfTheCrew(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()
	if err := p.Write(ctx, "crew2/agent/secret.txt", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p.basePath, "crew1", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../crew2/agent/secret.txt", filepath.Join(p.basePath, "crew1", "agent", "out.txt")); err != nil {
		t.Fatal(err)
	}
	if r, err := p.ReadGuarded(ctx, "crew1/agent/out.txt", guardedTestNames); err == nil {
		r.Close()
		t.Fatal("a link into another crew must be refused")
	}
}

func TestReadGuardedHistoricalConfigParentIsFile(t *testing.T) {
	p := tempProvider(t)
	ctx := t.Context()
	const report = "crew1/agent/report.md"
	for _, name := range []string{report, "crew1/agent/runs/prior/.codex"} {
		if err := p.Write(ctx, name, bytes.NewBufferString("ordinary")); err != nil {
			t.Fatal(err)
		}
	}
	r, err := p.ReadGuarded(ctx, report, guardedTestNames)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil || string(data) != "ordinary" {
		t.Fatalf("report: %q, %v", data, err)
	}
}

func TestReadGuardedUnresolvedConfigFailsClosed(t *testing.T) {
	p := tempProvider(t)
	ctx := t.Context()
	const report = "crew1/agent/runs/prior/report.md"
	if err := p.Write(ctx, report, bytes.NewBufferString("ordinary")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".codex", filepath.Join(p.basePath, "crew1/agent/runs/prior/.codex")); err != nil {
		t.Fatal(err)
	}
	r, err := p.ReadGuarded(ctx, report, guardedTestNames)
	if r != nil {
		r.Close()
		t.Fatal("reader returned after failed config lookup")
	}
	if err == nil {
		t.Fatal("missing config lookup error")
	}
}
