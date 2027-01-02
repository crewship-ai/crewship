package localfs

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/crewship-ai/crewship/internal/safepath"
)

const savedKey = "crewA/alex/report.md"

// savedFile is storage with one file of the given mode in an agent's folder.
func savedFile(t *testing.T, mode os.FileMode) (p *Provider, dir string) {
	t.Helper()
	p = tempProvider(t)
	dir = filepath.Join(p.basePath, "crewA", "alex")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(dir, "report.md")
	if err := os.WriteFile(full, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
	return p, dir
}

func onSaveStep(t *testing.T, f func(step string, dir *os.Root, leaf string) error) {
	t.Helper()
	saveStep = f
	t.Cleanup(func() { saveStep = nil })
}

// wantOnly checks the content of the file and that no save left anything.
func wantOnly(t *testing.T, p *Provider, dir, content string) {
	t.Helper()
	if got, err := os.ReadFile(filepath.Join(dir, "report.md")); err != nil || string(got) != content {
		t.Errorf("content %q, %v; want %q", got, err, content)
	}
	for _, d := range []string{dir, filepath.Join(p.basePath, pendingSaves)} {
		entries, err := os.ReadDir(d)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		for _, e := range entries {
			if safepath.IsUnfinishedSave(e.Name()) {
				t.Errorf("%s is left in %s", e.Name(), d)
			}
		}
	}
}

func TestSaveFailureAtEachStepKeepsTheFile(t *testing.T) {
	for _, step := range []string{"sync", "rename"} {
		t.Run(step, func(t *testing.T) {
			p, dir := savedFile(t, 0o644)
			onSaveStep(t, func(s string, _ *os.Root, _ string) error {
				if s == step {
					return syscall.ENOSPC
				}
				return nil
			})
			if err := p.Write(context.Background(), savedKey, strings.NewReader("new")); !errors.Is(err, syscall.ENOSPC) {
				t.Errorf("err %v does not say the disk is full", err)
			}
			wantOnly(t, p, dir, "original")
		})
	}
}

// Execute bits stay, nobody else gets access, and the agent's group can write.
func TestSaveKeepsPermissions(t *testing.T) {
	for before, want := range map[os.FileMode]os.FileMode{0o755: 0o775, 0o644: 0o664, 0o600: 0o660, 0o444: 0o664} {
		p, dir := savedFile(t, before)
		if err := p.Write(context.Background(), savedKey, strings.NewReader("new")); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(dir, "report.md"))
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%o became %v, %v; want %o", before, info.Mode().Perm(), err, want)
		}
		wantOnly(t, p, dir, "new")
	}
}

// An agent's file the server may not give back to the agent is not taken over:
// the caller gets fs.ErrPermission with the content unread and writes it
// through the container.
func TestSaveDoesNotTakeOverAForeignFile(t *testing.T) {
	p, dir := savedFile(t, 0o664)
	keepOwner = func(*os.File, fs.FileInfo) error { return fs.ErrPermission }
	t.Cleanup(func() { keepOwner = ownerOf })
	body := strings.NewReader("new")
	if err := p.Write(context.Background(), savedKey, body); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("err %v, want ErrPermission", err)
	}
	if body.Len() != 3 {
		t.Error("the content was read, so it cannot be sent again")
	}
	wantOnly(t, p, dir, "original")
}

// What takes the name during a long upload is looked at again.
func TestSaveLooksAgainBeforeItReplaces(t *testing.T) {
	refuse := errors.New("version changed")
	for name, c := range map[string]struct {
		start  string // what has the name at the start: "file" or "none"
		during func(dir string) error
		still  func() error
		want   error
		left   string
	}{
		"a link takes the name of a file": {"file", func(d string) error {
			return errors.Join(os.Remove(filepath.Join(d, "report.md")), os.Symlink("other.md", filepath.Join(d, "report.md")))
		}, nil, safepath.ErrLink, "other"},
		"a link takes a free name":   {"none", func(d string) error { return os.Symlink("other.md", filepath.Join(d, "report.md")) }, nil, safepath.ErrLink, "other"},
		"a file takes a free name":   {"none", func(d string) error { return os.WriteFile(filepath.Join(d, "report.md"), []byte("agent"), 0o644) }, nil, fs.ErrExist, "agent"},
		"the caller no longer wants": {"file", nil, func() error { return refuse }, refuse, "original"},
	} {
		t.Run(name, func(t *testing.T) {
			p, dir := savedFile(t, 0o644)
			if err := os.WriteFile(filepath.Join(dir, "other.md"), []byte("other"), 0o644); err != nil {
				t.Fatal(err)
			}
			if c.start == "none" {
				if err := os.Remove(filepath.Join(dir, "report.md")); err != nil {
					t.Fatal(err)
				}
			}
			onSaveStep(t, func(step string, _ *os.Root, _ string) error {
				if step == "sync" && c.during != nil {
					return c.during(dir)
				}
				return nil
			})
			if err := p.WriteIf(context.Background(), savedKey, strings.NewReader("new"), c.still); !errors.Is(err, c.want) {
				t.Errorf("err %v, want %v", err, c.want)
			}
			if got, _ := os.ReadFile(filepath.Join(dir, "other.md")); string(got) != "other" {
				t.Errorf("the file behind the link is %q", got)
			}
			wantOnly(t, p, dir, c.left)
		})
	}
}

// After the last check, a link that takes the name is replaced and a taken
// free name is refused. What a link leads to never changes.
func TestSaveRaceAtTheRename(t *testing.T) {
	for _, existed := range []bool{true, false} {
		p, dir := savedFile(t, 0o644)
		name := filepath.Join(dir, "report.md")
		if err := os.WriteFile(filepath.Join(dir, "other.md"), []byte("other"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !existed {
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
		}
		onSaveStep(t, func(step string, d *os.Root, leaf string) error {
			if step != "rename" {
				return nil
			}
			_ = d.Remove(leaf)
			return d.Symlink("other.md", leaf)
		})
		err := p.Write(context.Background(), savedKey, strings.NewReader("new"))
		if existed && err != nil || !existed && !errors.Is(err, fs.ErrExist) {
			t.Errorf("existed %v: %v", existed, err)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "other.md")); string(got) != "other" {
			t.Errorf("existed %v: the file behind the link is %q", existed, got)
		}
		want := "new"
		if !existed {
			want = "other"
		}
		wantOnly(t, p, dir, want)
	}
}

// The folder is held open: moving it away and putting a link in its place
// does not redirect the save.
func TestSaveStaysInItsFolder(t *testing.T) {
	p, dir := savedFile(t, 0o644)
	victim := filepath.Join(p.basePath, "crewA", "sam")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, "report.md"), []byte("sam"), 0o644); err != nil {
		t.Fatal(err)
	}
	moved := dir + "-moved"
	onSaveStep(t, func(step string, _ *os.Root, _ string) error {
		if step != "rename" {
			return nil
		}
		return errors.Join(os.Rename(dir, moved), os.Symlink("sam", dir))
	})
	if err := p.Write(context.Background(), savedKey, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(victim, "report.md")); string(got) != "sam" {
		t.Errorf("the save went through the link: %q", got)
	}
	wantOnly(t, p, moved, "new")
}

func TestUnfinishedSaveIsHiddenAndRemovedAtTheNextStart(t *testing.T) {
	p, dir := savedFile(t, 0o644)
	ctx := context.Background()
	stopped := false
	onSaveStep(t, func(step string, _ *os.Root, _ string) error {
		if step != "sync" {
			return nil
		}
		for what, list := range map[string]func(context.Context, string) (int, error){
			"List": func(ctx context.Context, d string) (int, error) { f, err := p.List(ctx, d); return len(f), err },
			"ListRecursive": func(ctx context.Context, d string) (int, error) {
				f, err := p.ListRecursive(ctx, d)
				return len(f), err
			},
		} {
			if n, err := list(ctx, "crewA/alex"); err != nil || n != 1 {
				t.Errorf("%s shows %d entries during a save, %v", what, n, err)
			}
		}
		if n, err := p.List(ctx, "."); err != nil || len(n) != 1 {
			t.Errorf("the storage root shows %v, %v", n, err)
		}
		// Keep a copy of what a server that stops now leaves behind.
		stopped = true
		keep := t.TempDir()
		if err := os.CopyFS(keep, os.DirFS(p.basePath)); err != nil {
			t.Fatal(err)
		}
		next, err := New(keep)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := next.RemoveUnfinishedSaves(); n != 1 || err != nil {
			t.Errorf("removed %d, %v", n, err)
		}
		wantOnly(t, next, filepath.Join(keep, "crewA", "alex"), "original")
		return nil
	})
	if err := p.Write(ctx, savedKey, strings.NewReader("new")); err != nil || !stopped {
		t.Fatalf("%v, stopped %v", err, stopped)
	}
	wantOnly(t, p, dir, "new")
}

// A note can only ever remove the temporary file it is named after.
func TestRemoveUnfinishedSavesTrustsNoNote(t *testing.T) {
	p, dir := savedFile(t, 0o644)
	notes := filepath.Join(p.basePath, pendingSaves)
	if err := os.MkdirAll(notes, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, where := range map[string]string{
		".crewship-save.A": savedKey, "report.md": savedKey, ".crewship-save.B": "../../etc/.crewship-save.B",
		".crewship-save.C": "crewA/alex/.crewship-save.C", ".crewship-save.D": "",
	} {
		if err := os.WriteFile(filepath.Join(notes, name), []byte(where), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := p.RemoveUnfinishedSaves(); n != 0 {
		t.Errorf("removed %d files", n)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "report.md")); err != nil || string(got) != "original" {
		t.Errorf("%q, %v", got, err)
	}
}
