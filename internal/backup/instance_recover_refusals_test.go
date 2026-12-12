package backup

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/encryption"
)

var fixedRecoverTime = time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)

// gapMigrationVersion is a version below this binary's newest one that its
// registry does not declare.
func gapMigrationVersion(t *testing.T) int {
	t.Helper()
	for v := database.MaxKnownMigrationVersion() - 1; v > 0; v-- {
		if len(database.UnknownVersions([]int{v})) == 1 {
			return v
		}
	}
	t.Fatal("no unknown version below the newest one")
	return 0
}

func TestCheckBundleSchemaKnown_RefusesGapVersion(t *testing.T) {
	known := database.MaxKnownMigrationVersion()
	gap := gapMigrationVersion(t)
	err := checkBundleSchemaKnown([]int{1, gap, known}, "nightly-sibling")
	if !errors.Is(err, ErrSchemaTooNew) || !errors.Is(err, ErrSchemaTooOld) {
		t.Fatalf("a gap version must be refused with ErrSchemaTooNew (and still match ErrSchemaTooOld), got %v", err)
	}
	for _, want := range []string{"does not know", "nightly-sibling"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not say %q", err, want)
		}
	}
	if err := checkBundleSchemaKnown([]int{known + 1}, ""); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("a higher version must be refused with ErrSchemaTooNew, got %v", err)
	}
}

func TestEvaluateRestoreChecks_SchemaNewerNotOK(t *testing.T) {
	known := database.MaxKnownMigrationVersion()
	for name, versions := range map[string][]int{
		"higher": {known, known + 1},
		"gap":    {gapMigrationVersion(t), known},
	} {
		t.Run(name, func(t *testing.T) {
			m := &Manifest{FormatVersion: FormatVersion, Scope: ScopeWorkspace, SchemaMigrationVersions: versions,
				Contents: Contents{Workspace: &WorkspaceSummary{ID: "ws", Slug: "ws"}}}
			got := EvaluateRestoreChecks(RestoreCheckInput{Manifest: m, Target: TargetNewWorkspace, AsWorkspace: "fresh"})
			if got.Schema.OK || len(got.Schema.Unknown) != 1 || !strings.Contains(got.Schema.Detail, "newer") {
				t.Errorf("schema check = %+v", got.Schema)
			}
			if got.Format.OK {
				t.Error("a bundle this binary cannot read the schema of still passes the format check")
			}
		})
	}
	ok := EvaluateRestoreChecks(RestoreCheckInput{Manifest: &Manifest{FormatVersion: FormatVersion, Scope: ScopeWorkspace, SchemaMigrationVersions: []int{known},
		Contents: Contents{Workspace: &WorkspaceSummary{ID: "ws", Slug: "ws"}}}, Target: TargetNewWorkspace, AsWorkspace: "fresh"})
	if !ok.Schema.OK || !ok.Format.OK {
		t.Errorf("a known schema fails: schema %+v format %+v", ok.Schema, ok.Format)
	}
}

func plaintextInstanceBundle(t *testing.T) string {
	t.Helper()
	m := &Manifest{
		FormatVersion: FormatVersion, Scope: ScopeInstance, CompatibleTargets: compatibleTargetsFor(ScopeInstance),
		CreatedAt: fixedRecoverTime, CreatedBy: Actor{UserID: "u_test"},
		Contents: Contents{Instance: &InstanceContents{Stores: map[string]StoreSummary{}}},
	}
	return writeRawBundle(t, t.TempDir(), m, emptyPayloadTarZst(t), WriteBundleOptions{NoEncrypt: true}, "")
}

// No release writes an unencrypted instance bundle. One is refused before
// anything is written, by recover, the drill, the contents check and the
// restore checks' settings scan alike.
func TestRecoverInstance_RefusesPlaintextInstanceBundle(t *testing.T) {
	bundle := plaintextInstanceBundle(t)
	target := filepath.Join(t.TempDir(), "data")
	_, err := RecoverInstance(t.Context(), RecoverOptions{BundlePath: bundle, Passphrase: "ignored", DataDir: target})
	if !errors.Is(err, ErrInvalidManifest) || !strings.Contains(err.Error(), "not age-encrypted") {
		t.Fatalf("recover of a plaintext instance bundle: %v", err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused recover created the target (%v)", err)
	}
	if _, err := CheckBundleContents(t.Context(), bundle, nil, "ignored"); err == nil || !strings.Contains(err.Error(), "not age-encrypted") {
		t.Fatalf("contents check of a plaintext instance bundle: %v", err)
	}
	if _, err := ScanUnsafeSettings(t.Context(), bundle, nil, "ignored"); err == nil || !strings.Contains(err.Error(), "not age-encrypted") {
		t.Fatalf("settings scan of a plaintext instance bundle: %v", err)
	}
	drill, err := DrillInstance(t.Context(), DrillOptions{BundlePath: bundle, Passphrase: "ignored", TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if drill.Result != RestoreResultFailed || !strings.Contains(drill.Error, "not age-encrypted") {
		t.Fatalf("drill of a plaintext instance bundle = %s (%s)", drill.Result, drill.Error)
	}
}

func TestWriteEnvFileRejectsNewline(t *testing.T) {
	dir := t.TempDir()
	for name, values := range map[string]map[string]string{
		"newline value": {"CREWSHIP_ENCRYPTION_KEY_VERSION": "v2\nLD_PRELOAD=/tmp/x.so"},
		"return value":  {"A": "b\rC=d"},
		"nul value":     {"A": "b\x00"},
		"newline key":   {"A\nB": "c"},
		"key with =":    {"A=B": "c"},
		"empty key":     {"": "c"},
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(dir, "keys.env")
			if err := writeEnvFile(p, nil, values); err == nil {
				t.Fatal("an unsafe assignment was written")
			}
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the refused file exists (%v)", err)
			}
		})
	}
	if err := writeEnvFile(filepath.Join(dir, "bad-header.env"), []string{"# a\nB=c"}, map[string]string{"A": "b"}); err == nil {
		t.Fatal("a header line with a line break was written")
	}
	p := filepath.Join(dir, "ok.env")
	if err := writeEnvFile(p, []string{"# header"}, map[string]string{"A": "b", "C": "d"}); err != nil {
		t.Fatal(err)
	}
	got, err := readEnvFile(p)
	if err != nil || got["A"] != "b" || got["C"] != "d" || len(got) != 2 {
		t.Fatalf("round trip = %v (%v)", got, err)
	}
}

func kitJSON(t *testing.T, kit RecoveryKit) []byte {
	t.Helper()
	b, err := json.Marshal(kit)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func kitKey(version string, fill byte) RecoveryKitKey {
	return RecoveryKitKey{Version: version, Env: encryption.KeyEnvVar(version), KeyB64: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))}
}

func TestParseRecoveryKitRejectsBadCurrentVersion(t *testing.T) {
	for _, cur := range []string{"v2\nLD_PRELOAD=/tmp/x.so", "2", "v", "v2 ", "latest"} {
		_, err := ParseRecoveryKit(kitJSON(t, RecoveryKit{Versions: []RecoveryKitKey{kitKey("v1", 1), kitKey("v2", 2)}, CurrentVersion: cur, GeneratedAt: fixedRecoverTime}))
		if err == nil || !strings.Contains(err.Error(), "current_version") {
			t.Errorf("current_version %q: err = %v", cur, err)
		}
	}
	for _, cur := range []string{"", "v1", "v2"} {
		if _, err := ParseRecoveryKit(kitJSON(t, RecoveryKit{Versions: []RecoveryKitKey{kitKey("v1", 1), kitKey("v2", 2)}, CurrentVersion: cur, GeneratedAt: fixedRecoverTime})); err != nil {
			t.Errorf("current_version %q refused: %v", cur, err)
		}
	}
}

func TestParseRecoveryKitRejectsDuplicateVersions(t *testing.T) {
	_, err := ParseRecoveryKit(kitJSON(t, RecoveryKit{Versions: []RecoveryKitKey{kitKey("v1", 1), kitKey("v1", 3)}, GeneratedAt: fixedRecoverTime}))
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("duplicate versions: err = %v", err)
	}
}

// rc.1-rc.3 counted vault envelopes without credential_fields, rc.4 with it,
// and neither recorded which columns it counted. A forced recovery compares
// like with like; a bundle that records its columns is compared over those.
func TestRecoverInstanceForceAcceptsPreRC4EnvelopeInventory(t *testing.T) {
	byColumn := map[string]map[string]int{
		"credentials.encrypted_value":       {"v1": 1},
		"credential_fields.encrypted_value": {"v1": 2},
		"some_future_table.secret":          {"v2": 4},
	}
	for _, tc := range []struct {
		name     string
		recorded []string
		manifest map[string]int
		want     bool
	}{
		{"rc.1-rc.3 bundle", nil, map[string]int{"v1": 1}, true},
		{"rc.4 bundle", nil, map[string]int{"v1": 3}, true},
		{"neither", nil, map[string]int{"v1": 2}, false},
		{"recorded columns", []string{"credentials.encrypted_value", "credential_fields.encrypted_value"}, map[string]int{"v1": 3}, true},
		{"recorded columns, count differs", []string{"credentials.encrypted_value"}, map[string]int{"v1": 3}, false},
		{"recorded columns, newer column counted", []string{"credentials.encrypted_value", "some_future_table.secret"}, map[string]int{"v1": 1, "v2": 4}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &InstanceContents{VaultEnvelopes: tc.manifest, VaultEnvelopeColumns: tc.recorded}
			if got := envelopeInventoryMatches(inst, byColumn); got != tc.want {
				t.Errorf("match = %v, want %v", got, tc.want)
			}
		})
	}
	if got := envelopeColumnNames(); len(got) != len(encryption.EnvelopeColumns) || got[0] != "credentials.encrypted_value" {
		t.Errorf("recorded column names = %v", got)
	}
	if !envelopeInventoryMatches(&InstanceContents{}, map[string]map[string]int{}) {
		t.Error("an empty inventory does not match an empty manifest")
	}
}

func TestSweepInstanceStaging_RemovesCheckAndRestoreScratch(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{".check-123", ".service-check-456", "crewship-restore-789", ".staging-instance-1"} {
		if err := os.MkdirAll(filepath.Join(dir, name, "inner"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	keep := []string{"crewship-instance-all-20261201T030000Z.tar.zst", "notes"}
	for _, name := range keep {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "check-not-scratch"), 0o700); err != nil {
		t.Fatal(err)
	}
	if n := SweepInstanceStaging(dir, 0); n != 4 {
		t.Errorf("removed %d entries, want 4", n)
	}
	entries, _ := os.ReadDir(dir)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if strings.Join(left, ",") != "check-not-scratch,crewship-instance-all-20261201T030000Z.tar.zst,notes" {
		t.Errorf("left %v", left)
	}
}

func envArchive(t *testing.T, dir, ws string, envs ...Environment) string {
	t.Helper()
	p := filepath.Join(dir, ws+instanceCrewsSuffix)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw, err := NewTarZstWriter(f)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range envs {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		if err := tw.WriteFile(environmentsPrefix+e.Crew+".json", 0o600, fixedRecoverTime, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnvironmentIDsInArchive(t *testing.T) {
	p := envArchive(t, t.TempDir(), "ws1", Environment{Format: EnvironmentFormat, ID: "e1", Crew: "ops"}, Environment{Format: EnvironmentFormat, ID: "e2", Crew: "dev"})
	ids, err := environmentIDsInArchive(t.Context(), p)
	if err != nil || strings.Join(ids, ",") != "e1,e2" {
		t.Fatalf("ids = %v (%v)", ids, err)
	}
}

// A missing layer, an environment no archive carries and an archive that
// does not open are incomplete items (the result is partial), not warnings,
// and the drill turns them into a failed environments_staged check.
func TestDrillInstance_MissingEnvironmentLayerIsPartial(t *testing.T) {
	ctx, release, err := BeginRestoreRead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	bundleDir := t.TempDir()
	archives := t.TempDir()
	good := envArchive(t, archives, "ws1", Environment{Format: EnvironmentFormat, ID: "e1", Crew: "ops"})
	broken := filepath.Join(archives, "ws2"+instanceCrewsSuffix)
	if err := os.WriteFile(broken, []byte("not an archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Manifest{Contents: Contents{Environments: []EnvironmentSummary{
		{ID: "e1", Crew: "ops", Blobs: []string{"sha256:" + strings.Repeat("ab", 32)}},
		{ID: "e9", Crew: "lost"},
	}}}
	rep := &RecoverReport{DataDir: t.TempDir()}
	opts := RecoverOptions{BundlePath: filepath.Join(bundleDir, "b.tar.zst"), Drill: true}
	if err := stageRecoveredEnvironmentLayers(ctx, rep, m, opts, t.TempDir(), []string{good, broken}); err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, it := range rep.Incomplete {
		if it.Kind != IncompleteEnvironment {
			t.Errorf("unexpected incomplete kind %s", it.Kind)
		}
		details = append(details, it.Detail)
	}
	joined := strings.Join(details, " | ")
	for _, want := range []string{"1 environment layer file(s) are neither in the bundle", "lost", "ws2" + instanceCrewsSuffix + " does not open"} {
		if !strings.Contains(joined, want) {
			t.Errorf("incomplete items %q do not mention %q", joined, want)
		}
	}
	if strings.Count(joined, "ws2"+instanceCrewsSuffix+" does not open") != 1 {
		t.Errorf("the broken archive is reported more than once: %q", joined)
	}
	c := drillEnvironments(rep, len(m.Contents.Environments))
	if c.Name != DrillCheckEnvironments || c.Status != DrillStatusFailed || c.Failed == 0 || c.Failed > 2 {
		t.Errorf("environments_staged = %+v", c)
	}
	if ok := drillEnvironments(&RecoverReport{}, 2); ok.Status != DrillStatusOK {
		t.Errorf("environments_staged without gaps = %+v", ok)
	}
}

// yaml and json output must use the same keys (#1211 for the error
// envelope): every field with a json tag carries the same yaml tag.
func TestRecoverReportYAMLKeysMatchJSON(t *testing.T) {
	for _, v := range []any{RecoverReport{}, StoreRestore{}, DrillReport{}, DrillCheck{}, IncompleteItem{}, MissingAttachment{}} {
		typ := reflect.TypeOf(v)
		for i := range typ.NumField() {
			f := typ.Field(i)
			js, ok := f.Tag.Lookup("json")
			if !ok || !f.IsExported() {
				continue
			}
			if ym := f.Tag.Get("yaml"); ym != js {
				t.Errorf("%s.%s: json %q, yaml %q", typ.Name(), f.Name, js, ym)
			}
		}
	}
}

func TestCheckRecoveryIncompleteMarker(t *testing.T) {
	dir := t.TempDir()
	if err := CheckRecoveryIncomplete(dir); err != nil {
		t.Fatalf("an empty directory is refused: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := writeRecoveryMarker(root, "/backups/b.tar.zst\nINJECT=1"); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(filepath.Join(dir, RecoveryIncompleteMarker))
	if strings.Contains(string(body), "\nINJECT") {
		t.Errorf("the marker carries the bundle path's line break: %q", body)
	}
	err = CheckRecoveryIncomplete(dir)
	if !errors.Is(err, ErrRecoveryIncomplete) || !strings.Contains(err.Error(), "run `crewship recover` again") {
		t.Fatalf("marker present: %v", err)
	}
	if err := removeRecoveryMarker(root); err != nil {
		t.Fatal(err)
	}
	if err := CheckRecoveryIncomplete(dir); err != nil {
		t.Fatalf("marker removed: %v", err)
	}
}

func TestMissingAttachmentItemsCarryIDs(t *testing.T) {
	m := newMissingAttachments()
	m.missingByWorkspace["ws1"] = 2
	m.noteRow("ws1", "att_b")
	m.noteRow("ws1", "att_a")
	items := m.items(IncompleteAttachmentMissing, "attachment file(s) missing")
	if len(items) != 1 || strings.Join(items[0].AttachmentIDs, ",") != "att_a,att_b" || !strings.Contains(items[0].Detail, "att_a, att_b") {
		t.Fatalf("items = %+v", items)
	}
}
