//go:build !windows

package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider/localfs"
)

// linkedCrew has a chat file, a run record and links to them in an agent's
// home, and returns the server with its storage folder.
func linkedCrew(t *testing.T) (opsClient, string) {
	t.Helper()
	s, dir := newFileServer(t)
	for name, body := range map[string]string{
		"crewX/sam/attachments/chat/a/x.txt": "original",
		"crewX/alex/runs/r1/out.txt":         "original",
		"crewX/alex/own.txt":                 "own",
		"crewX/alex/pack/readme.md":          "readme",
		"crews/crewX/shared/a.txt":           "shared",
	} {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{
		"crewX/alex/file.txt":      "../sam/attachments/chat/a/x.txt",
		"crewX/alex/folder":        "../sam/attachments/chat/a",
		"crewX/alex/run.txt":       "runs/r1/out.txt",
		"crewX/alex/pack/link.txt": "../../sam/attachments/chat/a/x.txt",
	} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return opsClient{t, s}, dir
}

func targetsUntouched(t *testing.T, dir, op string) {
	t.Helper()
	for _, name := range []string{"crewX/sam/attachments/chat/a/x.txt", "crewX/alex/runs/r1/out.txt"} {
		if body, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(body) != "original" {
			t.Errorf("%s changed %s: %q %v", op, name, body, err)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "crewX/sam/attachments/chat/a")); err != nil || len(entries) != 1 {
		t.Errorf("%s changed the folder behind a link: %v %v", op, entries, err)
	}
}

// Files changes only the path the caller was allowed to change. The answer is
// the same whether or not the name exists behind the link.
func TestCrewFileOps_RefuseLinks(t *testing.T) {
	t.Parallel()
	const mkdir = "/crews/crewX/files/mkdir?path="
	for name, call := range map[string]func(c opsClient) (int, string){
		"save to a link": func(c opsClient) (int, string) {
			r := c.save("crewX/alex/file.txt", "new", nil)
			return r.Code, r.Body.String()
		},
		"save to a run link": func(c opsClient) (int, string) {
			r := c.save("crewX/alex/run.txt", "new", nil)
			return r.Code, r.Body.String()
		},
		"save over a linked file": func(c opsClient) (int, string) {
			r := c.save("crewX/alex/folder/x.txt", "new", nil)
			return r.Code, r.Body.String()
		},
		"save a new linked file": func(c opsClient) (int, string) {
			r := c.save("crewX/alex/folder/y.txt", "new", nil)
			return r.Code, r.Body.String()
		},
		"save only if new": func(c opsClient) (int, string) {
			r := c.save("crewX/alex/folder/x.txt", "new", map[string]string{"If-None-Match": "*"})
			return r.Code, r.Body.String()
		},
		"new folder": func(c opsClient) (int, string) {
			r := c.do("POST", mkdir+"crewX/alex/folder/sub", "", nil)
			return r.Code, r.Body.String()
		},
		"new folder, taken": func(c opsClient) (int, string) {
			r := c.do("POST", mkdir+"crewX/alex/folder/x.txt", "", nil)
			return r.Code, r.Body.String()
		},
		"move a link": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/file.txt", "crewX/alex/m.txt", false)
			return r.Code, r.Body.String()
		},
		"move a linked file": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/folder/x.txt", "crewX/alex/m.txt", false)
			return r.Code, r.Body.String()
		},
		"move a missing file": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/folder/none.txt", "crewX/alex/m.txt", false)
			return r.Code, r.Body.String()
		},
		"move into a link": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/own.txt", "crewX/alex/folder/own.txt", false)
			return r.Code, r.Body.String()
		},
		"move to shared": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/file.txt", "shared/m.txt", false)
			return r.Code, r.Body.String()
		},
		"copy a link": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/file.txt", "crewX/alex/m.txt", true)
			return r.Code, r.Body.String()
		},
		"copy a linked file": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/folder/x.txt", "shared/m.txt", true)
			return r.Code, r.Body.String()
		},
		"copy a folder with a link": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/pack", "shared/pack", true)
			return r.Code, r.Body.String()
		},
		"move a folder with a link": func(c opsClient) (int, string) {
			r := c.move("crewX/alex/pack", "shared/pack", false)
			return r.Code, r.Body.String()
		},
		"delete a linked file": func(c opsClient) (int, string) {
			r := c.do("DELETE", "/crews/crewX/files/delete?path=crewX/alex/folder/x.txt", "", nil)
			return r.Code, r.Body.String()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, dir := linkedCrew(t)
			code, body := call(c)
			if code != http.StatusConflict || !strings.Contains(body, "link") || strings.Contains(body, "attachments") {
				t.Errorf("%d %s, want a 409 that names a link and not its target", code, body)
			}
			targetsUntouched(t, dir, name)
			for _, copied := range []string{"crewX/alex/m.txt", "crews/crewX/shared/m.txt", "crews/crewX/shared/pack"} {
				if _, err := os.Lstat(filepath.Join(dir, copied)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s left %s: %v", name, copied, err)
				}
			}
			if own, _ := os.ReadFile(filepath.Join(dir, "crewX/alex/own.txt")); string(own) != "own" {
				t.Errorf("own.txt is %q", own)
			}
		})
	}
	// A link can always be removed, also one that leads out of the crew and one
	// in the crew's root that leads to an agent's home.
	for name, target := range map[string]string{
		"crewX/alex/file.txt": "", "crewX/alex/other-crew": "../../crewY/sam/b.txt", "crewX/alex/outside": "/etc/hosts",
		"crewX/home": "alex", "crewX/other-crew": "../crewY/sam",
	} {
		t.Run("delete "+name, func(t *testing.T) {
			t.Parallel()
			c, dir := linkedCrew(t)
			other := filepath.Join(dir, "crewY/sam/b.txt")
			if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(other, []byte("other"), 0o644); err != nil {
				t.Fatal(err)
			}
			if target != "" {
				if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			if r := c.do("DELETE", "/crews/crewX/files/delete?path="+name, "", nil); r.Code != http.StatusOK {
				t.Errorf("%d %s", r.Code, r.Body)
			}
			if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the link is still there: %v", err)
			}
			if body, err := os.ReadFile(other); err != nil || string(body) != "other" {
				t.Errorf("the other crew's file: %q %v", body, err)
			}
			targetsUntouched(t, dir, "delete "+name)
		})
	}
}

// A folder that cannot be copied whole leaves nothing behind, so its name stays
// free for the next try.
func TestCrewFileOps_UnfinishedFolderCopyIsRemoved(t *testing.T) {
	for name, c := range map[string]struct {
		code int
		add  func(home string) error
	}{
		"a link": {http.StatusConflict, func(home string) error { return os.Symlink("a.txt", filepath.Join(home, "set/z.txt")) }},
		"generated configuration": {http.StatusForbidden, func(home string) error {
			return os.Link(filepath.Join(home, ".codex/auth.json"), filepath.Join(home, "set/z.txt"))
		}},
	} {
		for _, keep := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				client, dir := linkedCrew(t)
				home := filepath.Join(dir, "crewX/alex")
				for file, body := range map[string]string{".codex/auth.json": "PLACEHOLDER", "set/a.txt": "a"} {
					if err := os.MkdirAll(filepath.Dir(filepath.Join(home, file)), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(home, file), []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.add(home); err != nil {
					t.Fatal(err)
				}
				rr := client.move("crewX/alex/set", "shared/set", keep)
				if rr.Code != c.code {
					t.Errorf("%d %s, want %d", rr.Code, rr.Body, c.code)
				}
				if name == "a link" && !strings.Contains(rr.Body.String(), "contains a link") {
					t.Errorf("the message does not say where the link is: %s", rr.Body)
				}
				if _, err := os.Lstat(filepath.Join(dir, "crews/crewX/shared/set")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("an unfinished copy is left: %v", err)
				}
				if body, err := os.ReadFile(filepath.Join(home, "set/a.txt")); err != nil || string(body) != "a" {
					t.Errorf("the source changed: %q %v", body, err)
				}
			})
		}
	}
}

// swappedStorage puts an agent's home where a link was, right after the
// server saw the link.
type swappedStorage struct {
	*localfs.Provider
	swap func()
}

func (s swappedStorage) IsLink(ctx context.Context, path string) bool {
	link := s.Provider.IsLink(ctx, path)
	s.swap()
	return link
}

// Run records stay: only a link in the crew's root may be removed there, never
// a home or its runs folder, whatever takes the link's place.
func TestCrewFileOps_RunRecordsSurviveALinkInTheCrewRoot(t *testing.T) {
	del := func(c opsClient, p string) int {
		return c.do("DELETE", "/crews/crewX/files/delete?path="+p, "", nil).Code
	}
	c, dir := linkedCrew(t)
	if err := os.Symlink("alex", filepath.Join(dir, "crewX/home")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"crewX/alex", "crewX/alex/runs", "crewX/alex/runs/r1", "crewX/alex/runs/r1/out.txt"} {
		if code := del(c, p); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", p, code)
		}
	}
	if code := del(c, "crewX/home/runs/r1/out.txt"); code == http.StatusOK {
		t.Error("a run record was removed through a link")
	}
	if rr := c.move("crewX/home", "crewX/alex/home", false); rr.Code < 400 {
		t.Errorf("a link in the crew root was moved: %d", rr.Code)
	}
	targetsUntouched(t, dir, "refused deletes")

	c.s.storage = swappedStorage{Provider: c.s.storage.(*localfs.Provider), swap: func() {
		_ = os.Remove(filepath.Join(dir, "crewX/home"))
		if err := os.Rename(filepath.Join(dir, "crewX/alex"), filepath.Join(dir, "crewX/home")); err != nil {
			t.Error(err)
		}
	}}
	if code := del(c, "crewX/home"); code == http.StatusOK {
		t.Error("a home that replaced the link was reported deleted")
	}
	if body, err := os.ReadFile(filepath.Join(dir, "crewX/home/runs/r1/out.txt")); err != nil || string(body) != "original" {
		t.Errorf("run record: %q %v", body, err)
	}
}

// The same rule inside the crew container, where the scripts do the work.
func TestCrewFileScriptsRefuseLinks(t *testing.T) {
	t.Parallel()
	requireShellTools(t)
	run := func(t *testing.T, script string, env ...string) int {
		cmd := exec.Command("sh", "-c", script) // #nosec G204 — the script under test
		cmd.Env, cmd.Stdin = append(os.Environ(), env...), strings.NewReader("new")
		err := cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	}
	for _, c := range []struct {
		name, script, src, dest string
		code                    int
	}{
		{"save", crewFileWriteScript, "", "alex/new/deep/a.txt", 0},
		{"save over", crewFileWriteScript, "", "alex/own.txt", 0},
		{"save to a link", crewFileWriteScript, "", "alex/file.txt", 7},
		{"save to a folder link", crewFileWriteScript, "", "alex/folder", 7},
		{"save in a linked folder", crewFileWriteScript, "", "alex/folder/x.txt", 7},
		{"save below a linked folder", crewFileWriteScript, "", "alex/folder/new/x.txt", 7},
		{"delete in a linked folder", crewFileDeleteScript, "", "alex/folder/x.txt", 7},
		{"delete a link", crewFileDeleteScript, "", "alex/file.txt", 0},
		{"delete a link out", crewFileDeleteScript, "", "alex/out", 0},
		{"delete a link to a folder", crewFileDeleteScript, "", "alex/folder", 0},
		{"delete only a link", crewLinkDeleteScript, "", "alex/file.txt", 0},
		{"delete only a link out", crewLinkDeleteScript, "", "alex/out", 0},
		{"delete only a link, a folder", crewLinkDeleteScript, "", "alex/pack", 5},
		{"delete only a link, a file", crewLinkDeleteScript, "", "alex/own.txt", 5},
		{"delete only a link in a linked folder", crewLinkDeleteScript, "", "alex/folder/x.txt", 7},
		{"delete a missing file", crewFileDeleteScript, "", "alex/none.txt", 0},
		{"mkdir", crewFileOpScript + "\n# mkdir", "", "alex/new/deep", 0},
		{"mkdir in a linked folder", crewFileOpScript + "\n# mkdir", "", "alex/folder/new", 7},
		{"move", crewFileOpScript + "\n# move", "alex/own.txt", "alex/new/own.txt", 0},
		{"move a link", crewFileOpScript + "\n# move", "alex/file.txt", "alex/m.txt", 7},
		{"move a dangling link", crewFileOpScript + "\n# move", "alex/dangling", "alex/m.txt", 7},
		{"move out of a linked folder", crewFileOpScript + "\n# move", "alex/folder/x.txt", "alex/m.txt", 7},
		{"move into a linked folder", crewFileOpScript + "\n# move", "alex/own.txt", "alex/folder/own.txt", 7},
		{"copy out of a linked folder", crewFileOpScript + "\n# copy", "alex/folder/x.txt", "alex/m.txt", 7},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, dir := linkedCrew(t)
			if err := os.Symlink("none", filepath.Join(dir, "crewX/alex/dangling")); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(dir, "crewX/alex/out")); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, "crewX")
			op := c.script[strings.LastIndex(c.script, " ")+1:]
			code := run(t, c.script, "OP="+op, "DEST="+filepath.Join(out, c.dest), "FENCE="+out, "DEST_FENCE="+out,
				"SRC="+filepath.Join(out, c.src), "SRC_FENCE="+out)
			if code != c.code {
				t.Errorf("exit %d, want %d", code, c.code)
			}
			targetsUntouched(t, dir, c.name)
			if _, err := os.Stat(outside); err != nil {
				t.Errorf("%s changed a folder outside the crew: %v", c.name, err)
			}
		})
	}
}
