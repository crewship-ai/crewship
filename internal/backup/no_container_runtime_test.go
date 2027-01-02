package backup

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup/agetest"
)

// A bundle written while no container could be read names every crew that has
// a built environment, and only those: in the manifest, in the result, in the
// catalog and after a recovery. Once the runtime is back the bundle is
// complete again.
func TestBackupNamesCrewsWhoseContainerWasNotRead(t *testing.T) {
	names := func(_, slug string) string { return "ctr-" + slug }
	for _, tc := range []struct {
		name   string
		ops    bool
		apple  bool
		ctr    func(string, string) string
		want   string
		absent bool
	}{
		{"no runtime", false, false, names, "no access to Docker or Podman", false},
		{"no runtime and no name", false, false, nil, "no access to Docker or Podman", false},
		{"apple containers", false, true, names, "Apple containers, which backups cannot read", false},
		{"runtime but no name", true, false, nil, "was not found", false},
		{"runtime is back without the containers", true, false, names, "was not found", true},
		{"runtime is back", true, false, names, "", false},
	} {
		var ops DockerOps
		if tc.ops {
			f := newFakeDockerOps()
			f.exists = !tc.absent
			ops = f
		}
		instance := false
		check := func(t *testing.T, step string, gaps []IncompleteItem) {
			t.Helper()
			var got []string
			for _, it := range gaps {
				if it.Kind == IncompleteContainerMissing {
					got = append(got, it.Detail)
				}
			}
			if tc.want == "" {
				if len(got) != 0 {
					t.Errorf("%s: a complete bundle reports %v", step, got)
				}
				return
			}
			if len(got) != 2 {
				t.Fatalf("%s: gaps %v, want the built crew and the one that ran", step, got)
			}
			if !strings.Contains(strings.Join(got, " "), "crew-ran") {
				t.Errorf("%s: the crew that ran on a ready-made image is not named: %v", step, got)
			}
			if tc.apple && strings.Contains(strings.Join(got, " "), "Start Docker") {
				t.Errorf("%s: advice that cannot help: %q", step, got)
			}
			// Only an instance bundle copies these folders from the server.
			if strings.Contains(got[0], "are in the bundle, copied from the server's storage") != instance {
				t.Errorf("%s: wrong claim about the crew's folders: %q", step, got[0])
			}
			if instance && (!strings.Contains(got[0], "symbolic links") || !strings.Contains(got[0], "executable permission")) {
				t.Errorf("%s: what the copy does not keep is not said: %q", step, got[0])
			}
			if !strings.Contains(got[0], "crew-built") || !strings.Contains(got[0], tc.want) || strings.Contains(got[0], "gone") {
				t.Errorf("%s: detail %q", step, got[0])
			}
		}
		manifest := func(t *testing.T, res *CreateResult) {
			t.Helper()
			c := res.Manifest.Contents
			check(t, "manifest", c.Incomplete)
			check(t, "catalog", manifestIncomplete(res.Manifest))
			want := 0
			if tc.want != "" {
				want = 2
			}
			if len(c.MissingContainerCrews) != want || len(res.MissingContainerCrews) != want {
				t.Errorf("missing crews %v and %v, want %d", c.MissingContainerCrews, res.MissingContainerCrews, want)
			}
			for _, crew := range c.Crews {
				if crew.ContainerMissing != (want == 2 && crew.Slug != "crew-plain") {
					t.Errorf("crew %s: container_missing %v", crew.Slug, crew.ContainerMissing)
				}
			}
		}
		seed := func(t *testing.T) (db *sql.DB, ws string) {
			t.Helper()
			db = openMigratedDBCov(t)
			ws, built := seedCovWorkspace(t, db, "built")
			if _, err := db.Exec("UPDATE crews SET cached_image='sha256:built' WHERE id=?", built); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-plain-id',?,'Plain','crew-plain')", ws); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO crews(id,workspace_id,name,slug,created_at) VALUES('crew-ran-id',?,'Ran','crew-ran','2999-01-01T00:00:00Z')", ws); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO journal_entries(id,workspace_id,crew_id,ts,entry_type,actor_type,summary) VALUES('ran-1',?,'crew-ran-id',?,'run.completed','system','done')", ws, time.Now().UTC().Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			return db, ws
		}
		t.Run("workspace/"+tc.name, func(t *testing.T) {
			db, ws := seed(t)
			res, err := CreateBackup(t.Context(), db, CreateOptions{Scope: ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: covAdminActor(), NoEncrypt: true, DockerOps: ops, AppleContainers: tc.apple, CrewContainerName: tc.ctr})
			if err != nil {
				t.Fatal(err)
			}
			manifest(t, res)
		})
		t.Run("instance/"+tc.name, func(t *testing.T) {
			instance = true
			t.Setenv("ENCRYPTION_KEY", strings.Repeat("11", 32))
			db, _ := seed(t)
			key, err := agetest.GenerateX25519Identity()
			if err != nil {
				t.Fatal(err)
			}
			res, err := CreateInstanceBackup(t.Context(), db, InstanceOptions{OutputDir: t.TempDir(), Actor: covAdminActor(), Recipients: []age.Recipient{key.Recipient()}, DockerOps: ops, AppleContainers: tc.apple, CrewContainerName: tc.ctr})
			if err != nil {
				t.Fatal(err)
			}
			manifest(t, &res.CreateResult)
			r, err := RecoverInstance(t.Context(), RecoverOptions{BundlePath: res.Path, Identities: []age.Identity{key}, DataDir: t.TempDir(), Drill: true})
			if err != nil {
				t.Fatal(err)
			}
			check(t, "recover", r.Incomplete)
			if tc.want != "" && r.Result != RestoreResultPartial {
				t.Errorf("recover result %q, want partial (exit 10)", r.Result)
			}
		})
	}
}

// When it cannot be read whether a crew ever ran, the bundle must not say it
// had no files: the crew is named, with that reason. A crew whose built
// environment is recorded does not depend on it.
func TestBackupSaysWhenItIsNotKnownWhetherACrewRan(t *testing.T) {
	db := openMigratedDBCov(t)
	ws, built := seedCovWorkspace(t, db, "built")
	for _, q := range []string{
		"UPDATE crews SET cached_image='sha256:built' WHERE id='" + built + "'",
		"INSERT INTO crews(id,workspace_id,name,slug,created_at) VALUES('crew-other-id','" + ws + "','Other','crew-other','2999-01-01T00:00:00Z')",
		"ALTER TABLE journal_entries RENAME TO journal_entries_unreadable",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	names := func(_, slug string) string { return "ctr-" + slug }
	absent, present := newFakeDockerOps(), newFakeDockerOps()
	absent.exists = false
	for _, tc := range []struct {
		name string
		ops  DockerOps
		want int
	}{{"no runtime", nil, 2}, {"container not found", absent, 2}, {"container is there", present, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			load := map[string]func() (*WorkspaceTarget, error){
				"workspace": func() (*WorkspaceTarget, error) { return LoadWorkspaceTarget(t.Context(), db, ws, names) },
				"crew":      func() (*WorkspaceTarget, error) { return LoadCrewTarget(t.Context(), db, "crew-other-id", names) },
				"instance": func() (*WorkspaceTarget, error) {
					all, err := loadInstanceWorkspaces(t.Context(), db, names)
					if err != nil {
						return nil, err
					}
					return all[0].target, nil
				},
			}
			for scope, f := range load {
				target, err := f()
				if err != nil {
					t.Fatal(scope, err)
				}
				if err := reconcileCrewContainers(t.Context(), tc.ops, target); err != nil {
					t.Fatal(scope, err)
				}
				var got []string
				for _, c := range target.CrewTargets {
					if c.ContainerMissing {
						got = append(got, missingContainerDetail(target, c.Slug, scope == "instance"))
					}
				}
				want := tc.want
				if scope == "crew" && want > 0 {
					want = 1
				}
				if len(got) != want {
					t.Fatalf("%s: gaps %q, want %d", scope, got, want)
				}
				for _, d := range got {
					if strings.Contains(d, "not known whether") != strings.Contains(d, "crew-other") {
						t.Errorf("%s: %q", scope, d)
					}
				}
			}
		})
	}
}
