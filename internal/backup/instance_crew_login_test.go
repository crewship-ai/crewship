package backup

import (
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"
)

func TestInstanceCrewLoginFiles(t *testing.T) {
	const login = "crews/id/runs/ada/run1/.codex/auth.json"
	const config = "crews/id/runs/ada/run1/.codex/config.toml"
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(src, login)), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{login, config} {
		if err := os.WriteFile(filepath.Join(src, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	entries, _, _, err := copyTreeNoting(t.Context(), src, t.TempDir(), nil, nil, nil, StoreOutput)
	if err != nil || len(entries) != 1 || entries[0].Path != config {
		t.Fatalf("captured entries = %v, error %v", entries, err)
	}

	// The old bundle contains the login even though the current writer omits it.
	bundle := filepath.Join(t.TempDir(), "instance.tar.zst")
	prefix := instanceFilesPrefix + StoreOutput + "/"
	m, id := writeInstanceBundleWithEntries(t, bundle, instanceDBEntry, prefix+login, prefix+config)
	root := t.TempDir()
	ex, err := extractInstancePayload(t.Context(), RecoverOptions{BundlePath: bundle, Identities: []age.Identity{id}}, m, root)
	if err != nil {
		t.Fatal(err)
	}
	if ex.hashes[StoreOutput][login].SHA256 == "" || ex.skippedStoreFiles(StoreOutput).files != 1 {
		t.Fatal("missing verification of skipped legacy login")
	}
	out := RecoveredStoreDir(root, StoreOutput)
	if _, err := os.Lstat(filepath.Join(out, login)); !os.IsNotExist(err) {
		t.Fatalf("login after restore: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(out, config)); err != nil || string(b) != "planted" {
		t.Fatalf("config after restore: %q, %v", b, err)
	}
}
