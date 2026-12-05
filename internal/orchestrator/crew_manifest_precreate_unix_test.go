//go:build !windows

package orchestrator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runManifestPrecreate(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("/bin/sh", "-c", crewManifestPrecreateScript(path)).CombinedOutput(); err != nil {
		t.Fatalf("pre-create script: %v: %s", err, out)
	}
}

// The agent owns /crew. A manifest name it turned into a symlink must not be
// written through or chmodded through: as root that was a write and a 0666
// chmod on a file of the agent's choosing.
func TestCrewManifestPrecreate_NeverFollowsAPlantedSymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(dir, "manifest.json")
	if err := os.Symlink(victim, manifest); err != nil {
		t.Fatal(err)
	}
	runManifestPrecreate(t, manifest)
	st, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("symlink target mode = %v, want 0600 untouched", st.Mode().Perm())
	}
	if b, _ := os.ReadFile(victim); string(b) != "secret" {
		t.Errorf("symlink target rewritten: %q", b)
	}

	// A dangling link must not be created through either.
	dangling := filepath.Join(dir, "dangling.json")
	if err := os.Symlink(filepath.Join(dir, "created-through-link"), dangling); err != nil {
		t.Fatal(err)
	}
	runManifestPrecreate(t, dangling)
	if _, err := os.Lstat(filepath.Join(dir, "created-through-link")); err == nil {
		t.Error("the script created a file through a dangling symlink")
	}
}

func TestCrewManifestPrecreate_SeedsOnceAndKeepsExisting(t *testing.T) {
	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest.json")
	runManifestPrecreate(t, manifest)
	b, err := os.ReadFile(manifest)
	if err != nil || !strings.Contains(string(b), `"version":1`) {
		t.Fatalf("seeded manifest = %q, err %v", b, err)
	}
	if st, _ := os.Lstat(manifest); st.Mode().Perm() != 0o666 || !st.Mode().IsRegular() {
		t.Errorf("seeded manifest mode = %v, want a regular 0666 file", st.Mode())
	}
	if err := os.WriteFile(manifest, []byte(`{"version":1,"setup_commands":["x"]}`), 0o666); err != nil {
		t.Fatal(err)
	}
	runManifestPrecreate(t, manifest)
	if b, _ := os.ReadFile(manifest); !strings.Contains(string(b), `"x"`) {
		t.Errorf("existing manifest overwritten: %q", b)
	}
}
