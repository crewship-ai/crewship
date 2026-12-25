package backup_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
)

// An instance backup does not carry the compiled Craft engines of the data directory: they are
// native code of one server, which makes them again.
func TestInstanceBackupLeavesCompiledEnginesOut(t *testing.T) {
	f := newInstanceFixture(t)
	const name = "craft-compile-cache"
	entry := filepath.Join(filepath.Dir(f.paths.Output), name, "entry")
	if err := os.MkdirAll(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "module"), []byte("code"), 0o400); err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)
	dataDir := filepath.Join(t.TempDir(), "recovered")
	if _, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{
		BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: dataDir, Actor: "u_admin",
	}); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == name {
			t.Errorf("the backup carried %s", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
