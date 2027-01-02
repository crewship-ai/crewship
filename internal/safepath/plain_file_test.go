//go:build !windows

package safepath

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func plainTree(t *testing.T) (string, *os.Root) {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"own/sub", "other"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"own/a.txt": "own", "own/sub/b.txt": "sub", "other/a.txt": "other"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return dir, root
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenPlainFile(t *testing.T) {
	dir, root := plainTree(t)
	must(t, os.Symlink("../other/a.txt", filepath.Join(dir, "own/file")))
	must(t, os.Symlink(filepath.Join(dir, "other/a.txt"), filepath.Join(dir, "own/absolute")))
	must(t, os.Symlink("../other", filepath.Join(dir, "own/folder")))
	must(t, os.Symlink("own", filepath.Join(dir, "alias")))
	must(t, os.Symlink("missing", filepath.Join(dir, "own/dangling")))
	must(t, os.Link(filepath.Join(dir, "other/a.txt"), filepath.Join(dir, "own/hard")))

	for name, want := range map[string]string{"own/a.txt": "own", "own/sub/b.txt": "sub"} {
		f, err := OpenPlainFile(root, name)
		must(t, err)
		body, err := io.ReadAll(f)
		_ = f.Close()
		if err != nil || string(body) != want {
			t.Errorf("%s = %q, %v", name, body, err)
		}
	}
	for _, name := range []string{"own/file", "own/absolute", "own/folder/a.txt", "alias/a.txt", "own/dangling", "own/hard"} {
		if f, err := OpenPlainFile(root, name); !errors.Is(err, ErrLink) {
			t.Errorf("%s: %v %v, want ErrLink", name, f, err)
		}
	}
	if _, err := OpenPlainFile(root, "own/none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	for _, name := range []string{"own", "own/sub", ".", "../x", "/etc/hosts", ""} {
		if f, err := OpenPlainFile(root, name); err == nil {
			t.Errorf("%q opened %v", name, f.Name())
		}
	}
}

// The entry changes between the open and its check, in both directions, for
// the file and for a folder above it. The links stay inside their folder: one
// that leaves it is refused when it is opened, before there is a check to beat.
// A link that takes the file's place while it is being opened for writing is
// refused before the file it leads to is emptied.
func TestCreatePlainFileRefusesASwap(t *testing.T) {
	dir, root := plainTree(t)
	own, err := OpenPlainDir(root, "own", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	name := filepath.Join(dir, "own", "x")
	must(t, os.Symlink("sub/b.txt", name))
	afterPlainOpen = func(string) {
		afterPlainOpen = nil
		must(t, os.Remove(name))
		must(t, os.WriteFile(name, []byte("decoy"), 0o644))
	}
	t.Cleanup(func() { afterPlainOpen = nil })
	if f, _, err := CreatePlainFile(own, "x", 0o644); !errors.Is(err, ErrLink) {
		t.Errorf("opened %v, err %v", f, err)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, "own/sub/b.txt")); string(body) != "sub" {
		t.Errorf("the file behind the link is now %q", body)
	}
}

func TestOpenPlainDirCreatesMissingFolders(t *testing.T) {
	dir, root := plainTree(t)
	if d, err := OpenPlainDir(root, "own/new/deep", 0); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing folder: %v %v", d, err)
	}
	for i := 0; i < 2; i++ {
		d, err := OpenPlainDir(root, "own/new/deep", 0o755)
		if err != nil {
			t.Fatal(err)
		}
		_ = d.Close()
	}
	if info, err := os.Stat(filepath.Join(dir, "own/new/deep")); err != nil || !info.IsDir() {
		t.Errorf("%v %v", info, err)
	}
	if d, err := OpenPlainDir(root, "own/a.txt/x", 0o755); err == nil {
		t.Errorf("opened %v below a file", d.Name())
	}
}

func TestOpenPlainFileRefusesASwap(t *testing.T) {
	for _, c := range []struct {
		name, path, swapped string
		before, after       func(dir string) error
	}{
		{"file link replaced by a file", "own/x", "x",
			func(d string) error { return os.Symlink("a.txt", filepath.Join(d, "own/x")) },
			func(d string) error { return os.WriteFile(filepath.Join(d, "own/x"), []byte("decoy"), 0o644) }},
		{"file replaced by a link", "own/a.txt", "a.txt", nil,
			func(d string) error { return os.Symlink("../other/a.txt", filepath.Join(d, "own/a.txt")) }},
		{"folder link replaced by a folder", "own/x/a.txt", "x",
			func(d string) error { return os.Symlink("sub", filepath.Join(d, "own/x")) },
			func(d string) error { return os.Mkdir(filepath.Join(d, "own/x"), 0o755) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, root := plainTree(t)
			if c.before != nil {
				must(t, c.before(dir))
			}
			swapped := false
			afterPlainOpen = func(name string) {
				if name != c.swapped || swapped {
					return
				}
				swapped = true
				must(t, os.Remove(filepath.Join(dir, "own", name)))
				must(t, c.after(dir))
			}
			t.Cleanup(func() { afterPlainOpen = nil })
			f, err := OpenPlainFile(root, c.path)
			if !errors.Is(err, ErrLink) || !swapped {
				t.Fatalf("opened %v, err %v, swapped %v", f, err, swapped)
			}
		})
	}
}
