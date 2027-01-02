package backup_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/mooring"
)

var artifactEditor = mooring.EditLeasePrincipal{ActorID: "u_admin", SessionID: "open-tab"}

func artifactStore(db *sql.DB, app string) (*mooring.NativeStore, *mooring.EditLeaseStore) {
	leases := editLeaseRecoveryStore(db)
	return mooring.NewNativeStore(db, mooring.NativeStoreConfig{Enabled: true, Application: app, EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64), Leases: leases,
		Authorize: func(context.Context, *sql.Tx, mooring.EditLeaseScope, string) (mooring.EditLeasePrincipal, error) {
			return artifactEditor, nil
		}, Validate: func(context.Context, []byte) error { return nil }}), leases
}

// artifactRows is everything the database holds about an artifact, as text.
func artifactRows(t *testing.T, db *sql.DB, page string) []string {
	t.Helper()
	var out []string
	for _, table := range rightsList(t, db, `SELECT m.name FROM sqlite_schema m WHERE m.type='table' AND m.sql NOT LIKE 'CREATE VIRTUAL%' AND (m.name='pages' OR EXISTS(SELECT 1 FROM pragma_table_info(m.name) WHERE name='page_id')) ORDER BY 1`) {
		column := "page_id"
		if table == "pages" {
			column = "id"
		}
		var fields []string
		for _, name := range rightsList(t, db, `SELECT name FROM pragma_table_info('`+table+`') ORDER BY cid`) {
			fields = append(fields, `quote("`+name+`")`)
		}
		for _, row := range rightsList(t, db, `SELECT `+strings.Join(fields, `||'|'||`)+` FROM "`+table+`" WHERE "`+column+`"=? ORDER BY 1`, page) {
			out = append(out, table+": "+row)
		}
	}
	return out
}

// A Sheet and a document that are here stay byte for byte, although the backup
// holds an older version of both. A deleted Sheet comes back with its history
// and opens in the editor, and an editor left open on it from before cannot
// write into it.
func TestRestoreKeepsArtifactsWhole(t *testing.T) {
	db := openDurableArtifactBackupDB(t)
	ws := seedWorkspace(t, db)
	apps := map[string]string{"sheet-here": "gridcraft", "word-here": "wordcraft", "sheet-gone": "gridcraft"}
	leases := map[string]mooring.EditLease{}
	save := func(page string, base int64, content string) {
		t.Helper()
		store, _ := artifactStore(db, apps[page])
		if _, err := store.Save(t.Context(), leases[page], base, []byte(content)); err != nil {
			t.Fatalf("save %s: %v", page, err)
		}
	}
	for page, app := range apps {
		rightsExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('`+page+`','`+ws+`','`+page+`','`+page+`','u_admin','{}')`)
		store, _ := artifactStore(db, app)
		lease, _, err := store.Initialize(t.Context(), mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: page}, artifactEditor, []byte(`{"v":1}`))
		if err != nil {
			t.Fatal(err)
		}
		leases[page] = lease
		save(page, 1, `{"v":"`+page+` in the backup"}`)
	}
	rightsExec(t, db,
		`INSERT INTO users(id,email) VALUES('reader','reader@test.invalid')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-reader','`+ws+`','reader','MEMBER'),('m-owner','`+ws+`','u_admin','OWNER')`,
		`INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES
			('sheet-gone','user','reader','write','u_admin','2026-01-01T00:00:00Z'),('sheet-here','user','reader','write','u_admin','2026-01-01T00:00:00Z')`)
	created := memberBackup(t, db, ws)

	save("sheet-here", 2, `{"v":"sheet today"}`)
	save("word-here", 2, `{"v":"word today"}`)
	rightsExec(t, db, `DELETE FROM page_grants WHERE page_id IN ('sheet-gone','sheet-here')`, `DELETE FROM pages WHERE id='sheet-gone'`)
	before := map[string][]string{"sheet-here": artifactRows(t, db, "sheet-here"), "word-here": artifactRows(t, db, "word-here")}

	dry := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, DryRun: true})
	if n := memberRows(t, db, `SELECT count(*) FROM pages WHERE id='sheet-gone'`); n != 0 {
		t.Fatal("the dry run wrote the artifact")
	}
	result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path})
	if dry.ArtifactsKept != 2 || result.ArtifactsKept != 2 {
		t.Errorf("kept %d in the dry run and %d in the restore, want 2", dry.ArtifactsKept, result.ArtifactsKept)
	}
	if !reflect.DeepEqual(dry.Changes, result.Changes) {
		t.Errorf("the dry run said\n%+v\nthe restore did\n%+v", dry.Changes, result.Changes)
	}
	for page, rows := range before {
		if now := artifactRows(t, db, page); !slices.Equal(rows, now) {
			t.Errorf("%s changed from\n%s\nto\n%s", page, strings.Join(rows, "\n"), strings.Join(now, "\n"))
		}
	}
	if len(result.RowsInsertedShortfalls) != 0 {
		t.Errorf("artifacts that stay read as a loss: %+v", result.RowsInsertedShortfalls)
	}

	scope := mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: "sheet-gone"}
	store, editors := artifactStore(db, "gridcraft")
	state, err := store.Read(t.Context(), scope)
	if err != nil || state.LatestVersion != 2 || !bytes.Contains(state.Manifest.Files["document.json"].Content, []byte("sheet-gone in the backup")) {
		t.Fatalf("the deleted Sheet is at version %d: %v", state.LatestVersion, err)
	}
	if n := memberRows(t, db, `SELECT count(*) FROM page_grants WHERE page_id='sheet-gone' AND retired_at IS NULL`); n != 0 {
		t.Errorf("the deleted Sheet is shared again with %d", n)
	}
	if _, err := store.Save(t.Context(), leases["sheet-gone"], 2, []byte(`{"v":"from a tab left open"}`)); !errors.Is(err, mooring.ErrEditLeaseStale) {
		t.Errorf("an editor from before the deletion wrote: %v", err)
	}
	lease, err := editors.Acquire(t.Context(), scope, artifactEditor)
	if err != nil || lease.Generation <= leases["sheet-gone"].Generation {
		t.Fatalf("open the returned Sheet: %+v %v", lease, err)
	}
	if _, err := store.Save(t.Context(), lease, 2, []byte(`{"v":"edited again"}`)); err != nil {
		t.Errorf("edit the returned Sheet: %v", err)
	}
	// The editor that is open on today's Sheet goes on.
	save("sheet-here", 3, `{"v":"after the restore"}`)
}

// Another artifact has the name now. The deleted one comes back beside it.
func TestReturningArtifactGetsAFreeName(t *testing.T) {
	db := openMigratedDB(t)
	created := seedRights(t, db)
	rightsExec(t, db, `DELETE FROM page_grants WHERE page_id='lost'`, `DELETE FROM pages WHERE id='lost'`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('new','ws_e2e_1','lost','New','u_admin','{}'),('new2','ws_e2e_1','lost-restored','New 2','u_admin','{}')`)
	for _, dry := range []bool{true, false} {
		result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, DryRun: dry})
		if !slices.Equal(result.ArtifactsRenamed, []string{"lost-restored-2"}) {
			t.Errorf("dry run %t: renamed %q", dry, result.ArtifactsRenamed)
		}
	}
	if got, want := rightsList(t, db, `SELECT id||' '||slug FROM pages ORDER BY 1`), []string{"lost lost-restored-2", "new lost", "new2 lost-restored", "page page"}; !slices.Equal(got, want) {
		t.Errorf("artifacts are %q, want %q", got, want)
	}
}

func TestReturningArtifactKeepsAValidSlug(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-owner','`+ws+`','u_admin','OWNER')`)
	add := func(id, slug string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,?,?,'Report','u_admin','{}')`, id, ws, slug); err != nil {
			t.Fatal(err)
		}
	}
	original := strings.Repeat("a", 64)
	add("lost", original)
	// The bundle itself reserves the ninth candidate. The first eight
	// belong to pages created since the backup.
	incoming := strings.Repeat("a", 53) + "-restored-9"
	add("incoming", incoming)
	created := memberBackup(t, db, ws)
	rightsExec(t, db, `DELETE FROM pages WHERE id IN ('lost','incoming')`)
	add("replacement", original)
	add("first", strings.Repeat("a", 55)+"-restored")
	for n := 2; n <= 8; n++ {
		add(fmt.Sprintf("new%d", n), fmt.Sprintf("%s-restored-%d", strings.Repeat("a", 53), n))
	}
	want := strings.Repeat("a", 52) + "-restored-10"
	for _, dry := range []bool{true, false} {
		result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, DryRun: dry})
		if !slices.Equal(result.ArtifactsRenamed, []string{want}) {
			t.Errorf("dry run %t: renamed %q, want %q", dry, result.ArtifactsRenamed, want)
		}
	}
	var got string
	if err := db.QueryRow(`SELECT slug FROM pages WHERE id='lost'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("restored slug %q, want %q", got, want)
	}
}

// Consents, connections and freedoms that were taken away since the backup do
// not come back on their own, and the list says so before and after.
func TestRestoreDoesNotGiveBackWhatWasTakenAway(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-owner','`+ws+`','u_admin','OWNER')`,
		`UPDATE crews SET network_mode='free',allow_private_endpoints=1 WHERE id='c_beta'`,
		`INSERT INTO crew_connections(id,workspace_id,from_crew_id,to_crew_id) VALUES('link','`+ws+`','c_alpha','c_beta')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('lost','`+ws+`','lost','Lost','u_admin','{}')`,
		`INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES('lost','user','u_admin','write','u_admin','2026-01-01T00:00:00Z')`)
	created := memberBackup(t, db, ws)
	rightsExec(t, db, `DELETE FROM crew_connections`, `DELETE FROM page_grants`, `DELETE FROM pages`, `DELETE FROM agents WHERE crew_id='c_beta'`, `DELETE FROM crews WHERE id='c_beta'`)

	dry := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, DryRun: true})
	result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path})
	if !reflect.DeepEqual(dry.Changes, result.Changes) {
		t.Errorf("the dry run said\n%+v\nthe restore did\n%+v", dry.Changes, result.Changes)
	}
	states := map[string]string{}
	for _, change := range result.Changes {
		states[change.What] = change.State
		if change.Next == "" || change.Count == 0 {
			t.Errorf("%+v says too little", change)
		}
	}
	for what, state := range map[string]string{
		"Crews that may read each other's files":              backup.RestoredNot,
		"People and agents an artifact was shared with":       backup.RestoredNot,
		"Crews with their network and freedom at the default": backup.RestoredRestricted,
	} {
		if states[what] != state {
			t.Errorf("%q is %q, want %q; the list is %+v", what, states[what], state, result.Changes)
		}
	}
	if n := memberRows(t, db, `SELECT count(*) FROM crew_connections`); n != 0 {
		t.Error("the crews are connected again")
	}
	if got := rightsList(t, db, `SELECT network_mode||' '||allow_private_endpoints FROM crews WHERE id='c_beta'`); !slices.Equal(got, []string{"restricted 0"}) {
		t.Errorf("the crew came back with %q", got)
	}
}

// A deleted artifact comes back to its author alone, whoever could see it
// before. One without an author who may hold it here stays in the backup, with
// everything that belongs to it, and the list names it.
func TestReturningArtifactGoesToItsAuthorAlone(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	rightsExec(t, db,
		`INSERT INTO users(id,email) VALUES('author','author@test.invalid'),('editor','editor@test.invalid')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-author','`+ws+`','author','MEMBER'),('m-editor','`+ws+`','editor','MEMBER')`,
		`INSERT INTO page_folders(id,workspace_id,slug,name,owner_crew_id,created_at,updated_at) VALUES('f','`+ws+`','plans','Plans','c_alpha','2026-01-01','2026-01-01')`,
		`INSERT INTO page_folder_acl(folder_id,subject_type,subject_id,set_at) VALUES('f','workspace','','2026-01-01')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,folder_id,spec_json) VALUES('person','`+ws+`','person','Of a person','author','f','{}')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_crew_id,spec_json) VALUES('crew','`+ws+`','crew','Of a crew','c_alpha','{}'),('agent','`+ws+`','agent','Of an agent','c_alpha','{}')`,
		`INSERT INTO page_versions(page_id,seq,spec_json,author_user_id) VALUES('crew',1,'{}','author'),('crew',2,'{}','editor'),('agent',2,'{}','editor')`,
		`INSERT INTO page_versions(page_id,seq,spec_json,author_agent_id) SELECT 'agent',1,'{}',id FROM agents WHERE crew_id='c_alpha' LIMIT 1`,
		`INSERT INTO page_panels(id,page_id,panel_id,schema,owner_crew_id,producer_kind,producer_ref,sla_seconds) VALUES('panel','agent','p','metric.v1','c_alpha','script','s',60)`)
	fixture := backup.NewRestoreFixture(t, db, memberBackup(t, db, ws).Path)
	const back = "back to its author"
	for name, c := range map[string]struct {
		since          []string
		person, byCrew string
	}{
		"the author is here":     {nil, back, back},
		"the author left":        {[]string{`DELETE FROM workspace_members WHERE user_id='author'`}, "Artifacts whose author", "Artifacts whose author"},
		"the author is off":      {[]string{`UPDATE users SET suspended_at='2026-02-01T00:00:00Z' WHERE id='author'`}, "Artifacts whose author", "Artifacts whose author"},
		"the author is a guest":  {[]string{`UPDATE workspace_members SET access_mode='restricted' WHERE user_id='author'`}, "Artifacts whose author", "Artifacts whose author"},
		"the folder is gone too": {[]string{`DELETE FROM page_folders`}, back, back},
	} {
		t.Run(name, func(t *testing.T) {
			db, path, release := fixture.Copy(t)
			defer release()
			rightsExec(t, db, `DELETE FROM pages`)
			rightsExec(t, db, c.since...)

			dry := restoreMembers(t, db, backup.RestoreOptions{Path: path, DryRun: true})
			result := restoreMembers(t, db, backup.RestoreOptions{Path: path})
			if !reflect.DeepEqual(dry.Changes, result.Changes) {
				t.Errorf("the dry run said\n%+v\nthe restore did\n%+v", dry.Changes, result.Changes)
			}
			var want []string
			for page, lands := range map[string]string{"person": c.person, "crew": c.byCrew} {
				if lands == back {
					want = append(want, page+" author 1")
				}
			}
			slices.Sort(want)
			if got := rightsList(t, db, `SELECT id||' '||COALESCE(owner_user_id,'')||' '||(private_audience=1 AND folder_id IS NULL AND owner_crew_id IS NULL) FROM pages ORDER BY 1`); !slices.Equal(got, want) {
				t.Errorf("artifacts are %q, want %q", got, want)
			}
			said := map[string][]string{}
			for _, change := range result.Changes {
				said[strings.Join(strings.Fields(change.What)[:3], " ")] = change.Names
			}
			if got := said["Artifacts that an"]; !slices.Equal(got, []string{"Of an agent"}) {
				t.Errorf("without a person: %q", got)
			}
			other := "Artifacts that only"
			if c.person != back {
				other = c.person
			}
			if got := said[other]; !slices.Equal(got, []string{"Of a crew", "Of a person"}) {
				t.Errorf("%s: %q; the list is %+v", other, got, result.Changes)
			}
			if n := memberRows(t, db, `SELECT count(*) FROM page_versions WHERE page_id='agent'`) + memberRows(t, db, `SELECT count(*) FROM page_panels WHERE page_id='agent'`); n != 0 {
				t.Errorf("%d rows of the artifact that stays in the backup were added", n)
			}
			if len(result.RowsInsertedShortfalls) != 0 {
				t.Errorf("what stays in the backup reads as a loss: %+v", result.RowsInsertedShortfalls)
			}
		})
	}
}
