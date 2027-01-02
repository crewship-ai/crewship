package backup

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/serviceconfig"
)

func TestInstanceReportsUncapturedServiceVolumes(t *testing.T) {
	for _, mode := range []string{"none", "ordinary", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("ENCRYPTION_KEY", strings.Repeat("11", 32))
			db := openMigratedDBCov(t)
			ws, crew := seedCovWorkspace(t, db, "volume-gap")
			var declarations []string
			if mode != "none" {
				declarations = append(declarations, `{"name":"postgres","image":"postgres:16","env":{"SECRET":"private-marker"},"volumes":[{"name":"pgdata","mount":"/var/lib/postgresql/data"}]}`, `{"name":"redis","image":"redis:7","volumes":[{"name":"cache","mount":"/data"}]}`)
			}
			snapshots := 0
			if mode == "mixed" {
				snapshots = 1
				declarations = append(declarations, `{"name":"database","quota_enforced":true,"volumes":[{"name":"data","mount":"/data","quota_bytes":33554432,"generation":3}]}`)
				if _, err := db.Exec(`INSERT INTO service_runtime_intents(id,crew_id,service_name,desired_state,version,updated_at) VALUES('mixed-intent',?,'database','running',7,'2026-10-01T16:00:00Z')`, crew); err != nil {
					t.Fatal(err)
				}
			}
			body := "[" + strings.Join(declarations, ",") + "]"
			if mode == "mixed" {
				sealed, err := serviceconfig.Seal(body)
				if err != nil {
					t.Fatal(err)
				}
				body = sealed
			}
			if _, err := db.Exec("UPDATE crews SET services_json=? WHERE id=?", body, crew); err != nil {
				t.Fatal(err)
			}
			key, err := agetest.GenerateX25519Identity()
			if err != nil {
				t.Fatal(err)
			}
			probe := &snapshotProbe{}
			res, err := CreateInstanceBackup(t.Context(), db, InstanceOptions{OutputDir: t.TempDir(), Actor: covAdminActor(), Recipients: []age.Recipient{key.Recipient()}, ServiceSnapshots: probe})
			if err != nil {
				t.Fatal(err)
			}
			if res.Manifest.Contents.ServiceSnapshots != snapshots || probe.export != snapshots {
				t.Fatal("wrong number of exports")
			}
			check := func(step string, items []IncompleteItem) {
				t.Helper()
				var got []string
				for _, item := range items {
					if strings.Contains(item.Detail, "private-marker") {
						t.Fatal("exposed environment")
					}
					if item.Kind == "service_volume_missing" {
						if item.Workspace != ws || item.Count != 1 || !strings.Contains(item.Detail, ws) || !strings.Contains(item.Detail, crew) {
							t.Errorf("%s: wrong workspace or count", step)
						}
						got = append(got, item.Detail)
					}
				}
				want := 0
				if mode != "none" {
					want = 2
				}
				if len(got) != want {
					t.Errorf("%s: got %d volume gaps, want %d", step, len(got), want)
					return
				}
				if want > 0 && (!strings.Contains(strings.Join(got, " "), "postgres/pgdata") || !strings.Contains(strings.Join(got, " "), "redis/cache")) {
					t.Errorf("%s: missing service/volume", step)
				}
			}
			check("create", res.ReportedGaps())
			if mode != "none" {
				checkPublicServiceSummary(t, res.Path, 2, "postgres", "pgdata", "redis", "private-marker")
			}
			for _, legacy := range []bool{false, true} {
				path := res.Path
				if legacy {
					path = withoutRecordedGaps(t, path)
				}
				proof, err := CheckBundleContents(t.Context(), path, []age.Identity{key}, "")
				if err != nil || !proof.OK {
					t.Fatalf("proof: %v %v", proof, err)
				}
				check("check", proof.Absent)
				r, err := RecoverInstance(t.Context(), RecoverOptions{BundlePath: path, Identities: []age.Identity{key}, DataDir: t.TempDir(), Drill: true})
				if err != nil {
					t.Fatal(err)
				}
				check("recover", r.Incomplete)
				if legacy && mode == "ordinary" {
					drill, err := DrillInstance(t.Context(), DrillOptions{BundlePath: path, Identities: []age.Identity{key}, TempRoot: t.TempDir()})
					if err != nil || drill.Result != RestoreResultPartial || drill.Restore == nil {
						t.Fatalf("drill: %+v %v", drill, err)
					}
					check("drill", drill.Restore.Incomplete)
				}
				if (r.Result == RestoreResultPartial) != (mode != "none") {
					t.Errorf("mode %s legacy %v result %s gaps %+v", mode, legacy, r.Result, r.Incomplete)
				}
			}
		})
	}
}

// Simulate an older producer without changing the encrypted payload.
func withoutRecordedGaps(t *testing.T, path string) string {
	t.Helper()
	src, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	m, payload, closeFn, err := ReadBundleStream(src)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	m.Contents.Incomplete = nil
	path = filepath.Join(t.TempDir(), filepath.Base(path))
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err = WriteBundleStream(out, m, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err = out.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWorkspaceServiceVolumeGaps(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("11", 32))
	db := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, db, "workspace-gap")
	if _, err := db.Exec("UPDATE crews SET services_json=? WHERE id=?", `[{"name":"redis","image":"redis:7","volumes":[{"name":"cache","mount":"/data"}]}]`, crew); err != nil {
		t.Fatal(err)
	}
	const pass = "synthetic test passphrase"
	for _, scope := range []Scope{ScopeWorkspace, ScopeCrew} {
		t.Run(string(scope), func(t *testing.T) {
			b, err := CreateBackup(t.Context(), db, CreateOptions{Scope: scope, WorkspaceID: ws, CrewID: crew, Level: ScopeLevelQuick, Actor: covAdminActor(), OutputDir: t.TempDir(), Passphrase: pass})
			if err != nil {
				t.Fatal(err)
			}
			check := func(items []IncompleteItem) {
				t.Helper()
				count := 0
				for _, g := range items {
					if g.Kind == IncompleteServiceVolume && strings.Contains(g.Detail, "redis/cache") {
						count++
					}
				}
				if count != 1 {
					t.Errorf("expected exactly one missing Redis volume, got %+v", items)
				}
			}
			check(b.ReportedGaps())
			checkPublicServiceSummary(t, b.Path, 1, "redis", "redis/cache")
			for _, path := range []string{b.Path, withoutRecordedGaps(t, b.Path)} {
				proof, err := CheckBundleContents(t.Context(), path, nil, pass)
				if err != nil || !proof.OK {
					t.Fatalf("proof: %v %v", proof, err)
				}
				check(proof.Absent)
				target := openMigratedDBCov(t)
				for _, dry := range []bool{true, false} {
					result, err := RestoreConfirmed(t.Context(), target, RestoreOptions{Path: path, Passphrase: pass, Actor: covAdminActor(), DryRun: dry})
					if err != nil {
						t.Fatal(err)
					}
					check(result.Incomplete)
					if ClassifyRestore(result, nil) != RestoreResultPartial {
						t.Error("restore reported complete")
					}
				}
			}
		})
	}
}

func TestServiceGapPrivacy(t *testing.T) {
	p := ExtractedPayload{DBDump: &DBDump{Tables: map[string][]map[string]any{"crews": {
		{"slug": "bad\ncrew", "services_json": `[{"name":"bad/service","image":"private-marker","volumes":[{"name":"bad\nlabel","mount":"/private-marker"}]}]`},
		{"slug": "old", "services_json": `[{"name":"deleted","volumes":[{"name":"gone"}]}]`, "deleted_at": "2026-10-10"},
		{"slug": "empty", "services_json": "[]"},
		{"slug": "unknown", "services_json": "crewsvc:private-marker"},
	}}}}
	gaps := p.serviceVolumeGaps()
	if len(gaps) != 2 || gaps[0].Kind != IncompleteServiceVolume || gaps[1].Kind != "service_volumes_unverified" {
		t.Fatalf("gaps: %+v", gaps)
	}
	for _, g := range gaps {
		if strings.ContainsAny(g.Detail, "\r\n") || strings.Contains(g.Detail, "private-marker") || strings.Contains(g.Detail, "bad") {
			t.Fatal("unexpected service data in report")
		}
	}
	if len(withServiceVolumeGaps(gaps, gaps)) != 2 {
		t.Fatal("duplicated gaps")
	}
}

func checkPublicServiceSummary(t *testing.T, path string, want int, hidden ...string) {
	t.Helper()
	m, err := Inspect(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	n, err := m.WriteTo(&buf)
	if err != nil || n > maxBackupManifestBytes {
		t.Fatalf("manifest %d: %v", n, err)
	}
	for _, name := range hidden {
		if strings.Contains(buf.String(), name) {
			t.Fatalf("unencrypted manifest includes %q", name)
		}
	}
	rows := 0
	for _, item := range m.Contents.Incomplete {
		if item.Kind == IncompleteServiceVolume {
			rows++
			if item.Count != want || item.Workspace != "" {
				t.Errorf("public summary: %+v", item)
			}
		}
	}
	if rows != 1 {
		t.Errorf("public service summaries: %d", rows)
	}
}

func TestServiceVolumeSummaryBounded(t *testing.T) {
	items := make([]IncompleteItem, 50000)
	for i := range items {
		items[i] = IncompleteItem{Kind: IncompleteServiceVolume, Workspace: "hidden-workspace", Detail: "hidden-crew hidden-name", Count: 1}
	}
	m := Manifest{Contents: Contents{Incomplete: serviceVolumeSummary(items)}}
	var buf bytes.Buffer
	n, err := m.WriteTo(&buf)
	if err != nil || n > maxBackupManifestBytes || bytes.Contains(buf.Bytes(), []byte("hidden")) || len(m.Contents.Incomplete) != 1 || m.Contents.Incomplete[0].Count != len(items) {
		t.Fatalf("unbounded summary (%d bytes): %v", n, err)
	}
}

func TestServiceVolumesWithoutVaultKey(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("12", 32))
	db := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, db, "sealed-canary")
	body, err := serviceconfig.Seal(`[{"name":"hidden-service","image":"redis:7","env":{"PASSWORD":"hidden-marker"},"volumes":[{"name":"hidden-disk","mount":"/data"}]}]`)
	if err != nil || !strings.HasPrefix(body, "crewsvc:") {
		t.Fatalf("fixture not sealed: %v", err)
	}
	if _, err = db.Exec("UPDATE crews SET services_json=? WHERE id=?", body, crew); err != nil {
		t.Fatal(err)
	}
	key, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	recipients := []age.Recipient{key.Recipient()}
	ids := []age.Identity{key}
	instance, err := CreateInstanceBackup(t.Context(), db, InstanceOptions{OutputDir: t.TempDir(), Actor: covAdminActor(), Recipients: recipients})
	if err != nil {
		t.Fatal(err)
	}
	checkPublicServiceSummary(t, instance.Path, 1, "hidden-service", "hidden-disk", "hidden-marker")
	portable, err := CreateBackup(t.Context(), db, CreateOptions{Scope: ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: covAdminActor(), Recipients: recipients})
	if err != nil {
		t.Fatal(err)
	}
	checkPublicServiceSummary(t, portable.Path, 1, "hidden-service", "hidden-disk", "hidden-marker")
	t.Setenv("ENCRYPTION_KEY", "")
	if _, err = serviceconfig.Open(body); err == nil {
		t.Fatal("fixture still readable")
	}
	for _, path := range []string{instance.Path, portable.Path} {
		// Existing workspace and crew summaries already identify the owners.
		// The new plaintext gap records must not associate them with services.
		manifest, err := Inspect(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range manifest.Contents.Incomplete {
			if item.Kind != IncompleteServiceVolume && item.Kind != IncompleteServiceUnverified {
				continue
			}
			raw, err := json.Marshal(item)
			if err != nil || bytes.Contains(raw, []byte(ws)) || bytes.Contains(raw, []byte(crew)) {
				t.Fatalf("service summary discloses an owner: %s (%v)", raw, err)
			}
		}
		proof, err := CheckBundleContents(t.Context(), path, ids, "")
		if err != nil || proof.OK || !strings.Contains(strings.Join(proof.Problems, " "), "cannot be decrypted") {
			t.Fatalf("check: %+v %v", proof, err)
		}
	}
	target := openMigratedDBCov(t)
	for _, dry := range []bool{true, false} {
		_, err = RestoreConfirmed(t.Context(), target, RestoreOptions{Path: portable.Path, Actor: covAdminActor(), Identities: ids, DryRun: dry})
		if err == nil || !strings.Contains(err.Error(), "cannot be decrypted") {
			t.Fatalf("dry %v: %v", dry, err)
		}
	}
	var inserted int
	if err = target.QueryRow("SELECT COUNT(*) FROM crews WHERE id=?", crew).Scan(&inserted); err != nil || inserted != 0 {
		t.Fatal("wrote locked crew")
	}
	r, err := RecoverInstance(t.Context(), RecoverOptions{BundlePath: instance.Path, Identities: ids, DataDir: t.TempDir()})
	if err != nil || r.Result != RestoreResultPartial {
		t.Fatalf("recovery: %+v %v", r, err)
	}
	var missing, unverified int
	for _, it := range r.Incomplete {
		switch it.Kind {
		case IncompleteServiceVolume:
			missing += it.Count
		case IncompleteServiceUnverified:
			unverified += it.Count
		}
	}
	if missing != 1 || unverified != 1 {
		t.Errorf("locked recovery gaps: %+v", r.Incomplete)
	}
}

func TestServiceVolumesSeparateOwners(t *testing.T) {
	const raw = `[{"name":"redis","volumes":[{"name":"cache"}]}]`
	p := ExtractedPayload{DBDump: &DBDump{Tables: map[string][]map[string]any{"crews": {
		{"workspace_id": "first-ws", "id": "first-crew", "slug": "same", "services_json": raw},
		{"workspace_id": "second-ws", "id": "second-crew", "slug": "same", "services_json": raw},
	}}}}
	details := p.serviceVolumeGaps()
	public := serviceVolumeSummary(details)
	report := withServiceVolumeGaps(public, details)
	if len(public) != 1 || public[0].Count != 2 || len(report) != 2 || IncompleteCount(report) != 2 {
		t.Fatalf("public=%+v report=%+v", public, report)
	}
	for i, prefix := range []string{"first", "second"} {
		if !strings.Contains(report[i].Detail, prefix+"-ws") || !strings.Contains(report[i].Detail, prefix+"-crew") {
			t.Fatalf("ambiguous owner: %+v", report[i])
		}
	}
}
