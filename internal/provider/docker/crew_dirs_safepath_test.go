package docker

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/safepath"
)

// prepareCrewDirs reaches os.RemoveAll and rooted creation with paths built from the
// crew ID. EnsureCrewRuntime validates that ID before calling in, but the
// helper is the thing holding the filesystem sinks, so the barrier is pinned
// here: a caller that skips the outer check must not be able to write outside
// OutputBasePath.
func TestPrepareCrewDirs_RejectsUnsafeCrewID(t *testing.T) {
	base := t.TempDir()
	// A sibling of the base that a traversing ID would land in. If the guard
	// ever regresses, RemoveAll would delete this.
	outside := filepath.Join(filepath.Dir(base), "outside-"+filepath.Base(base))
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("seed outside dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outside) })

	p := &Provider{
		cfg:    Config{OutputBasePath: base},
		logger: slog.New(slog.DiscardHandler),
	}

	for _, id := range []string{
		"..",
		"../escape",
		"../" + filepath.Base(outside),
		"nested/child",
		"crews", "Workspaces", "secrets", ".runtime",
		"conversations", "Attachments", "avatars", "workspace-logos", "feature-cache", "catalog-cache", ".memory-locks",
		"with\x00nul",
		"",
	} {
		t.Run(strings.ReplaceAll(id, "\x00", "NUL"), func(t *testing.T) {
			_, err := p.prepareCrewDirs(provider.CrewConfig{ID: id, Slug: "slug"})
			if err == nil {
				t.Fatalf("prepareCrewDirs(%q) = nil error, want rejection", id)
			}
			if !errors.Is(err, safepath.ErrUnsafe) {
				t.Errorf("prepareCrewDirs(%q) error = %v, want safepath.ErrUnsafe", id, err)
			}
		})
	}

	if _, err := os.Stat(outside); err != nil {
		t.Errorf("sibling dir outside the base was touched: %v", err)
	}
}

// The happy path still produces the documented tree, all of it under the base.
func TestPrepareCrewDirs_CreatesTreeUnderBase(t *testing.T) {
	base := t.TempDir()
	p := &Provider{
		cfg:    Config{OutputBasePath: base},
		logger: slog.New(slog.DiscardHandler),
	}

	dirs, err := p.prepareCrewDirs(provider.CrewConfig{ID: "crew-abc123", Slug: "slug"})
	if err != nil {
		t.Fatalf("prepareCrewDirs: %v", err)
	}

	want := []string{
		filepath.Join(base, "crew-abc123"),
		filepath.Join(base, "workspaces", "crew-abc123"),
		filepath.Join(base, "crews", "crew-abc123"),
		filepath.Join(base, "crews", "crew-abc123", "shared"),
		filepath.Join(base, "crews", "crew-abc123", "agents"),
	}
	if len(dirs.all) != len(want) {
		t.Fatalf("dirs.all = %v, want %d entries", dirs.all, len(want))
	}
	for i, w := range want {
		if dirs.all[i] != w {
			t.Errorf("dirs.all[%d] = %q, want %q", i, dirs.all[i], w)
		}
		if err := safepath.EnsureInside(base, dirs.all[i]); err != nil {
			t.Errorf("dir %q escapes base: %v", dirs.all[i], err)
		}
		if st, err := os.Stat(w); err != nil || !st.IsDir() {
			t.Errorf("dir %q not created: %v", w, err)
		}
	}
	if dirs.output != want[0] || dirs.workspace != want[1] || dirs.crew != want[2] {
		t.Errorf("crewDirs fields mismatched: %+v", dirs)
	}
}

func TestBindOwnershipConfinesCrewPaths(t *testing.T) {
	for _, rt := range []string{"docker", "podman"} {
		for _, mode := range []string{"normal", "outside", "other-crew", "replaced", "parent-link", "child-link", "file"} {
			t.Run(rt+"/"+mode, func(t *testing.T) {
				f := &covRT{}
				cfg := covRTConfig(t)
				p := f.provider(t, cfg)
				p.detected.Runtime = rt
				dirs, err := p.prepareCrewDirs(provider.CrewConfig{ID: "one"})
				if err != nil {
					t.Fatal(err)
				}
				other, err := p.prepareCrewDirs(provider.CrewConfig{ID: "two"})
				if err != nil {
					t.Fatal(err)
				}
				outside := t.TempDir()
				switch mode {
				case "outside":
					dirs.all[0] = outside
				case "other-crew":
					dirs.crew = other.crew
				case "replaced":
					if err := os.Rename(dirs.output, dirs.output+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(dirs.output, 0700); err != nil {
						t.Fatal(err)
					}
				case "parent-link":
					parent := filepath.Dir(dirs.workspace)
					if err := os.Rename(parent, parent+".old"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outside, parent); err != nil {
						t.Fatal(err)
					}
					if _, err := p.prepareCrewDirs(provider.CrewConfig{ID: "one"}); !errors.Is(err, safepath.ErrUnsafe) {
						t.Fatalf("create through link: %v", err)
					}
					if _, err := os.Stat(filepath.Join(outside, "one")); !os.IsNotExist(err) {
						t.Fatalf("created outside base: %v", err)
					}
				case "child-link", "file":
					child := dirs.all[3]
					if err := os.Remove(child); err != nil {
						t.Fatal(err)
					}
					if mode == "file" {
						err = os.WriteFile(child, nil, 0600)
					} else {
						err = os.Symlink(other.crew, child)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if mode == "normal" {
					err = p.fixBindMountOwnership(t.Context(), "image", dirs, []string{"home"})
					if err != nil || len(f.creates) != 1 {
						t.Fatalf("ownership helper: %v, creates=%d", err, len(f.creates))
					}
					return
				}
				// Exercise both direct host chown and volume helper dispatch.
				for _, volumes := range [][]string{nil, {"home"}} {
					err = p.fixBindMountOwnership(t.Context(), "image", dirs, volumes)
					if !errors.Is(err, safepath.ErrUnsafe) || len(f.creates) != 0 {
						t.Fatalf("unsafe ownership request: %v, creates=%d", err, len(f.creates))
					}
				}
			})
		}
	}
}

func TestBindOwnershipCreateErrorPreservesSwapAndDaemonErrors(t *testing.T) {
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))
	p.detected.Runtime = "docker"
	dirs, err := p.prepareCrewDirs(provider.CrewConfig{ID: "one"})
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	before, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	f.createFn = func(container.CreateRequest) (string, int) {
		if err := os.Rename(dirs.output, dirs.output+".old"); err != nil {
			t.Error(err)
		} else if err := os.Symlink(outside, dirs.output); err != nil {
			t.Error(err)
		}
		return "", http.StatusInternalServerError
	}
	if err := p.fixBindMountOwnership(t.Context(), "image", dirs, []string{"home"}); !errors.Is(err, safepath.ErrUnsafe) || !strings.Contains(err.Error(), "create failed") {
		t.Fatalf("redirected bind on create failure: %v", err)
	}
	after, err := os.Stat(outside)
	if err != nil || after.Mode() != before.Mode() {
		t.Fatalf("create failure changed outside directory: %v, %v", after, err)
	}
}

func TestBindOwnershipRechecksSuccessfulCreateBeforeStart(t *testing.T) {
	for _, rt := range []string{"docker", "podman"} {
		for _, replacement := range []string{"directory", "symlink"} {
			t.Run(rt+"/"+replacement, func(t *testing.T) {
				cfg := covRTConfig(t)
				target := filepath.Join(cfg.OutputBasePath, "crews", "one", "agents")
				outside := t.TempDir()
				f := &covRT{createFn: func(container.CreateRequest) (string, int) {
					if err := os.Rename(target, target+".old"); err != nil {
						t.Error(err)
					} else if replacement == "directory" {
						if err := os.Mkdir(target, 0700); err != nil {
							t.Error(err)
						}
					} else if err := os.Symlink(outside, target); err != nil {
						t.Error(err)
					}
					return "owned-helper", http.StatusCreated
				}}
				p := f.provider(t, cfg)
				p.detected.Runtime = rt
				dirs, err := p.prepareCrewDirs(provider.CrewConfig{ID: "one"})
				if err != nil {
					t.Fatal(err)
				}
				err = p.fixBindMountOwnership(t.Context(), "image", dirs, []string{"home"})
				if !errors.Is(err, safepath.ErrUnsafe) || len(f.starts) != 0 || len(f.deletes) != 1 ||
					f.deletes[0] != "owned-helper" || strings.Contains(f.deleteQueries[0], "force=1") {
					t.Fatalf("err=%v starts=%v deletes=%v query=%v", err, f.starts, f.deletes, f.deleteQueries)
				}
			})
		}
	}
}

func TestBindOwnershipHelperErrors(t *testing.T) {
	for _, rt := range []string{"docker", "podman"} {
		for _, tc := range []struct{ stage, body, want string }{
			{"start", "", "start failed"},
			{"exit", `{"StatusCode":9}`, "status 9"},
			{"wait", `{"StatusCode":0,"Error":{"Message":"mount failed"}}`, "mount failed"},
		} {
			t.Run(rt+"/"+tc.stage, func(t *testing.T) {
				f := &covRT{waitBody: tc.body}
				if tc.stage == "start" {
					f.startFn = func(string) int { return http.StatusInternalServerError }
				}
				p := f.provider(t, covRTConfig(t))
				p.detected.Runtime = rt
				dirs, err := p.prepareCrewDirs(provider.CrewConfig{ID: "one"})
				if err != nil {
					t.Fatal(err)
				}
				err = p.fixBindMountOwnership(t.Context(), "image", dirs, []string{"home"})
				if err == nil || !strings.Contains(err.Error(), tc.want) || len(f.starts) != 1 || len(f.deletes) != 1 || f.deletes[0] != f.starts[0] {
					t.Fatalf("err=%v starts=%v deletes=%v", err, f.starts, f.deletes)
				}
			})
		}
	}
}
