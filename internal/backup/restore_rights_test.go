package backup_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

func rightsExec(t *testing.T, db *sql.DB, queries ...string) {
	t.Helper()
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func rightsList(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// The workspace as it was backed up: two people run it, one works in it.
func seedRights(t *testing.T, db *sql.DB) *backup.CreateResult {
	t.Helper()
	ws := seedWorkspace(t, db)
	rightsExec(t, db,
		`INSERT INTO users(id,email) VALUES('lowered','lowered@test.invalid'),('left','left@test.invalid'),('guest','guest@test.invalid')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES
			('m-admin','ws_e2e_1','u_admin','OWNER','trusted'),('m-lowered','ws_e2e_1','lowered','ADMIN','trusted'),
			('m-left','ws_e2e_1','left','OWNER','trusted'),('m-guest','ws_e2e_1','guest','VIEWER','restricted')`,
		`INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('cm-lowered','c_alpha','lowered','MANAGER'),('cm-left','c_alpha','left','MANAGER')`,
		`INSERT INTO access_grants(id,member_id,resource_kind,crew_id,operation,created_by,created_at) VALUES('g-guest','m-guest','crew','c_alpha','view','u_admin','2026-01-01')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('page','ws_e2e_1','page','Page','u_admin','{}'),('lost','ws_e2e_1','lost','Lost','u_admin','{}')`,
		`INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES('page','user','lowered','write','u_admin','2026-01-01T00:00:00Z'),('lost','user','lowered','read','u_admin','2026-01-01T00:00:00Z')`,
	)
	return memberBackup(t, db, ws)
}

const memberList = `SELECT u.email||' '||m.role FROM workspace_members m JOIN users u ON u.id=m.user_id WHERE m.workspace_id=? ORDER BY 1`
const invitedList = `SELECT email||' '||role FROM workspace_invitations WHERE workspace_id=? AND accepted_at IS NULL AND approved_at IS NULL ORDER BY 1`

// What changed after the backup stays, whether the restore merges or replaces.
func TestRestoreKeepsTodaysRights(t *testing.T) {
	source := openMigratedDB(t)
	fixture := backup.NewRestoreFixture(t, source, seedRights(t, source).Path)
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "merge", true: "replace"}[replace], func(t *testing.T) {
			db, path, release := fixture.Copy(t)
			defer release()
			rightsExec(t, db,
				`UPDATE workspace_members SET role='VIEWER' WHERE id='m-lowered'`,
				`DELETE FROM crew_members WHERE id='cm-lowered'`,
				`DELETE FROM workspace_members WHERE id='m-left'`, `DELETE FROM crew_members WHERE id='cm-left'`,
				`DELETE FROM access_grants WHERE id='g-guest'`,
				`DELETE FROM page_grants WHERE page_id='page'`, `DELETE FROM pages WHERE id='lost'`,
				`INSERT INTO users(id,email) VALUES('joined','joined@test.invalid')`,
				`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-joined','ws_e2e_1','joined','MANAGER')`,
				`INSERT INTO crew_members(id,crew_id,user_id,role) VALUES('cm-joined','c_beta','joined','MEMBER')`,
				`INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES('page','user','joined','read','u_admin','2026-02-01T00:00:00Z')`,
			)
			before := map[string][]string{}
			const crewList = `SELECT user_id||' '||role FROM crew_members WHERE user_id IN ('lowered','left','joined') ORDER BY 1`
			const grantList = `SELECT subject_id||' '||level||' '||COALESCE(retired_at,'live') FROM page_grants WHERE page_id='page' ORDER BY 1`
			before["members"], before["crew"], before["page"] = rightsList(t, db, memberList, "ws_e2e_1"), rightsList(t, db, crewList), rightsList(t, db, grantList)

			result := restoreMembers(t, db, backup.RestoreOptions{Path: path, Replace: replace})

			for name, now := range map[string][]string{"members": rightsList(t, db, memberList, "ws_e2e_1"), "crew": rightsList(t, db, crewList), "page": rightsList(t, db, grantList)} {
				if !slices.Equal(before[name], now) {
					t.Errorf("%s changed from %q to %q", name, before[name], now)
				}
			}
			if n := memberRows(t, db, `SELECT count(*) FROM access_grants`); n != 0 {
				t.Errorf("%d withdrawn grants are back", n)
			}
			// The page that was gone comes back, and is shared again by hand.
			var shared []string
			if replace {
				shared = []string{"lowered"}
			}
			if got := rightsList(t, db, `SELECT subject_id FROM page_grants WHERE page_id='lost'`); !slices.Equal(got, shared) {
				t.Errorf("the restored page is shared with %q", got)
			}
			if got, want := rightsList(t, db, invitedList, "ws_e2e_1"), []string{"left@test.invalid ADMIN"}; !slices.Equal(got, want) || result.InvitationsWaiting != 1 {
				t.Errorf("invited %q (%d reported), want %q", got, result.InvitationsWaiting, want)
			}
			for _, gap := range result.RowsInsertedShortfalls {
				if replace && slices.Contains([]string{"workspace_members", "crew_members", "access_grants", "page_grants"}, gap.Table) {
					t.Errorf("rights that are not restored read as a loss: %+v", gap)
				}
			}
			// Once more changes nothing and invites nobody twice.
			again := restoreMembers(t, db, backup.RestoreOptions{Path: path, Replace: replace})
			if got := rightsList(t, db, memberList, "ws_e2e_1"); !slices.Equal(before["members"], got) || len(rightsList(t, db, invitedList, "ws_e2e_1")) != 1 || again.InvitationsWaiting > 1 {
				t.Errorf("a second restore: members %q, invitations %d", got, again.InvitationsWaiting)
			}
		})
	}
}

// On a new installation the workspace belongs to whoever restores it. Nobody
// else is let in, whatever the bundle says about them.
func TestRestoreOfANewWorkspaceBelongsToWhoeverRestoresIt(t *testing.T) {
	created := seedRights(t, openMigratedDB(t))
	target := openMigratedDB(t)
	rightsExec(t, target, `INSERT INTO users(id,email,instance_role) VALUES('new-id','Admin@E2E.test','ADMIN')`)
	actor := backup.Actor{UserID: "new-id", Email: "Admin@E2E.test", Role: "OWNER"}
	result, err := backup.RestoreConfirmed(t.Context(), target, backup.RestoreOptions{Path: created.Path, Passphrase: memberRemovalPassphrase, Actor: actor})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rightsList(t, target, memberList, "ws_e2e_1"), []string{"Admin@E2E.test OWNER"}; !slices.Equal(got, want) {
		t.Errorf("members %q, want %q", got, want)
	}
	if got, want := rightsList(t, target, invitedList, "ws_e2e_1"), []string{"left@test.invalid ADMIN", "lowered@test.invalid ADMIN"}; !slices.Equal(got, want) || result.InvitationsWaiting != 2 {
		t.Errorf("invited %q, want %q", got, want)
	}
	if n := memberRows(t, target, `SELECT count(*) FROM users WHERE id!='new-id' AND (suspended_at IS NULL OR hashed_password IS NOT NULL AND hashed_password!='!')`); n != 0 {
		t.Errorf("%d people from the bundle could sign in", n)
	}
	if n := memberRows(t, target, `SELECT count(*) FROM pages WHERE owner_user_id='new-id'`); n != 2 {
		t.Errorf("%d artifacts belong to the administrator's account, want 2", n)
	}
}

// Who the people are is asked before anything is written.
func TestRestoreAsksWhoThePeopleAre(t *testing.T) {
	created := seedRights(t, openMigratedDB(t))
	restore := func(db *sql.DB, admin bool, code string) error {
		_, err := backup.RestoreBackup(context.Background(), db, backup.RestoreOptions{
			Path: created.Path, Passphrase: memberRemovalPassphrase, Actor: backup.Actor{UserID: "boss", Email: "boss@test.invalid", Role: "OWNER"},
			InstanceAdmin: admin, ConfirmPeople: code,
		})
		return err
	}
	fresh := func(people string) *sql.DB {
		db := openMigratedDB(t)
		rightsExec(t, db, `INSERT INTO users(id,email,instance_role) VALUES('boss','boss@test.invalid','ADMIN')`, `INSERT INTO users(id,email) VALUES `+people,
			`INSERT INTO workspaces(id,name,slug) VALUES('ws_e2e_1','E2E Workspace','e2e-ws')`,
			`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-boss','ws_e2e_1','boss','OWNER')`)
		return db
	}
	empty := func(db *sql.DB) {
		t.Helper()
		if n := memberRows(t, db, `SELECT count(*) FROM crews`) + memberRows(t, db, `SELECT count(*) FROM workspace_invitations`); n != 0 {
			t.Error("a refused restore wrote something")
		}
	}

	db := fresh(`('other','lowered@test.invalid')`)
	err := restore(db, false, "")
	if !errors.Is(err, backup.ErrPeopleUnconfirmed) || !strings.Contains(err.Error(), "instance administrator") || strings.Contains(err.Error(), "lowered") {
		t.Errorf("somebody else is told: %v", err)
	}
	var ask *backup.PeopleUnconfirmedError
	if err = restore(db, true, "wrong"); !errors.As(err, &ask) || len(ask.Matches) != 1 || ask.Matches[0].ServerID != "other" || ask.Matches[0].BundleID != "lowered" {
		t.Fatalf("the administrator is asked: %v", err)
	}
	empty(db)
	// Somebody more matches by the time the answer comes.
	rightsExec(t, db, `INSERT INTO users(id,email) VALUES('late','LEFT@test.invalid')`)
	if err = restore(db, true, ask.Code); !errors.As(err, &ask) || len(ask.Matches) != 2 {
		t.Fatalf("an answer about other people was taken: %v", err)
	}
	empty(db)
	if err = restore(db, true, ask.Code); err != nil {
		t.Fatal(err)
	}

	for name, people := range map[string]string{
		"the id is somebody else here":                         `('lowered','stranger@test.invalid')`,
		"the id is somebody else and the address has an owner": `('lowered','stranger@test.invalid'),('other','lowered@test.invalid')`,
	} {
		db := fresh(people)
		if err := restore(db, true, ""); !errors.Is(err, backup.ErrPeopleConflict) {
			t.Errorf("%s: %v", name, err)
		}
		empty(db)
	}
}

// Restoring never raises a role in a workspace that is here, owner or not.
func TestRestoreRaisesNobodyInAnExistingWorkspace(t *testing.T) {
	for _, replace := range []bool{false, true} {
		db := openMigratedDB(t)
		created := seedRights(t, db)
		rightsExec(t, db, `DELETE FROM workspace_members`, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-now','ws_e2e_1','u_admin','ADMIN')`)
		restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, Replace: replace})
		if got, want := rightsList(t, db, memberList, "ws_e2e_1"), []string{"admin@e2e.test ADMIN"}; !slices.Equal(got, want) {
			t.Errorf("replace %t: members %q, want %q", replace, got, want)
		}
	}
}
