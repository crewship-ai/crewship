package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// declaredForeground returns a declared foreground migration version.
func declaredForeground(t *testing.T) int {
	t.Helper()
	known := database.KnownMigrationVersions()
	if len(known) == 0 {
		t.Fatal("the registry declares no migration")
	}
	return known[len(known)-1]
}

// The restore gate and the restore checks are one rule: what one accepts the
// other accepts, and both name the reason the same way.
func TestRestoreSchemaGate_CheckAndRestoreAgree(t *testing.T) {
	latest := declaredForeground(t)
	all := database.KnownMigrationVersions()
	const pilot, adopter = 20261027100940, 20261027175100
	if !slices.Contains(all, adopter) {
		t.Fatalf("the registry no longer declares v%d", adopter)
	}
	withoutAdopter := slices.DeleteFunc(slices.Clone(all), func(v int) bool { return v == adopter })
	withoutLatest := slices.DeleteFunc(slices.Clone(all), func(v int) bool { return v == latest })

	for _, tc := range []struct {
		name    string
		bundle  []int
		applied []int
		ok      bool
		is      error
		says    string
	}{
		{name: "pilot bundle into a target that adopted it", bundle: []int{pilot, adopter}, applied: all, ok: true},
		{name: "pilot bundle into a target without the adopter", bundle: []int{pilot}, applied: withoutAdopter, is: ErrSchemaTooOld, says: "restart crewshipd"},
		{name: "foreground migration not applied", bundle: []int{latest}, applied: withoutLatest, is: ErrSchemaTooOld, says: "restart crewshipd"},
		{name: "unknown version", bundle: []int{latest + 1}, applied: all, is: ErrSchemaTooNew, says: "Install the Crewship version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateErr := checkRestoreSchema(tc.bundle, tc.applied, "")
			m := &Manifest{FormatVersion: FormatVersion, Scope: ScopeWorkspace, SchemaMigrationVersions: tc.bundle,
				Contents: Contents{Workspace: &WorkspaceSummary{ID: "ws", Slug: "ws"}}}
			checks := EvaluateRestoreChecks(RestoreCheckInput{Manifest: m, Target: TargetNewWorkspace, AsWorkspace: "fresh",
				TargetLedger: func() ([]int, error) { return tc.applied, nil }})
			if tc.ok {
				if gateErr != nil || !checks.Schema.OK {
					t.Fatalf("gate %v, check %+v; want both to pass", gateErr, checks.Schema)
				}
				return
			}
			if !errors.Is(gateErr, tc.is) || !strings.Contains(gateErr.Error(), tc.says) {
				t.Fatalf("gate err = %v, want %v saying %q", gateErr, tc.is, tc.says)
			}
			if strings.Contains(gateErr.Error(), "Upgrade Crewship on this host to at least") {
				t.Errorf("gate still gives the advice no release can satisfy: %v", gateErr)
			}
			if checks.Schema.OK || checks.Schema.Detail != gateErr.Error() {
				t.Fatalf("check %+v disagrees with the gate %q", checks.Schema, gateErr)
			}
			if wantFormat := !errors.Is(gateErr, ErrSchemaTooNew); checks.Format.OK != wantFormat {
				t.Errorf("format ok = %v, want %v", checks.Format.OK, wantFormat)
			}
		})
	}

	// An instance recovery target has no ledger to compare with.
	m := &Manifest{FormatVersion: FormatVersion, Scope: ScopeInstance, SchemaMigrationVersions: []int{latest}}
	got := evaluateSchemaCheck(m, TargetEmptyServer, func() ([]int, error) { return nil, nil })
	if !got.OK {
		t.Errorf("an empty-server target was judged by a ledger: %+v", got)
	}
	// A ledger the check cannot read is not "ok".
	got = evaluateSchemaCheck(&Manifest{SchemaMigrationVersions: []int{latest}}, TargetReplace, func() ([]int, error) { return nil, errors.New("disk I/O error") })
	if got.OK || !strings.Contains(got.Detail, "disk I/O error") {
		t.Errorf("unreadable ledger: %+v", got)
	}
}

func TestRestoreSchemaGate_PostDeployPendingIsNamedSeparately(t *testing.T) {
	latest := declaredForeground(t)
	err := restoreSchemaGateError(database.BundleSchemaGap{PendingPostDeploy: []int{latest}}, "")
	if !errors.Is(err, ErrSchemaPostDeployPending) || !errors.Is(err, ErrSchemaTooOld) {
		t.Fatalf("err = %v, want ErrSchemaPostDeployPending (and ErrSchemaTooOld for the API's 400)", err)
	}
	for _, want := range []string{"post-deployment migration", "Wait until they finish", "migration-status", database.MigrationName(latest)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q does not say %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "Upgrade") || strings.Contains(err.Error(), "Install") {
		t.Errorf("a pending post-deploy migration is answered with an upgrade: %v", err)
	}
	if got := classifyErr(err); got != "schema_post_deploy_pending" {
		t.Errorf("metric reason = %q", got)
	}
}

func TestClassifyErr_SchemaTooNew(t *testing.T) {
	err := checkBundleSchemaKnown([]int{database.MaxKnownMigrationVersion() + 1}, "")
	if got := classifyErr(err); got != "schema_too_new" {
		t.Errorf("newer schema counted as %q, want schema_too_new", got)
	}
	if got := classifyErr(ErrSchemaTooOld); got != "schema_too_old" {
		t.Errorf("older target counted as %q", got)
	}
}

func TestCheckPlaintextBundle_NamesTheOptIn(t *testing.T) {
	m := &Manifest{}
	err := checkPlaintextBundle(m, RestoreOptions{Passphrase: "x"})
	if !errors.Is(err, ErrPlaintextBundleRefused) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"--allow-plaintext-legacy", "allow_plaintext_legacy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "restore it without a passphrase") {
		t.Errorf("refusal still points to a no-key restore, which is refused too: %v", err)
	}
	if err := checkPlaintextBundle(m, RestoreOptions{Passphrase: "x", AllowPlaintextLegacy: true}); err != nil {
		t.Errorf("the opt-in does not let the keyed restore through: %v", err)
	}
}

func TestRecoverInstance_TooNewFormatIsNotAChecksumFailure(t *testing.T) {
	raw := buildOuterTarZst(t, []struct {
		name string
		body []byte
	}{{manifestFileName, futureManifestJSON(t, "9.1.0")}, {payloadFileName, []byte("p")}})
	bundle := filepath.Join(t.TempDir(), "future.tar.zst")
	if err := os.WriteFile(bundle, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := RecoverInstance(context.Background(), RecoverOptions{BundlePath: bundle, Passphrase: "a passphrase", DataDir: filepath.Join(t.TempDir(), "data")})
	if !errors.Is(err, ErrFormatTooNew) {
		t.Fatalf("err = %v, want ErrFormatTooNew", err)
	}
	if strings.Contains(err.Error(), "checksum") || !strings.Contains(err.Error(), "Upgrade Crewship") {
		t.Errorf("message %q should say upgrade, not checksum", err)
	}
}

// ClassifyRestore: a crew marked for a rebuild is ok, as the dry run judges
// it; a captured environment rebuilt is partial.
func TestClassifyRestore_EnvironmentRebuildsAreOK(t *testing.T) {
	if got := ClassifyRestore(&RestoreResult{EnvironmentRebuilds: []string{"alpha"}}, nil); got != RestoreResultOK {
		t.Errorf("rebuild on next start = %s, want ok", got)
	}
}

func TestCapMemoryBlobGaps(t *testing.T) {
	items := []IncompleteItem{
		{Kind: IncompleteAttachmentMissing, Count: 4, Workspace: "a"},
		{Kind: IncompleteMemoryBlobMissing, Count: 3, Workspace: "a", Detail: "3 old"},
		{Kind: IncompleteMemoryBlobMissing, Count: 2, Workspace: "b", Detail: "2 old"},
		{Kind: IncompleteMemoryBlobMissing, Count: 1, Workspace: "c", Detail: "1 old"},
	}
	recount := map[string]int{"a": 1, "c": 5}
	out, removed := capMemoryBlobGaps(items, func(ws string) (int, bool) {
		if ws == "c" {
			return 0, false
		}
		return recount[ws], true
	})
	if removed != 4 {
		t.Errorf("removed = %d, want 4", removed)
	}
	if len(out) != 3 || out[0].Kind != IncompleteAttachmentMissing || out[1].Count != 1 || out[1].Detail != memoryBlobGapDetail(1) || out[2].Workspace != "c" || out[2].Count != 1 {
		t.Errorf("out = %+v", out)
	}
	if got := ClassifyRestore(&RestoreResult{Incomplete: out[:0]}, nil); got != RestoreResultOK {
		t.Errorf("no gaps left = %s", got)
	}
}

func TestRecountDumpMemoryBlobGaps(t *testing.T) {
	const persona, shared, learned, lost = "aa00000000000000000000000000000000000000000000000000000000000000",
		"bb00000000000000000000000000000000000000000000000000000000000000",
		"cc00000000000000000000000000000000000000000000000000000000000000",
		"dd00000000000000000000000000000000000000000000000000000000000000"
	dump := &DBDump{Tables: map[string][]map[string]any{"memory_versions": {
		{"sha256": persona, "tier": "persona"},
		{"sha256": shared, "tier": "persona"},
		{"sha256": shared, "tier": "learned"},
		{"sha256": learned, "tier": "learned"},
		{"sha256": lost, "tier": "pins"},
		{"sha256": "not-a-digest", "tier": "persona"},
	}}}
	n, ok := recountDumpMemoryBlobGaps(dump, map[string]bool{learned: true})
	// shared (a non-persona row uses it), lost and the malformed digest.
	if !ok || n != 3 {
		t.Errorf("recount = %d, %v; want 3", n, ok)
	}
	if _, ok := recountDumpMemoryBlobGaps(&DBDump{Tables: map[string][]map[string]any{}}, nil); ok {
		t.Error("a dump without memory_versions was recounted")
	}
}
