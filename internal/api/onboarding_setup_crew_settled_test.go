package api

import (
	"context"
	"testing"
	"time"
)

// Status runs ensureOnboardingSetupCrew on every dashboard load. Once the
// Guide exists and matches the current configuration, a call must be reads
// only: it completes while another connection holds the SQLite writer lock,
// and it moves no updated_at.
func TestEnsureOnboardingSetupCrew_SettledGuideDoesNotWrite(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	if err := insertOnboardingCredential(context.Background(), db, userID, wsID, "Key", "ANTHROPIC", "", "test-value", isoMillisNow()); err != nil {
		t.Fatal(err)
	}
	info, err := ensureOnboardingSetupCrew(context.Background(), db, testLogger(), wsID, userID)
	if err != nil {
		t.Fatalf("first ensure: %v", err)
	}
	const old = "2000-01-01T00:00:00Z"
	for _, q := range []string{
		`UPDATE crews SET updated_at = '` + old + `' WHERE id = ?`,
		`UPDATE agents SET updated_at = '` + old + `' WHERE id = ?`,
	} {
		id := info.CrewID
		if q[7:13] == "agents" {
			id = info.AgentID
		}
		if _, err := db.Exec(q, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE crew_templates SET updated_at = '` + old + `' WHERE is_builtin = 1 AND workspace_id IS NULL`); err != nil {
		t.Fatal(err)
	}

	writer, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	again, err := ensureOnboardingSetupCrew(ctx, db, testLogger(), wsID, userID)
	cancel()
	_, _ = writer.ExecContext(context.Background(), "ROLLBACK")
	_ = writer.Close()
	if err != nil {
		t.Fatalf("settled ensure needed the writer lock: %v", err)
	}
	if *again != *info {
		t.Fatalf("settled ensure returned %+v, want %+v", again, info)
	}

	var crewAt, agentAt string
	var movedTemplates int
	if err := db.QueryRow(`SELECT (SELECT updated_at FROM crews WHERE id = ?), (SELECT updated_at FROM agents WHERE id = ?),
		(SELECT COUNT(*) FROM crew_templates WHERE is_builtin = 1 AND workspace_id IS NULL AND updated_at <> ?)`,
		info.CrewID, info.AgentID, old).Scan(&crewAt, &agentAt, &movedTemplates); err != nil {
		t.Fatal(err)
	}
	if crewAt != old || agentAt != old || movedTemplates != 0 {
		t.Fatalf("settled ensure wrote: crew %s, agent %s, %d templates", crewAt, agentAt, movedTemplates)
	}
}

// A credential an admin removed from the Guide stays removed while another
// active credential of its provider still serves it. When that one goes too,
// the next call binds what is left, so a replaced credential still reaches
// the Guide.
func TestEnsureOnboardingSetupCrew_KeepsAnAdminsUnbind(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	for _, name := range []string{"First", "Second"} {
		if err := insertOnboardingCredential(context.Background(), db, userID, wsID, name, "ANTHROPIC", "", "test-value", isoMillisNow()); err != nil {
			t.Fatal(err)
		}
	}
	info, err := ensureOnboardingSetupCrew(context.Background(), db, testLogger(), wsID, userID)
	if err != nil {
		t.Fatal(err)
	}
	bound := func(name string) bool {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM agent_credentials ac JOIN credentials c ON c.id = ac.credential_id
			WHERE ac.agent_id = ? AND c.name = ?`, info.AgentID, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	if !bound("First") || !bound("Second") {
		t.Fatal("a new Guide did not get both credentials")
	}

	if _, err := db.Exec(`DELETE FROM agent_credentials WHERE agent_id = ? AND credential_id = (SELECT id FROM credentials WHERE name = 'Second')`, info.AgentID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := ensureOnboardingSetupCrew(context.Background(), db, testLogger(), wsID, userID); err != nil {
			t.Fatal(err)
		}
	}
	if bound("Second") {
		t.Fatal("a status poll re-attached the credential the admin removed")
	}

	if _, err := db.Exec(`UPDATE credentials SET deleted_at = ? WHERE name = 'First'`, isoMillisNow()); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureOnboardingSetupCrew(context.Background(), db, testLogger(), wsID, userID); err != nil {
		t.Fatal(err)
	}
	if !bound("Second") {
		t.Fatal("the Guide was left without its provider's remaining credential")
	}
}

// A bound credential of a type auto-assign never attaches must not count as
// the Guide's usable credential: once the only usable one is removed, the
// next poll attaches the remaining usable credential of the provider.
func TestEnsureOnboardingSetupCrew_IgnoresUnusableBoundCredential(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	for _, name := range []string{"Usable", "Other"} {
		if err := insertOnboardingCredential(context.Background(), db, userID, wsID, name, "ANTHROPIC", "", "test-value", isoMillisNow()); err != nil {
			t.Fatal(err)
		}
	}
	// "Other" is a credential auto-assign never attaches (not an API key,
	// CLI token or provider login), bound to the Guide by hand.
	if _, err := db.Exec(`UPDATE credentials SET type = 'SECRET' WHERE name = 'Other'`); err != nil {
		t.Fatal(err)
	}
	info, err := ensureOnboardingSetupCrew(context.Background(), db, testLogger(), wsID, userID)
	if err != nil {
		t.Fatal(err)
	}
	bound := func(name string) bool {
		t.Helper()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM agent_credentials ac JOIN credentials c ON c.id = ac.credential_id
			WHERE ac.agent_id = ? AND c.name = ?`, info.AgentID, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	if _, err := db.Exec(`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, created_at)
		SELECT 'ac-other', ?, id, 'OTHER', ? FROM credentials WHERE name = 'Other'`, info.AgentID, isoMillisNow()); err != nil {
		t.Fatal(err)
	}
	if !bound("Usable") || !bound("Other") {
		t.Fatal("setup did not bind the usable credential")
	}

	// The only usable credential goes away; a new usable one is added.
	if _, err := db.Exec(`UPDATE credentials SET deleted_at = ? WHERE name = 'Usable'`, isoMillisNow()); err != nil {
		t.Fatal(err)
	}
	if err := insertOnboardingCredential(context.Background(), db, userID, wsID, "Replacement", "ANTHROPIC", "", "test-value", isoMillisNow()); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureOnboardingSetupCrew(context.Background(), db, testLogger(), wsID, userID); err != nil {
		t.Fatal(err)
	}
	if !bound("Replacement") {
		t.Fatal("a bound credential auto-assign never uses blocked the usable replacement")
	}
}
