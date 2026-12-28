//go:build !clionly

package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/database"
)

// What the upgrade will do is said before it, the worst thing first.
func TestSetupLinksPreviewSaysWhoLosesAccess(t *testing.T) {
	print := func(left database.AdministratorSignIn, accounts ...database.SetupLinkAccount) string {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		printSetupLinkAccounts(cmd, left, accounts)
		return out.String()
	}
	if got := print(database.NoAdministratorSignsIn); !strings.Contains(got, database.RestoreAccountCommand) {
		t.Errorf("missing recovery warning without suspensions: %q", got)
	}
	if got := print(database.AdministratorSignsIn); got != "The upgrade suspends and lists nobody.\n" {
		t.Errorf("nobody: %q", got)
	}
	suspend := database.SetupLinkAccount{UserID: "a", Email: "a@example.test", Evidence: database.LinkToWorkspace, Suspend: true, Administrator: true}
	if got := print(database.AdministratorUnconfirmed, suspend); !strings.HasPrefix(got, "After the upgrade the instance administrators who are left") || !strings.Contains(got, database.RestoreAccountCommand) {
		t.Errorf("only another service: %q", got)
	}
	if got := print(database.NoAdministratorNamed, suspend); !strings.HasPrefix(got, "AFTER THE UPGRADE THERE IS NO INSTANCE ADMINISTRATOR") || !strings.Contains(got, "crewship admin instance add-admin <email> --local") || !strings.Contains(got, database.RestoreAccountCommand) {
		t.Errorf("nobody is named: %q", got)
	}
	got := print(database.NoAdministratorSignsIn, suspend,
		database.SetupLinkAccount{UserID: "b", Email: "b@example.test", Evidence: database.LinkUnrecorded})
	if !strings.HasPrefix(got, "AFTER THE UPGRADE NO INSTANCE ADMINISTRATOR CAN SIGN IN") || !strings.Contains(got, database.RestoreAccountCommand) {
		t.Errorf("the lockout is not first: %q", got)
	}
	suspended, listed := strings.Index(got, "Suspended by the upgrade (1)"), strings.Index(got, "they keep their access (1)")
	if suspended < 0 || listed < suspended || !strings.Contains(got[suspended:listed], "a@example.test") || !strings.Contains(got[listed:], "b@example.test: cannot be verified") {
		t.Errorf("groups: %q", got)
	}
}

func TestDoctorRemindsOfSuspendedAccounts(t *testing.T) {
	dbURL := initTestDB(t)
	t.Setenv("DATABASE_URL", dbURL)
	db, err := database.Open(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO users(id,email,hashed_password,instance_role) VALUES('admin','admin@example.test','h','ADMIN')`); err != nil {
		t.Fatal(err)
	}
	if got := checkAccountReviews(t.Context()); got.status != "PASS" {
		t.Fatalf("nobody waits: %+v", got)
	}
	if _, err := db.Exec(`INSERT INTO users(id,email,hashed_password,suspended_at) VALUES('s','s@example.test','h','2026-12-27T00:00:00Z');
		INSERT INTO account_access_reviews(user_id,result,evidence,created_at) VALUES('s','suspended','workspace_link','2026-12-27T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if got := checkAccountReviews(t.Context()); got.status != "WARN" || got.detail == "" {
		t.Fatalf("one waits: %+v", got)
	}
}

func TestSuspendedAccountsNoticeGivesTheCommand(t *testing.T) {
	if got := suspendedAccountsNotice(0); got != "" {
		t.Errorf("nobody: %q", got)
	}
	if got := suspendedAccountsNotice(2); !strings.Contains(got, "2 account(s)") || !strings.Contains(got, database.RestoreAccountCommand) {
		t.Errorf("two: %q", got)
	}
}
