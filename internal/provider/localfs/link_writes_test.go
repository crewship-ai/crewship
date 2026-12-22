package localfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// linkedTree has a file and a folder, and links to both beside them.
func linkedTree(t *testing.T) (*Provider, string) {
	t.Helper()
	p := tempProvider(t)
	for _, d := range []string{"crewA/alex", "crewA/sam/docs"} {
		if err := os.MkdirAll(filepath.Join(p.basePath, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"crewA/sam/docs/a.txt": "original", "crewA/alex/own.txt": "own"} {
		if err := os.WriteFile(filepath.Join(p.basePath, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"file":     "../sam/docs/a.txt",
		"absolute": filepath.Join(p.basePath, "crewA/sam/docs/a.txt"),
		"folder":   "../sam/docs",
		"dangling": "../sam/docs/none.txt",
	} {
		if err := os.Symlink(target, filepath.Join(p.basePath, "crewA/alex", name)); err != nil {
			t.Fatal(err)
		}
	}
	return p, p.basePath
}

// docsUntouched checks that the folder the links lead to is as it was made.
func docsUntouched(t *testing.T, base, op string) {
	t.Helper()
	docs := filepath.Join(base, "crewA/sam/docs")
	entries, err := os.ReadDir(docs)
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	body, _ := os.ReadFile(filepath.Join(docs, "a.txt"))
	info, err := os.Stat(filepath.Join(docs, "a.txt"))
	if len(entries) != 1 || string(body) != "original" || err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%s changed the folder behind a link: %v, a.txt %q %v", op, entries, body, err)
	}
}

// Every change lands at the path it names. A path that is a link, or goes
// through one, is refused.
func TestChangesDoNotFollowLinks(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(p *Provider) error{
		"write to a link":             func(p *Provider) error { return p.Write(ctx, "crewA/alex/file", strings.NewReader("new")) },
		"write to an absolute link":   func(p *Provider) error { return p.Write(ctx, "crewA/alex/absolute", strings.NewReader("new")) },
		"write to a dangling link":    func(p *Provider) error { return p.Write(ctx, "crewA/alex/dangling", strings.NewReader("new")) },
		"overwrite in a linked dir":   func(p *Provider) error { return p.Write(ctx, "crewA/alex/folder/a.txt", strings.NewReader("new")) },
		"new file in a linked dir":    func(p *Provider) error { return p.Write(ctx, "crewA/alex/folder/b.txt", strings.NewReader("new")) },
		"new folder in a linked dir":  func(p *Provider) error { return p.EnsureDir(ctx, "crewA/alex/folder/sub") },
		"delete in a linked dir":      func(p *Provider) error { return p.Delete(ctx, "crewA/alex/folder/a.txt") },
		"rename a link":               func(p *Provider) error { return p.Rename(ctx, "crewA/alex/file", "crewA/alex/moved") },
		"rename a linked dir":         func(p *Provider) error { return p.Rename(ctx, "crewA/alex/folder", "crewA/alex/moved") },
		"rename out of a linked dir":  func(p *Provider) error { return p.Rename(ctx, "crewA/alex/folder/a.txt", "crewA/alex/moved") },
		"rename into a linked dir":    func(p *Provider) error { return p.Rename(ctx, "crewA/alex/own.txt", "crewA/alex/folder/own.txt") },
		"rename below a linked dir":   func(p *Provider) error { return p.Rename(ctx, "crewA/alex/own.txt", "crewA/alex/folder/x/own.txt") },
		"rename onto a dangling link": func(p *Provider) error { return p.Rename(ctx, "crewA/alex/own.txt", "crewA/alex/dangling") },
	} {
		t.Run(name, func(t *testing.T) {
			p, base := linkedTree(t)
			if err := change(p); err == nil {
				t.Error("accepted")
			} else if name != "rename onto a dangling link" && !errors.Is(err, safepath.ErrLink) {
				t.Errorf("%v does not say the path is a link", err)
			}
			docsUntouched(t, base, name)
			if body, _ := os.ReadFile(filepath.Join(base, "crewA/alex/own.txt")); string(body) != "own" {
				t.Errorf("own.txt is %q", body)
			}
		})
	}
}

// Deleting a link removes the link and leaves what it leads to, wherever that
// is.
func TestDeleteRemovesTheLinkItself(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", "absolute", "folder", "dangling", "other crew", "other crew folder", "outside", "outside folder", "loop"} {
		p, base := linkedTree(t)
		other := filepath.Join(base, "crewB/sam")
		if err := os.MkdirAll(other, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(other, "b.txt"), []byte("other"), 0o600); err != nil {
			t.Fatal(err)
		}
		for link, target := range map[string]string{
			"other crew": "../../crewB/sam/b.txt", "other crew folder": "../../crewB/sam",
			"outside": outside, "outside folder": filepath.Dir(outside), "loop": "loop",
		} {
			if err := os.Symlink(target, filepath.Join(base, "crewA/alex", link)); err != nil {
				t.Fatal(err)
			}
		}
		ctx, path := context.Background(), "crewA/alex/"+name
		if err := p.Write(ctx, path, strings.NewReader("new")); !errors.Is(err, safepath.ErrLink) {
			t.Errorf("%s: write %v, want ErrLink", name, err)
		}
		if !p.IsLink(ctx, path) || p.IsLink(ctx, "crewA/alex/own.txt") {
			t.Errorf("%s: a link and a file are not told apart", name)
		}
		if err := p.Delete(ctx, path); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(base, path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", name, err)
		}
		docsUntouched(t, base, "delete "+name)
		for file, want := range map[string]string{outside: "outside", filepath.Join(other, "b.txt"): "other"} {
			if body, err := os.ReadFile(file); err != nil || string(body) != want {
				t.Errorf("delete %s changed %s: %q %v", name, file, body, err)
			}
		}
	}
}

// Only the last element may lead out: a folder on the way still may not.
func TestDeleteBehindALinkOutIsRefused(t *testing.T) {
	p, base := linkedTree(t)
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "crewA/alex/out")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"crewA/alex/out/victim.txt", "..", "../x", "crewA/../.."} {
		if err := p.Delete(context.Background(), path); err == nil {
			t.Errorf("%s: accepted", path)
		}
	}
	if _, err := os.Stat(victim); err != nil {
		t.Error(err)
	}
}
