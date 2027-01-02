package backup

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"
)

// TestExtractInstancePayload_RefusesTraversalEntries pins the guards that
// code-scanning alert #1073 (go/zipslip, tar.go Next) does not credit: an
// instance payload entry name reaches the filesystem only through
// safepath.JoinRel (instance/files/<store>/<rel>) or safepath.JoinUnder
// (instance/crews/<id>.tar.zst, instance/environments/<ws>.tar.zst). A
// tampered bundle carrying "../" entries must be refused before any byte is
// written, and nothing may land outside the recovery data directory.
// Replacing either guard with filepath.Join makes this test fail.
func TestExtractInstancePayload_RefusesTraversalEntries(t *testing.T) {
	for _, name := range []string{
		instanceFilesPrefix + StoreOutput + "/../../../escaped.txt",
		instanceFilesPrefix + StoreOutput + "/a/../../../../escaped.txt",
		instanceFilesPrefix + StoreOutput + "/..",
		instanceCrewsPrefix + "../../escaped" + instanceCrewsSuffix,
		instanceCrewsPrefix + "x/../../escaped" + instanceCrewsSuffix,
		instanceEnvPrefix + "../../escaped" + instanceCrewsSuffix,
		instanceEnvPrefix + "../escaped" + instanceCrewsSuffix,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "data", "recovered")
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				t.Fatal(err)
			}
			bundle := filepath.Join(root, "bundle.tar.zst")
			m, id := writeInstanceBundleWithEntries(t, bundle, map[string]string{name: "planted"})

			_, err := extractInstancePayload(t.Context(), RecoverOptions{BundlePath: bundle, DataDir: dataDir, Identities: []age.Identity{id}}, m, dataDir)
			if err == nil || !strings.Contains(err.Error(), "refuse unsafe payload path") {
				t.Fatalf("extract %q: want unsafe payload refusal, got %v", name, err)
			}
			_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), "escaped") {
					t.Errorf("traversal entry %q was written to %s", name, p)
				}
				return nil
			})
		})
	}
}

// writeInstanceBundleWithEntries writes an age-encrypted instance bundle, as
// every release writes them, whose payload holds the named regular files, and returns the identity that opens it.
func writeInstanceBundleWithEntries(t *testing.T, path string, files map[string]string) (*Manifest, age.Identity) {
	t.Helper()
	id, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	var payload bytes.Buffer
	tw, err := NewTarZstWriter(&payload)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := tw.WriteFile(name, 0600, nonZeroTime(), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	m := &Manifest{
		Scope:             ScopeInstance,
		CompatibleTargets: []Target{TargetAnyInstance},
		CreatedAt:         nonZeroTime(),
		CreatedBy:         Actor{UserID: "u_test"},
		Contents: Contents{Instance: &InstanceContents{Stores: map[string]StoreSummary{
			StoreOutput: {Configured: true},
		}}},
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := WriteBundle(f, m, &payload, WriteBundleOptions{Recipients: []age.Recipient{id.Recipient()}}); err != nil {
		t.Fatal(err)
	}
	return m, id
}
