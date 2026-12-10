package stagedupload

import (
	"context"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/localfs"
)

func TestKey(t *testing.T) {
	cases := []struct {
		crew, key, want string
		ok              bool
	}{
		// Chat attachments keep the layout staged copies already have on disk.
		{"c1", "c1/alex/attachments/chat/a1/x.png", ".staged-uploads/c1/alex/attachments/chat/a1/x.png", true},
		{"c1", "c1/alex/attachments/chat/x.png", ".staged-uploads/c1/alex/attachments/chat/x.png", true},
		// Any working target of an agent's home.
		{"c1", "c1/alex/notes.md", ".staged-uploads/c1/alex/notes.md", true},
		{"c1", "c1/alex/inputs/q1/rates.csv", ".staged-uploads/c1/alex/inputs/q1/rates.csv", true},
		// The shared tree, under a segment no agent slug can take.
		{"c1", "crews/c1/shared/notes.md", ".staged-uploads/c1/.crew-shared/notes.md", true},
		{"c1", "crews/c1/shared/attachments/a/b", ".staged-uploads/c1/.crew-shared/attachments/a/b", true},
		// Never run records, in any letter case.
		{"c1", "c1/alex/runs/run1/out.txt", "", false},
		{"c1", "c1/alex/Runs/run1/out.txt", "", false},
		{"c1", "c1/alex/runs", "", false},
		// Not the crew root's own files, not another crew, no traversal.
		{"c1", "c1/notes.md", "", false},
		{"c1", "c1/.hidden/x", "", false},
		{"c1", "c2/alex/attachments/chat/x.png", "", false},
		{"c1", "c1/alex/attachments/../../x/attachments/y", "", false},
		{"c1", "crews/c1/shared/../../c2/x", "", false},
		{"c1", "crews/c2/shared/x", "", false},
		{"..", "../alex/attachments/chat/x", "", false},
	}
	for _, c := range cases {
		got, ok := Key(c.crew, c.key)
		if got != c.want || ok != c.ok {
			t.Errorf("Key(%q, %q) = %q %v, want %q %v", c.crew, c.key, got, ok, c.want, c.ok)
		}
		if ok {
			back, bok := StorageKey(c.crew, got)
			if !bok || back != c.key {
				t.Errorf("StorageKey(%q) = %q %v, want %q", got, back, bok, c.key)
			}
		}
	}
}

func TestIsRunRecord(t *testing.T) {
	for key, want := range map[string]bool{
		"c1/alex/runs":               true,
		"c1/alex/runs/r1/out.txt":    true,
		"c1/alex/RUNS/r1":            true,
		"c1/alex/inputs/runs/x":      false,
		"c1/alex/runs-old/x":         false,
		"c1/runs":                    false,
		"crews/c1/shared/runs/x.txt": false,
	} {
		if got := IsRunRecord("c1", key); got != want {
			t.Errorf("IsRunRecord(%q) = %v, want %v", key, got, want)
		}
	}
}

func write(t *testing.T, s provider.StorageProvider, key, body string) {
	t.Helper()
	if err := s.Write(context.Background(), key, strings.NewReader(body)); err != nil {
		t.Fatalf("write %s: %v", key, err)
	}
}

func TestPending_ListsWaitingFilesUnderTheirFutureKeys(t *testing.T) {
	ctx := context.Background()
	s, err := localfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, s, ".staged-uploads/c1/alex/inputs/rates.csv", "a,b")
	write(t, s, ".staged-uploads/c1/alex/notes.md", "n")
	write(t, s, ".staged-uploads/c1/sam/x.txt", "x")
	write(t, s, ".staged-uploads/c1/.crew-shared/plan.md", "p")

	paths := func(dir string) []string {
		t.Helper()
		files, err := Pending(ctx, s, "c1", dir, false)
		if err != nil {
			t.Fatalf("Pending(%s): %v", dir, err)
		}
		var out []string
		for _, f := range files {
			out = append(out, f.Path)
		}
		sort.Strings(out)
		return out
	}
	if got := strings.Join(paths("c1/alex"), ","); got != "c1/alex/inputs,c1/alex/notes.md" {
		t.Errorf("alex home = %s", got)
	}
	if got := strings.Join(paths("c1/alex/inputs"), ","); got != "c1/alex/inputs/rates.csv" {
		t.Errorf("alex inputs = %s", got)
	}
	if got := strings.Join(paths("crews/c1/shared"), ","); got != "crews/c1/shared/plan.md" {
		t.Errorf("shared = %s", got)
	}
	// The crew root shows agents' homes that so far exist only in staging,
	// never the shared staging segment.
	if got := strings.Join(paths("c1"), ","); got != "c1/alex,c1/sam" {
		t.Errorf("crew root = %s", got)
	}
	if got := paths("c1/nobody"); len(got) != 0 {
		t.Errorf("missing staging dir = %v", got)
	}
	if got := paths("c1/alex/runs"); len(got) != 0 {
		t.Errorf("runs have no staging = %v", got)
	}
}

// execRecorder is a container that records what Deliver asks it to write.
type execRecorder struct {
	provider.ContainerProvider
	mu     sync.Mutex
	writes map[string]string
	fences map[string]string
}

func (e *execRecorder) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	env := map[string]string{}
	for _, kv := range cfg.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	body, _ := io.ReadAll(cfg.Stdin)
	e.mu.Lock()
	e.writes[env["DEST"]] = string(body)
	e.fences[env["DEST"]] = env["FENCE"] + " as " + cfg.User
	e.mu.Unlock()
	return &provider.ExecResult{ExecID: "x", Reader: io.NopCloser(strings.NewReader(""))}, nil
}

func (e *execRecorder) ExecInspect(context.Context, string) (bool, int, error) {
	return false, 0, nil
}

func TestDeliver_WritesEachTreeInsideItsOwnMount(t *testing.T) {
	ctx := context.Background()
	s, err := localfs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, s, ".staged-uploads/c1/alex/attachments/chat/a1/x.png", "png")
	write(t, s, ".staged-uploads/c1/alex/inputs/rates.csv", "a,b")
	write(t, s, ".staged-uploads/c1/.crew-shared/plan.md", "plan")
	rec := &execRecorder{writes: map[string]string{}, fences: map[string]string{}}
	d := &Deliverer{Storage: s, Container: rec}

	n, err := d.Deliver(ctx, "c1", "ctr")
	if err != nil || n != 3 {
		t.Fatalf("Deliver = %d, %v; want 3, nil", n, err)
	}
	want := map[string][2]string{
		"/output/alex/attachments/chat/a1/x.png": {"png", "/output as 1001:1001"},
		"/output/alex/inputs/rates.csv":          {"a,b", "/output as 1001:1001"},
		"/crew/shared/plan.md":                   {"plan", "/crew/shared as 1001:1001"},
	}
	for dest, w := range want {
		if rec.writes[dest] != w[0] || rec.fences[dest] != w[1] {
			t.Errorf("%s: wrote %q fenced %q, want %q fenced %q", dest, rec.writes[dest], rec.fences[dest], w[0], w[1])
		}
	}
	if left, _ := s.ListRecursive(ctx, Root+"/c1"); len(left) != 0 {
		for _, f := range left {
			if !f.IsDir {
				t.Errorf("staged copy left after delivery: %s", f.Path)
			}
		}
	}
}

func TestLockPath_CoversItsSubtreeOnly(t *testing.T) {
	unlock := LockPath("c1", "c1/alex/inputs")
	for _, c := range []struct {
		crew, key string
		free      bool
	}{
		{"c1", "c1/alex/inputs/a.csv", false},
		{"c1", "c1/alex", false},
		{"c1", "c1/alex/inputs", false},
		{"c1", "c1/alex/inputs-2/a.csv", true},
		{"c1", "c1/sam/inputs/a.csv", true},
		{"c2", "c1/alex/inputs/a.csv", true},
	} {
		u, ok := tryLockPath(c.crew, c.key)
		if ok != c.free {
			t.Errorf("tryLockPath(%s, %s) = %v, want %v", c.crew, c.key, ok, c.free)
		}
		if ok {
			u()
		}
	}
	unlock()
	if u, ok := tryLockPath("c1", "c1/alex/inputs/a.csv"); !ok {
		t.Error("still busy after unlock")
	} else {
		u()
	}
}
