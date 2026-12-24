package backup_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/writerlease"
)

// cardPictureFile is the small copy kept beside an attached picture.
var cardPictureFile = "attachments/ws_cards/ab/" + strings.Repeat("ab", 32) + ".card2"

// seedRegenerableCaches writes the caches the server rebuilds on its own: a
// staged agent CLI generation, a downloaded devcontainer feature and a card
// picture.
func seedRegenerableCaches(t *testing.T, output string) {
	t.Helper()
	for p, mode := range map[string]os.FileMode{
		filepath.Join(output, ".runtime", "agent-cli", "crewship-agent-cli-0123"): 0o555,
		filepath.Join(output, ".runtime", "crewship-sidecar"):                     0o755,
		filepath.Join(output, "feature-cache", "3f2a", "bootstrap.sh"):            0o755,
		filepath.Join(output, filepath.FromSlash(cardPictureFile)):                0o640,
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatal(err)
		}
	}
}

func cacheNotes(rep *backup.RecoverReport) []string {
	var out []string
	for _, n := range rep.Notes {
		if strings.Contains(n, "regenerable cache") {
			out = append(out, n)
		}
	}
	return out
}

func assertNoCacheLanded(t *testing.T, target string) {
	t.Helper()
	out := backup.RecoveredStoreDir(target, backup.StoreOutput)
	for _, d := range []string{".runtime", "feature-cache", cardPictureFile} {
		if _, err := os.Lstat(filepath.Join(out, d)); !os.IsNotExist(err) {
			t.Errorf("%s landed in the recovered output store (err %v)", d, err)
		}
	}
}

// A new bundle leaves the caches out, and an executable inside them is no
// mode_lost gap; an executable in real crew output still is.
func TestInstanceCreateLeavesOutRegenerableCaches(t *testing.T) {
	f := newInstanceFixture(t)
	seedRegenerableCaches(t, f.paths.Output)
	script := filepath.Join(f.paths.Output, "crews", "c_lab", "build.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)
	var modes *backup.IncompleteItem
	for i, it := range created.Manifest.Contents.Incomplete {
		if it.Kind == backup.IncompleteModeLost {
			modes = &created.Manifest.Contents.Incomplete[i]
		}
	}
	if modes == nil || modes.Count != 1 || !strings.Contains(modes.Detail, "crews/c_lab/build.sh") {
		t.Errorf("lost mode item = %+v, want only the crew script", modes)
	}
	target := filepath.Join(t.TempDir(), "data")
	rep, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: target})
	if err != nil {
		t.Fatal(err)
	}
	assertNoCacheLanded(t, target)
	if n := cacheNotes(rep); len(n) != 0 {
		t.Errorf("a bundle without caches reported skipped caches: %v", n)
	}
	got, err := os.Stat(filepath.Join(backup.RecoveredStoreDir(target, backup.StoreOutput), "crews", "c_lab", "build.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && got.Mode().Perm() != 0o600 {
		t.Errorf("recovered crew file mode = %v, want 0600", got.Mode().Perm())
	}
}

// An older bundle that carries the caches recovers without them: the skipped
// files are a note, not a missing-file gap, and a forced recover over the
// result validates the same bundle on Linux.
func TestInstanceRecoverSkipsCarriedRegenerableCaches(t *testing.T) {
	f := newInstanceFixture(t)
	seedRegenerableCaches(t, f.paths.Output)
	undo := backup.SetCarryRegenerableCachesForTest(true)
	created := f.create(t, true)
	undo()
	target := filepath.Join(t.TempDir(), "data")
	notesPath := filepath.Join(backup.RecoveredStoreDir(target, backup.StoreOutput), "crews", "c_lab", "notes.md")
	for _, force := range []bool{false, true} {
		const edited = "edited after normal recovery"
		if force && runtime.GOOS != "linux" {
			if err := os.WriteFile(notesPath, []byte(edited), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		rep, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: target, Force: force})
		if force && runtime.GOOS != "linux" {
			if !errors.Is(err, writerlease.ErrUnsupportedStorage) {
				t.Fatalf("forced recovery: got %v, want ErrUnsupportedStorage", err)
			}
			if got, err := os.ReadFile(notesPath); err != nil || string(got) != edited {
				t.Fatalf("output after refused recovery = %q, err %v", got, err)
			}
			assertNoCacheLanded(t, target)
			return
		}
		if err != nil {
			t.Fatalf("recover (force %v): %v", force, err)
		}
		assertNoCacheLanded(t, target)
		notes := cacheNotes(rep)
		if len(notes) != 1 || !strings.Contains(notes[0], "skipped 4 regenerable cache file(s)") || !strings.Contains(notes[0], "output store") {
			t.Errorf("force %v: cache notes = %v, want one note for 4 files", force, notes)
		}
		for _, it := range rep.Incomplete {
			if it.Kind == backup.IncompleteFileMissing || it.Kind == backup.IncompleteFileMismatch {
				t.Errorf("force %v: skipped caches reported as a gap: %+v", force, it)
			}
		}
		if got, err := os.ReadFile(notesPath); err != nil || string(got) != "working notes" {
			t.Fatalf("force %v: recovered crew output = %q, err %v", force, got, err)
		}
	}
}

// Directories a recover creates get the mode the server gives them; files
// stay 0600.
func TestInstanceRecoverLandsDirectoriesWithServerModes(t *testing.T) {
	f := newInstanceFixture(t)
	transcript := filepath.Join(f.paths.Output, "conversations", "s_1.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte("{}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)
	target := filepath.Join(t.TempDir(), "data")
	if _, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: target}); err != nil {
		t.Fatal(err)
	}
	out := backup.RecoveredStoreDir(target, backup.StoreOutput)
	attachments, err := filepath.Glob(filepath.Join(out, "attachments", "*", "*"))
	if err != nil || len(attachments) == 0 {
		t.Fatalf("no attachment directory landed: %v", err)
	}
	want := map[string]os.FileMode{
		out:                                  0o755,
		filepath.Join(out, "crews"):          0o755,
		filepath.Join(out, "crews", "c_lab"): 0o755,
		filepath.Join(out, "attachments"):    0o750,
		attachments[0]:                       0o750,
		filepath.Join(out, "conversations"):  0o750,
		filepath.Join(out, "conversations", "s_1.jsonl"):                                0o600,
		filepath.Join(out, "crews", "c_lab", "notes.md"):                                0o600,
		backup.RecoveredStoreDir(target, backup.StoreSkills):                            0o700,
		filepath.Join(backup.RecoveredStoreDir(target, backup.StoreSkills), "custom"):   0o700,
		filepath.Join(backup.RecoveredStoreDir(target, backup.StoreMemory), "versions"): 0o700,
	}
	for p, mode := range want {
		info, err := os.Stat(p)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s mode = %v, want %v", p, info.Mode().Perm(), mode)
		}
	}
}
