//go:build !windows

package memory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const outsideMarker = "content that belongs to someone else"

// crewTree builds a storage root with one agent of one crew and a file of
// another crew next to it.
func crewTree(t *testing.T) (agentMem, sharedMem, outsideDir string) {
	t.Helper()
	base := t.TempDir()
	agentMem = filepath.Join(base, "crews", "c1", "agents", "ann", ".memory")
	sharedMem = filepath.Join(base, "crews", "c1", "shared", ".memory")
	outsideDir = filepath.Join(base, "crews", "c2", "shared", ".memory")
	for _, dir := range []string{agentMem, sharedMem, outsideDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "note.md"), []byte(outsideMarker), 0o644); err != nil {
		t.Fatal(err)
	}
	return agentMem, sharedMem, outsideDir
}

// within fails the test instead of hanging the package when fn blocks.
func within(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the read did not return")
	}
}

func TestMemoryCardReadsStayInsideTheCrew(t *testing.T) {
	const slug = "0123456789abcdef"
	type target struct {
		name string
		path func(agentMem, sharedMem string) string
		read func(agentMem, sharedMem string) (string, error)
	}
	targets := []target{
		{"agent persona",
			func(a, _ string) string { return PersonaPaths{AgentDir: a}.AgentPath() },
			func(a, _ string) (string, error) {
				r, err := LoadPersona(PersonaPaths{AgentDir: a})
				return r.Content, err
			}},
		{"crew persona",
			func(_, s string) string { return PersonaPaths{CrewDir: s}.CrewPath() },
			func(_, s string) (string, error) {
				r, err := LoadPersona(PersonaPaths{CrewDir: s})
				return r.Content, err
			}},
		{"peer card",
			func(a, _ string) string { return PeerPaths{AgentDir: a}.CardPath(slug) },
			func(a, _ string) (string, error) { return LoadPeerCardBySlug(PeerPaths{AgentDir: a}, slug) }},
		{"user model",
			func(_, s string) string { return UserModelPaths{SharedDir: s}.ModelPath(slug) },
			func(_, s string) (string, error) { return LoadUserModelBySlug(UserModelPaths{SharedDir: s}, slug) }},
	}
	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("missing", func(t *testing.T) {
				a, s, _ := crewTree(t)
				if got, err := tc.read(a, s); got != "" || err != nil {
					t.Fatalf("got %q, %v", got, err)
				}
			})
			t.Run("plain", func(t *testing.T) {
				a, s, _ := crewTree(t)
				path := tc.path(a, s)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("own"), 0o644); err != nil {
					t.Fatal(err)
				}
				if got, err := tc.read(a, s); got != "own" || err != nil {
					t.Fatalf("got %q, %v", got, err)
				}
			})
			t.Run("linked file", func(t *testing.T) {
				a, s, out := crewTree(t)
				path := tc.path(a, s)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(out, "note.md"), path); err != nil {
					t.Fatal(err)
				}
				got, err := tc.read(a, s)
				if err == nil || strings.Contains(got, outsideMarker) {
					t.Fatalf("got %q, %v; want a refusal", got, err)
				}
			})
			t.Run("linked folder", func(t *testing.T) {
				a, s, out := crewTree(t)
				path := tc.path(a, s)
				if err := os.WriteFile(filepath.Join(out, filepath.Base(path)), []byte(outsideMarker), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(filepath.Dir(path)); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(out, filepath.Dir(path)); err != nil {
					t.Fatal(err)
				}
				got, err := tc.read(a, s)
				if err == nil || strings.Contains(got, outsideMarker) {
					t.Fatalf("got %q, %v; want a refusal", got, err)
				}
			})
			t.Run("named pipe", func(t *testing.T) {
				a, s, _ := crewTree(t)
				path := tc.path(a, s)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := syscall.Mkfifo(path, 0o644); err != nil {
					t.Fatal(err)
				}
				within(t, func() {
					if _, err := tc.read(a, s); err == nil {
						t.Error("a named pipe was read as a card")
					}
				})
			})
		})
	}
}

func TestListPeerAndUserSlugsStayInsideTheCrew(t *testing.T) {
	a, s, out := crewTree(t)
	if err := os.Symlink(out, filepath.Join(a, "peers")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(out, filepath.Join(s, "users")); err != nil {
		t.Fatal(err)
	}
	if got, err := ListPeerSlugs(PeerPaths{AgentDir: a}); err == nil || len(got) != 0 {
		t.Errorf("peers: %v, %v", got, err)
	}
	if got, err := ListUserModelSlugs(UserModelPaths{SharedDir: s}); err == nil || len(got) != 0 {
		t.Errorf("users: %v, %v", got, err)
	}
}

// The watcher is told about a changed name. A folder link above that name
// must not bring another crew's file into this agent's version history.
func TestAuditWatcherRefusesAFolderLinkOutOfTheCrew(t *testing.T) {
	base, db, j, _ := auditTestRig(t)
	own := filepath.Join(base, "crews", "crew_audit", "agents", "ann", ".memory")
	other := filepath.Join(base, "crews", "crew_other", "agents", "bob", ".memory", "daily")
	for _, dir := range []string{own, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "2026-12-23.md"), []byte(outsideMarker), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(own, "daily")); err != nil {
		t.Fatal(err)
	}
	err := auditOnePath(context.Background(), db, j, AuditWatcherConfig{BasePath: base, BlobRoot: filepath.Join(base, "versions")},
		filepath.Join(own, "daily", "2026-12-23.md"), quietLogger())
	if err == nil {
		t.Error("a file behind a folder link was accepted")
	} else {
		t.Logf("refused: %v", err)
	}
	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM memory_versions`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("%d versions recorded from another crew's file", rows)
	}
}
