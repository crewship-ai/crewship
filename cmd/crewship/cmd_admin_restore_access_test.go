//go:build !clionly

package main

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// The way in when the upgrade suspended the last instance administrator. It
// has to work on the database of an older version too, which keeps no reviews.
func TestAdminLocalResetRestoresAccess(t *testing.T) {
	const (
		older    = `DROP TABLE account_access_reviews;`
		somebody = `UPDATE users SET suspended_reason='left the company';`
	)
	for name, tc := range map[string]struct {
		prepare   string
		flag      string
		suspended int
		linked    int
		note      string // the flag it asks for
	}{
		"without a flag":             {``, "", 1, 1, "--restore-access"},
		"suspended by the upgrade":   {``, "--restore-access", 0, 0, ""},
		"older database":             {older, "--restore-access", 0, 0, ""},
		"suspended by somebody":      {somebody, "--restore-access", 1, 0, "--reactivate"},
		"somebody, without a flag":   {somebody, "", 1, 1, "--reactivate"},
		"somebody, older database":   {somebody + older, "--restore-access", 1, 0, "--reactivate"},
		"somebody, knowingly":        {somebody, "--reactivate", 0, 0, ""},
		"somebody, older, knowingly": {somebody + older, "--reactivate", 0, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dbURL := initTestDB(t)
			t.Setenv("DATABASE_URL", dbURL)
			db, err := database.Open(dbURL)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`INSERT INTO users(id,email,hashed_password,suspended_at,suspended_reason,updated_at)
				VALUES('last-admin','last-admin@example.invalid','old','2026-12-27T00:00:00Z','` + database.AccountReviewReason + `','2026-01-01T00:00:00Z');
				INSERT INTO accounts(id,userId,type,provider,providerAccountId) VALUES('o','last-admin','oauth','google','g');
				INSERT INTO account_access_reviews(user_id,result,evidence,created_at) VALUES('last-admin','suspended','workspace_link','2026-12-27T00:00:00Z')`); err != nil {
				t.Fatal(err)
			}
			if tc.prepare != "" {
				if _, err := db.Exec(tc.prepare); err != nil {
					t.Fatal(err)
				}
			}
			cmd, _ := newAdminCovCmd(runAdminResetPassword)
			cmd.Flags().Bool("restore-access", false, "")
			cmd.Flags().Bool("reactivate", false, "")
			var notes strings.Builder
			cmd.SetErr(&notes)
			cmd.SetIn(strings.NewReader("a-new-local-password\n"))
			args := []string{"--local", "--email=last-admin@example.invalid", "--password-stdin"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			count := func(query string) (n int) {
				if err := db.QueryRow(query).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if n := count(`SELECT count(*) FROM users WHERE suspended_at IS NOT NULL`); n != tc.suspended {
				t.Errorf("suspended = %d, want %d", n, tc.suspended)
			}
			if n := count(`SELECT count(*) FROM users WHERE hashed_password='old'`); n != 0 {
				t.Error("the password did not change")
			}
			if n := count(`SELECT count(*) FROM accounts`); n != tc.linked {
				t.Errorf("linked sign-ins = %d, want %d", n, tc.linked)
			}
			if (tc.note == "") != (notes.String() == "") || !strings.Contains(notes.String(), tc.note) {
				t.Errorf("notes = %q", notes.String())
			}
			if !strings.Contains(tc.prepare, older) {
				if n := count(`SELECT count(*) FROM account_access_reviews WHERE resolved_at IS NULL`); n != tc.linked {
					t.Errorf("open reviews = %d, want %d", n, tc.linked)
				}
			}
		})
	}
}

func TestAdminRestoreAccessUsesExactStoredAddress(t *testing.T) {
	dbURL := initTestDB(t)
	t.Setenv("DATABASE_URL", dbURL)
	execAdminSQL(t, dbURL, `DROP INDEX idx_users_email_nocase;
		INSERT INTO users(id,email,hashed_password,suspended_at,suspended_reason) VALUES
		('admin-one','Owner@example.test','old','2026-01-01','`+database.AccountReviewReason+`'),
		('other','owner@example.test','unchanged',NULL,NULL)`)
	reset := func(address string) (string, error) {
		cmd, out := newAdminCovCmd(runAdminResetPassword)
		cmd.Flags().Bool("restore-access", false, "")
		cmd.SetIn(strings.NewReader("a-new-local-password\n"))
		cmd.SetArgs([]string{"--local", "--email=" + address, "--restore-access", "--password-stdin"})
		err := cmd.Execute()
		return out.String(), err
	}
	if _, err := reset("OWNER@example.test"); err == nil || !strings.Contains(err.Error(), "exact") {
		t.Fatalf("expected instructions for an ambiguous address, got %v", err)
	}
	out, err := reset(" Owner@example.test ")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Owner@example.test") || !strings.Contains(out, "admin-one") {
		t.Error("reset did not identify the selected account")
	}
	if queryAdminString(t, dbURL, `SELECT id FROM users WHERE suspended_at IS NULL AND hashed_password<>'old' AND id='admin-one'`) != "admin-one" {
		t.Error("the selected account was not restored")
	}
	if queryAdminString(t, dbURL, `SELECT hashed_password FROM users WHERE id='other'`) != "unchanged" {
		t.Error("another account changed")
	}
}
