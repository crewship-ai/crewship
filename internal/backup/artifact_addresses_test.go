package backup_test

import (
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

const artifactAddressesPass = "artifact-addresses-passphrase"

func TestArtifactAddressesReturnOnlyToTheirWorkspace(t *testing.T) {
	source := openDurableArtifactBackupDB(t)
	ws := seedWorkspace(t, source)
	for _, q := range []string{
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('sales','` + ws + `','sales','Sales','u_admin','{}')`,
		`INSERT INTO artifact_addresses(name,workspace_id,page_id,is_current,created_at) VALUES('sales-now','` + ws + `','sales',1,'2026-12-23T00:00:00Z'),('sales-before','` + ws + `','sales',0,'2026-12-22T00:00:00Z')`,
	} {
		if _, err := source.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	bundle, err := backup.CreateBackup(t.Context(), source, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Passphrase: artifactAddressesPass, Actor: artifactFilesActor})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		as     string // a copy under this name
		taken  bool   // another workspace of the target uses one of the names
		dryRun bool
		kept   []string // names that stay out
		landed int
	}{
		"back into its own workspace":    {landed: 2},
		"a copy":                         {as: "sales-copy", kept: []string{"sales-before", "sales-now"}},
		"a copy, dry run":                {as: "sales-copy", dryRun: true, kept: []string{"sales-before", "sales-now"}},
		"a name another workspace holds": {taken: true, kept: []string{"sales-now"}, landed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			target := openDurableArtifactBackupDB(t)
			if c.taken {
				for _, q := range []string{
					`INSERT INTO workspaces(id,name,slug) VALUES('ws-holder','Holder','holder')`,
					`INSERT INTO artifact_addresses(name,workspace_id,created_at) VALUES('sales-now','ws-holder','2026-12-23T00:00:00Z')`,
				} {
					if _, err := target.Exec(q); err != nil {
						t.Fatal(err)
					}
				}
			}
			res, err := backup.RestoreConfirmed(t.Context(), target, backup.RestoreOptions{Path: bundle.Path, Passphrase: artifactAddressesPass, Actor: artifactFilesActor, AsWorkspace: c.as, DryRun: c.dryRun})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.AddressesKeptOut, c.kept) {
				t.Errorf("kept out %v, want %v", res.AddressesKeptOut, c.kept)
			}
			for _, short := range res.RowsInsertedShortfalls {
				if short.Table == "artifact_addresses" {
					t.Errorf("reported as lost: %+v", short)
				}
			}
			var landed int
			if err := target.QueryRow(`SELECT count(*) FROM artifact_addresses a JOIN pages p ON p.id=a.page_id AND p.workspace_id=a.workspace_id`).Scan(&landed); err != nil || landed != c.landed {
				t.Errorf("addresses in the target: %d %v, want %d", landed, err, c.landed)
			}
		})
	}
}

// A restore into the installation the bundle came from, after the App was
// deleted or its address changed there. An App that is here keeps its addresses.
func TestArtifactAddressesReturnToARestoredApp(t *testing.T) {
	for name, c := range map[string]struct {
		change string
		want   string // name:current, by name
	}{
		"deleted App":     {`DELETE FROM pages WHERE id='sales'`, "sales-before:0,sales-now:1"},
		"changed address": {`DELETE FROM artifact_addresses WHERE name='sales-now'; UPDATE artifact_addresses SET is_current=1`, "sales-before:1"},
	} {
		t.Run(name, func(t *testing.T) {
			db := openDurableArtifactBackupDB(t)
			ws := seedWorkspace(t, db)
			exec := func(q string) {
				t.Helper()
				if _, err := db.Exec(q); err != nil {
					t.Fatalf("%v: %s", err, q)
				}
			}
			exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-owner','` + ws + `','u_admin','OWNER')`)
			exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('sales','` + ws + `','sales','Sales','u_admin','{}')`)
			exec(`INSERT INTO artifact_addresses(name,workspace_id,page_id,is_current,created_at) VALUES('sales-now','` + ws + `','sales',1,'2026-12-23T00:00:00Z'),('sales-before','` + ws + `','sales',0,'2026-12-22T00:00:00Z')`)
			bundle, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Passphrase: artifactAddressesPass, Actor: artifactFilesActor})
			if err != nil {
				t.Fatal(err)
			}
			exec(c.change)
			if _, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: bundle.Path, Passphrase: artifactAddressesPass, Actor: artifactFilesActor}); err != nil {
				t.Fatal(err)
			}
			var got string
			if err := db.QueryRow(`SELECT group_concat(name||':'||is_current) FROM (SELECT name,is_current FROM artifact_addresses WHERE page_id='sales' ORDER BY name)`).Scan(&got); err != nil || got != c.want {
				t.Errorf("addresses %q %v, want %q", got, err, c.want)
			}
		})
	}
}
