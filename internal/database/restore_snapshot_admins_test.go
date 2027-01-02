package database

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Who administers the instance after a restore depends on the stored roles, on
// whether the server has already named somebody by itself, and on the owner in
// its environment.
func TestRestoreSnapshotComparesInstanceAdministrators(t *testing.T) {
	const (
		marked   = `INSERT INTO app_settings(key,value) VALUES('instance.admin_bootstrapped','already named');`
		nobody   = `UPDATE users SET instance_role=NULL;`
		owner    = `instance administrator "owner@example.test"`
		member   = `instance administrator "member@example.test"`
		noAdmin  = "crewship admin instance add-admin"
		twoAdmin = `UPDATE users SET instance_role='ADMIN';`
	)
	original, originalSnapshot := accessFixture(t) // u1 has the role and owns the workspace
	for _, tc := range []struct {
		name, now, then, env string
		returns, lost        []string
		note                 bool
	}{
		{name: "the server named the owner after the upgrade", now: marked, then: nobody},
		{name: "not asked yet on either side", now: nobody, then: nobody},
		{name: "role taken, the older version would name the owner again", now: nobody + marked, then: nobody, returns: []string{owner + " comes back"}},
		{name: "role taken from somebody named", now: marked, then: marked + twoAdmin, returns: []string{member + " comes back"}},
		{name: "handed over since", now: nobody + marked + `UPDATE users SET instance_role='ADMIN' WHERE id='u2'`, then: nobody, returns: []string{owner + " comes back"}, lost: []string{member}},
		{name: "somebody named since", now: marked + twoAdmin, then: marked, lost: []string{member}},
		{name: "nobody left", now: marked, then: nobody + marked, lost: []string{owner}, note: true},
		{name: "nobody left, but an owner is configured", now: marked, then: nobody + marked, env: "OWNER@example.test", lost: []string{owner}},
		{name: "the configured owner has no account", now: marked, then: nobody + marked, env: "gone@example.test", lost: []string{owner}, note: true},
		{name: "a configured owner stops the automatic naming", now: nobody + marked, then: nobody, env: "member@example.test"},
		{name: "role taken from a suspended account", now: marked, then: marked + twoAdmin + `UPDATE users SET suspended_at='2026-12-01T00:00:00Z' WHERE id='u2'`, returns: []string{member + " comes back"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_OWNER_EMAIL", tc.env)
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, tc.now)
			execAt(t, snapshot, tc.then)
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			var returns, lost []string
			for _, item := range access.Returns {
				if strings.HasPrefix(item, "instance administrator") {
					returns = append(returns, item)
				}
			}
			for _, item := range access.Lost {
				if strings.HasPrefix(item, "instance administrator") {
					lost = append(lost, item)
				}
			}
			require.Equal(t, tc.returns, returns)
			require.Equal(t, tc.lost, lost)
			require.Equal(t, tc.note, strings.Contains(strings.Join(access.Notes, " "), noAdmin))
			if tc.note {
				require.Contains(t, strings.Join(access.Notes, " "), "add-admin owner@example.test --local")
			}
		})
	}
}

// The service can have an owner that this command does not know about. While
// nobody says so, the comparison has to hold with one and without one.
func TestRestoreSnapshotAsksForTheOwnerOfTheService(t *testing.T) {
	const nobody = `UPDATE users SET instance_role=NULL;`
	none, member := "", "member@example.test"
	original, originalSnapshot := accessFixture(t)
	for _, tc := range []struct {
		name, now, then string
		env             *string
		want            string
	}{
		{name: "named owner of the oldest workspace, nobody now", now: nobody, want: "depending on CREWSHIP_OWNER_EMAIL"},
		{name: "confirmed that there is none", now: nobody, env: &none},
		{name: "confirmed other owner", now: nobody, env: &member, want: `"owner@example.test" comes back`},
		{name: "the same either way", now: nobody, then: nobody},
		{name: "named on both sides"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_OWNER_EMAIL", "")
			if tc.env == nil {
				require.NoError(t, os.Unsetenv("CREWSHIP_OWNER_EMAIL"))
			} else {
				t.Setenv("CREWSHIP_OWNER_EMAIL", *tc.env)
			}
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, tc.now)
			execAt(t, snapshot, tc.then)
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			if tc.want == "" {
				require.Empty(t, access.Returns)
				return
			}
			require.Len(t, access.Returns, 1)
			require.Contains(t, access.Returns[0], tc.want)
		})
	}
}
