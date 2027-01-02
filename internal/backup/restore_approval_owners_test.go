package backup_test

import (
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

const approvalOwnerRows = `SELECT concat_ws('|',id,workspace_id,agent_id,COALESCE(user_id,'nobody'),COALESCE(set_by_user_id,'nobody'),set_at,COALESCE(ended_by_user_id,'nobody'),COALESCE(ended_at,'now'))
	FROM agent_approval_owners ORDER BY id`

// Alice is in no crew. She has a person who answers for her and had another. Bob has a
// creator. For Carol there was somebody once, and Dan's person was erased.
func seedApprovalOwners(t *testing.T, db *sql.DB) string {
	t.Helper()
	ws := seedWorkspace(t, db)
	rightsExec(t, db,
		`INSERT INTO users(id,email) VALUES('answers','answers@test.invalid'),('earlier','earlier@test.invalid')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-admin','ws_e2e_1','u_admin','OWNER'),('m-answers','ws_e2e_1','answers','MEMBER')`,
		`UPDATE agents SET created_by_user_id='u_admin' WHERE id='a_bob'`,
		`UPDATE agents SET crew_id=NULL WHERE id='a_alice'`,
		`INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_by_user_id,set_at,ended_by_user_id,ended_at) VALUES
			('o1','ws_e2e_1','a_alice','earlier','u_admin','2026-01-01T00:00:00Z','answers','2026-02-01T00:00:00Z'),
			('o2','ws_e2e_1','a_alice','answers','earlier','2026-02-01T00:00:00Z',NULL,NULL),
			('o3','ws_e2e_1','a_carol','answers','u_admin','2026-01-01T00:00:00Z','u_admin','2026-02-01T00:00:00Z'),
			('o4','ws_e2e_1','a_dan',NULL,NULL,'2026-01-01T00:00:00Z',NULL,NULL)`)
	return ws
}

// unansweredAgents are the agents a restore names, and how to help them.
func unansweredAgents(t *testing.T, changes []backup.RestoreChange) []string {
	t.Helper()
	for _, change := range changes {
		if change.What != "Agents without a person responsible for approvals" {
			continue
		}
		if change.State != backup.RestoredRestricted || change.Count != len(change.Names) || !strings.Contains(change.Next, "Owner or Admin") || !strings.Contains(change.Next, "ask again") {
			t.Errorf("the list says %+v", change)
		}
		return change.Names
	}
	return nil
}

func TestRestoreAndWhoAnswersForAnAgent(t *testing.T) {
	source := openMigratedDB(t)
	ws := seedApprovalOwners(t, source)
	owners := rightsList(t, source, approvalOwnerRows)
	fixture := backup.NewRestoreFixture(t, source, memberBackup(t, source, ws).Path)
	const removed = `UPDATE agent_approval_owners SET ended_at='2026-03-01T00:00:00Z',ended_by_user_id='u_admin' WHERE id='o2'`
	const trash = `UPDATE agents SET deleted_at='2026-03-02T00:00:00Z'`
	for name, c := range map[string]struct {
		since []string
		today bool // the rows of today stay, otherwise those of the bundle come
		named []string
		bob   string // who created Bob, afterwards
	}{
		"somebody was taken off an agent that is here":    {[]string{removed}, true, nil, "u_admin"},
		"an agent that is here never had a record":        {[]string{`DELETE FROM agent_approval_owners`}, true, nil, "u_admin"},
		"the creator of an agent that is here was erased": {[]string{`UPDATE agents SET created_by_user_id=NULL WHERE id='a_bob'`}, true, nil, ""},
		"the agents are gone":                             {[]string{`DELETE FROM agents`}, false, []string{"Carol", "Dan"}, "u_admin"},
		"the agents were deleted after the change":        {[]string{removed, trash}, true, nil, "u_admin"},
		"the creator was erased, then the agents deleted": {[]string{`UPDATE agents SET created_by_user_id=NULL WHERE id='a_bob'`, trash}, true, []string{"Bob"}, ""},
		"somebody else answers, then the agents were deleted": {[]string{removed,
			`INSERT INTO agent_approval_owners(id,workspace_id,agent_id,user_id,set_by_user_id,set_at) VALUES('o5','ws_e2e_1','a_alice','earlier','u_admin','2026-03-01T00:00:00Z')`, trash},
			true, nil, "u_admin"},
		"a creator was recorded since, then the agents deleted":   {[]string{`UPDATE agents SET created_by_user_id='u_admin' WHERE id='a_carol'`, trash}, true, nil, "u_admin"},
		"nothing was ever recorded, then the agents were deleted": {[]string{`DELETE FROM agent_approval_owners`, trash}, true, []string{"Carol", "Dan"}, "u_admin"},
	} {
		t.Run(name, func(t *testing.T) {
			db, path, release := fixture.Copy(t)
			defer release()
			want := owners
			rightsExec(t, db, c.since...)
			if c.today {
				want = rightsList(t, db, approvalOwnerRows)
			}
			here := 4
			if slices.Contains(c.since, trash) {
				here = 1 // only Bob has no record; whoever has one stays in the trash with it
				if len(want) == 0 {
					here = 3 // Alice has a chat
				}
			}
			members := rightsList(t, db, memberList, ws)
			const creator = `SELECT COALESCE(created_by_user_id,'') FROM agents WHERE id='a_bob'`
			dry := restoreMembers(t, db, backup.RestoreOptions{Path: path, DryRun: true})
			result := restoreMembers(t, db, backup.RestoreOptions{Path: path})
			if got := rightsList(t, db, approvalOwnerRows); !slices.Equal(got, want) {
				t.Errorf("records\n%q, want\n%q", got, want)
			}
			if n := memberRows(t, db, `SELECT count(*) FROM agents WHERE deleted_at IS NULL`); n != here {
				t.Errorf("%d agents are here, want %d", n, here)
			}
			if got := unansweredAgents(t, result.Changes); !slices.Equal(got, c.named) {
				t.Errorf("named %q, want %q", got, c.named)
			}
			if !reflect.DeepEqual(dry.Changes, result.Changes) {
				t.Errorf("the dry run said\n%+v\nthe restore did\n%+v", dry.Changes, result.Changes)
			}
			if got := rightsList(t, db, creator); !slices.Equal(got, []string{c.bob}) {
				t.Errorf("Bob was created by %q, want %q", got, c.bob)
			}
			restoreMembers(t, db, backup.RestoreOptions{Path: path})
			if got := rightsList(t, db, approvalOwnerRows); !slices.Equal(got, want) {
				t.Errorf("a second restore changed the records to\n%q", got)
			}
			if got := rightsList(t, db, memberList, ws); !slices.Equal(got, members) {
				t.Errorf("members changed from %q to %q", members, got)
			}
		})
	}
}

// An older backup has no such record. A creator answers for the agent anyway,
// and the others are named although the backup says nothing about them.
func TestRestoreOfABackupFromBeforeApprovalOwners(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedApprovalOwners(t, db)
	schema := rightsList(t, db, `SELECT sql FROM sqlite_master WHERE tbl_name='agent_approval_owners' AND sql IS NOT NULL ORDER BY type DESC`)
	rightsExec(t, db, `DROP TABLE agent_approval_owners`)
	created := memberBackup(t, db, ws)
	rightsExec(t, db, append(schema, `DELETE FROM agents`)...)
	dry := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path, DryRun: true})
	result := restoreMembers(t, db, backup.RestoreOptions{Path: created.Path})
	for name, changes := range map[string][]backup.RestoreChange{"dry run": dry.Changes, "restore": result.Changes} {
		if got, want := unansweredAgents(t, changes), []string{"Alice", "Carol", "Dan"}; !slices.Equal(got, want) {
			t.Errorf("the %s named %q, want %q", name, got, want)
		}
	}
	if got := rightsList(t, db, approvalOwnerRows); len(got) != 0 {
		t.Errorf("somebody was made up: %q", got)
	}
}

// The people in the record are matched like all others, and being named in it
// makes nobody a member.
func TestRestoreMatchesWhoAnswersForAnAgent(t *testing.T) {
	source := openMigratedDB(t)
	created := memberBackup(t, source, seedApprovalOwners(t, source))
	restore := func(people string) (*sql.DB, error) {
		db := openMigratedDB(t)
		rightsExec(t, db, `INSERT INTO users(id,email,instance_role) VALUES('boss','boss@test.invalid','ADMIN')`, `INSERT INTO users(id,email) VALUES `+people)
		_, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: created.Path, Passphrase: memberRemovalPassphrase,
			Actor: backup.Actor{UserID: "boss", Email: "boss@test.invalid", Role: "OWNER"}})
		return db, err
	}

	db, err := restore(`('answers-here','answers@test.invalid')`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"o1|ws_e2e_1|a_alice|earlier|u_admin|2026-01-01T00:00:00Z|answers-here|2026-02-01T00:00:00Z",
		"o2|ws_e2e_1|a_alice|answers-here|earlier|2026-02-01T00:00:00Z|nobody|now",
		"o3|ws_e2e_1|a_carol|answers-here|u_admin|2026-01-01T00:00:00Z|u_admin|2026-02-01T00:00:00Z",
		"o4|ws_e2e_1|a_dan|nobody|nobody|2026-01-01T00:00:00Z|nobody|now",
	}
	if got := rightsList(t, db, approvalOwnerRows); !slices.Equal(got, want) {
		t.Errorf("records\n%q, want\n%q", got, want)
	}
	if got := rightsList(t, db, memberList, "ws_e2e_1"); !slices.Equal(got, []string{"boss@test.invalid OWNER"}) {
		t.Errorf("members are %q", got)
	}
	if n := memberRows(t, db, `SELECT count(*) FROM users WHERE id='earlier' AND suspended_at IS NOT NULL`); n != 1 {
		t.Error("a former member from the bundle can sign in")
	}

	db, err = restore(`('earlier','somebody-else@test.invalid')`)
	if !errors.Is(err, backup.ErrPeopleConflict) {
		t.Errorf("an id of somebody else: %v", err)
	}
	if n := memberRows(t, db, `SELECT count(*) FROM agents`) + memberRows(t, db, `SELECT count(*) FROM agent_approval_owners`) + memberRows(t, db, `SELECT count(*) FROM workspaces`); n != 0 {
		t.Error("a refused restore wrote something")
	}
}
