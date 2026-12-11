package backup

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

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
			key, err := age.GenerateX25519Identity()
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
						if item.Workspace != ws || item.Count != 1 {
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
			check("create", res.Manifest.Contents.Incomplete)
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
			check(b.Manifest.Contents.Incomplete)
			for _, path := range []string{b.Path, withoutRecordedGaps(t, b.Path)} {
				proof, err := CheckBundleContents(t.Context(), path, nil, pass)
				if err != nil || !proof.OK {
					t.Fatalf("proof: %v %v", proof, err)
				}
				check(proof.Absent)
				target := openMigratedDBCov(t)
				for _, dry := range []bool{true, false} {
					result, err := RestoreBackup(t.Context(), target, RestoreOptions{Path: path, Passphrase: pass, Actor: covAdminActor(), DryRun: dry})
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
			t.Fatal("unexpected service data in public gap")
		}
	}
	if len(withServiceVolumeGaps(gaps, gaps)) != 2 {
		t.Fatal("duplicated gaps")
	}
}
