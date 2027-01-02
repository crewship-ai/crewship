package localfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/safepath"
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

func TestReadDirectRefusesAGuardedFileUnderAnyName(t *testing.T) {
	p := tempProvider(t)
	ctx := context.Background()
	if err := p.Write(ctx, "crew1/other/.codex/auth.json", bytes.NewReader([]byte("secret"))); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(ctx, "crew1/agent/report.md", bytes.NewReader([]byte("report"))); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(p.basePath, "crew1", "agent")
	if err := os.Link(filepath.Join(p.basePath, "crew1", "other", ".codex", "auth.json"), filepath.Join(agentDir, "hard.txt")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"crew1/other/.codex/auth.json", "crew1/agent/hard.txt"} {
		r, err := p.ReadDirect(ctx, name, guardedTestNames)
		if err == nil {
			r.Close()
		}
		if !errors.Is(err, ErrGuardedFile) {
			t.Errorf("%s: err = %v, want ErrGuardedFile", name, err)
		}
	}
	r, err := p.ReadDirect(ctx, "crew1/agent/report.md", guardedTestNames)
	if err != nil {
		t.Fatalf("ordinary file: %v", err)
	}
	defer r.Close()
	if b, _ := io.ReadAll(r); string(b) != "report" {
		t.Fatalf("content = %q", b)
	}
}

func TestReadDirectRefusesHistoricRunConfigAndAliases(t *testing.T) {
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
		r, err := p.ReadDirect(ctx, name, guardedTestNames)
		if r != nil {
			r.Close()
		}
		if !errors.Is(err, ErrGuardedFile) {
			t.Fatalf("%s: got %v, want guarded error", name, err)
		}
	}
	r, err := p.ReadDirect(ctx, ordinary, guardedTestNames)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}

func TestReadDirectCancellationDoesNotServeBytes(t *testing.T) {
	p := tempProvider(t)
	ctx, cancel := context.WithCancel(t.Context())
	const file = "crew1/agent/report.txt"
	if err := p.Write(ctx, file, bytes.NewReader([]byte("ordinary fixture"))); err != nil {
		t.Fatal(err)
	}
	cancel()
	r, err := p.ReadDirect(ctx, file, guardedTestNames)
	if r != nil {
		r.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want cancelled scan", err)
	}
}

// A link is never followed; where it leads is told apart from reading it.
func TestReadDirectNamesTheTargetOfALink(t *testing.T) {
	p, base := linkedTree(t)
	for name, target := range map[string]string{
		"docs":      "folder",    // a link to a link
		"gone":      "../none/x", // a folder that is not there
		"loop":      "loop",
		"container": "/output/x", // a path only the container has
	} {
		if err := os.Symlink(target, filepath.Join(base, "crewA/alex", name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(base, "crewB"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "crewB/x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../crewB/x", filepath.Join(base, "crewA/alex/out")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"file": "crewA/sam/docs/a.txt", "absolute": "crewA/sam/docs/a.txt", "folder/a.txt": "crewA/sam/docs/a.txt", "docs/a.txt": "crewA/sam/docs/a.txt",
		"dangling": "", "folder/none.txt": "", "gone": "", "loop": "", "container": "", "out": "",
	} {
		r, err := p.ReadDirect(t.Context(), "crewA/alex/"+name, guardedTestNames)
		if err == nil {
			r.Close()
		}
		if !errors.Is(err, safepath.ErrLink) {
			t.Errorf("%s: %v, want ErrLink", name, err)
		}
		if got, ok := p.LinkTarget("crewA/alex/" + name); got != want || ok != (want != "") {
			t.Errorf("%s leads to %q %v, want %q", name, got, ok, want)
		}
	}
	if err := os.Link(filepath.Join(base, "crewA/sam/docs/a.txt"), filepath.Join(base, "crewA/alex/hard")); err != nil {
		t.Fatal(err)
	}
	r, err := p.ReadDirect(t.Context(), "crewA/alex/hard", guardedTestNames)
	if err != nil {
		t.Fatalf("hard link: %v", err)
	}
	defer r.Close()
	if b, _ := io.ReadAll(r); string(b) != "original" {
		t.Errorf("hard link: %q", b)
	}
	if target, ok := p.LinkTarget("crewA/alex/own.txt"); ok {
		t.Errorf("an ordinary file leads to %q", target)
	}
}

func TestReadDirectHistoricalConfigParentIsFile(t *testing.T) {
	p := tempProvider(t)
	ctx := t.Context()
	const report = "crew1/agent/report.md"
	for _, name := range []string{report, "crew1/agent/runs/prior/.codex"} {
		if err := p.Write(ctx, name, bytes.NewBufferString("ordinary")); err != nil {
			t.Fatal(err)
		}
	}
	r, err := p.ReadDirect(ctx, report, guardedTestNames)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil || string(data) != "ordinary" {
		t.Fatalf("report: %q, %v", data, err)
	}
}

func TestReadDirectUnresolvedConfigFailsClosed(t *testing.T) {
	p := tempProvider(t)
	ctx := t.Context()
	const report = "crew1/agent/runs/prior/report.md"
	if err := p.Write(ctx, report, bytes.NewBufferString("ordinary")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".codex", filepath.Join(p.basePath, "crew1/agent/runs/prior/.codex")); err != nil {
		t.Fatal(err)
	}
	r, err := p.ReadDirect(ctx, report, guardedTestNames)
	if r != nil {
		r.Close()
		t.Fatal("reader returned after failed config lookup")
	}
	if err == nil {
		t.Fatal("missing config lookup error")
	}
}
