package backup

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	sc, err := newStagingCipher()
	if err != nil {
		t.Fatal(err)
	}
	entries, _, _, err := copyTreeNoting(t.Context(), src, t.TempDir(), nil, sc, nil, StoreOutput)
	if err != nil || len(entries) != 1 || entries[0].Path != config {
		t.Fatalf("captured entries = %v, error %v", entries, err)
	}

	// The old bundle contains the login even though the current writer omits it.
	bundle := filepath.Join(t.TempDir(), "instance.tar.zst")
	prefix := instanceFilesPrefix + StoreOutput + "/"
	files := map[string]string{instanceDBEntry: "database fixture", prefix + login: "old login marker", prefix + config: "planted"}
	m, id := writeInstanceBundleWithEntries(t, bundle, files)
	root := t.TempDir()
	ex, err := extractInstancePayload(t.Context(), RecoverOptions{BundlePath: bundle, Identities: []age.Identity{id}}, m, root)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(files[prefix+login])))
	if ex.hashes[StoreOutput][login].SHA256 != digest || ex.skippedStoreFiles(StoreOutput).files != 1 {
		t.Fatal("missing verification of skipped legacy login")
	}
	out := RecoveredStoreDir(root, StoreOutput)
	if _, err := os.Lstat(filepath.Join(out, login)); !os.IsNotExist(err) {
		t.Fatalf("login after restore: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(out, config)); err != nil || string(b) != "planted" {
		t.Fatalf("config after restore: %q, %v", b, err)
	}

	if runtime.GOOS != "linux" {
		return
	}
	// The outer archive is valid. Only the index disagrees with the
	// bytes of the omitted file. Force must refuse to publish this generation.
	index, err := json.Marshal(InstanceIndex{Stores: map[string][]IndexEntry{StoreOutput: {{Path: login, Size: int64(len(files[prefix+login])), SHA256: strings.Repeat("0", 64)}}}})
	if err != nil {
		t.Fatal(err)
	}
	files[instanceIndexEntry] = string(index)
	mismatch := filepath.Join(t.TempDir(), "mismatch.tar.zst")
	_, id = writeInstanceBundleWithEntries(t, mismatch, files)
	target := t.TempDir()
	marker := filepath.Join(target, "before")
	if err := os.WriteFile(marker, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = RecoverInstance(t.Context(), RecoverOptions{BundlePath: mismatch, Identities: []age.Identity{id}, DataDir: target, Force: true})
	if err == nil || !strings.Contains(err.Error(), "did not match their recorded sha256") {
		t.Fatalf("force with mismatched login index: %v", err)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "original" {
		t.Fatalf("original target marker: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(target, "crewship.db")); !os.IsNotExist(err) {
		t.Fatalf("published invalid recovery: %v", err)
	}
}
