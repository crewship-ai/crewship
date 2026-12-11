package api

import (
	"database/sql"
	"net/http"
	"testing"
)

// failLeaseWrites makes every write of agent_credentials.expires_at fail, which
// is a failure between "grant inserted" and "lease written" for both minting
// sites below.
func failLeaseWrites(t *testing.T, db *sql.DB) {
	t.Helper()
	execOrFatal(t, db, `
		CREATE TRIGGER fail_lease_write BEFORE UPDATE OF expires_at ON agent_credentials
		BEGIN SELECT RAISE(ABORT, 'injected lease write failure'); END`)
}

func countGrants(t *testing.T, db *sql.DB, agentID, credID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM agent_credentials WHERE agent_id = ? AND credential_id = ?`,
		agentID, credID).Scan(&n); err != nil {
		t.Fatalf("count grants: %v", err)
	}
	return n
}

// With auto-lease on, approve may only ever leave a LEASED grant. If the lease
// write fails after the grant row is in, no grant may remain: a standing grant
// is what the opt-in exists to prevent.
func TestEscalationApprove_FailedLeaseLeavesNoStandingGrant(t *testing.T) {
	h, userID, wsID, crewID, leadID, _ := newQueryHandler(t)
	escID, credID := seedCredentialEscalation(t, h.db, userID, wsID, crewID, leadID)
	enableAutoLease(t, h.db, wsID, 900)
	failLeaseWrites(t, h.db)

	if rr := approveEscalation(t, h, userID, wsID, escID); rr.Code != http.StatusOK {
		t.Fatalf("approve: status = %d body=%s", rr.Code, rr.Body.String())
	}
	if n := countGrants(t, h.db, leadID, credID); n != 0 {
		t.Fatalf("approve left %d grant row(s) after the lease write failed; want none", n)
	}
}

// Supply grants and leases in the transaction that activates the credential
// and resolves the escalation. A failed lease write rolls all of it back, so
// the human can retry, and no standing grant is left behind.
func TestSupplyEscalationCredential_FailedLeaseLeavesNoStandingGrant(t *testing.T) {
	f := newSupplyFixture(t)
	escID, credID := f.ask(t, askMetadata)
	enableAutoLease(t, f.h.db, f.wsID, 900)
	failLeaseWrites(t, f.h.db)

	rr := f.supply(t, escID, map[string]any{"value": "lease-atomic-test-value"})
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("supply: status = %d, want 500 when the lease cannot be written; body=%s", rr.Code, rr.Body.String())
	}
	if n := countGrants(t, f.h.db, f.agentID, credID); n != 0 {
		t.Fatalf("supply left %d grant row(s) after the lease write failed; want none", n)
	}
	var escStatus, credStatus string
	if err := f.h.db.QueryRow(`SELECT status FROM escalations WHERE id = ?`, escID).Scan(&escStatus); err != nil {
		t.Fatalf("read escalation: %v", err)
	}
	if err := f.h.db.QueryRow(`SELECT status FROM credentials WHERE id = ?`, credID).Scan(&credStatus); err != nil {
		t.Fatalf("read credential: %v", err)
	}
	if escStatus != "PENDING" || credStatus != credentialStatusRequested {
		t.Errorf("after a failed supply: escalation %s, credential %s; want PENDING and %s",
			escStatus, credStatus, credentialStatusRequested)
	}
}

// breakLeaseRuleReads makes every read of the workspace lease rule fail.
func breakLeaseRuleReads(t *testing.T, db *sql.DB) {
	t.Helper()
	execOrFatal(t, db, `ALTER TABLE keeper_governance_settings RENAME COLUMN auto_lease_seconds TO auto_lease_seconds_unreadable`)
}

// A lease rule that cannot be read must not be taken for "leases off": with
// leases on, supply would then commit a grant that never expires.
func TestSupplyEscalationCredential_UnreadableLeaseRuleLeavesNoStandingGrant(t *testing.T) {
	f := newSupplyFixture(t)
	escID, credID := f.ask(t, askMetadata)
	enableAutoLease(t, f.h.db, f.wsID, 900)
	breakLeaseRuleReads(t, f.h.db)

	rr := f.supply(t, escID, map[string]any{"value": "lease-rule-test-value"})
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("supply: status = %d, want 500 when the lease rule cannot be read; body=%s", rr.Code, rr.Body.String())
	}
	if n := countGrants(t, f.h.db, f.agentID, credID); n != 0 {
		t.Fatalf("supply left %d grant row(s) without a readable lease rule; want none", n)
	}
}

// Approve must not leave a standing grant when the lease rule cannot be read.
func TestEscalationApprove_UnreadableLeaseRuleLeavesNoGrant(t *testing.T) {
	h, userID, wsID, crewID, leadID, _ := newQueryHandler(t)
	escID, credID := seedCredentialEscalation(t, h.db, userID, wsID, crewID, leadID)
	enableAutoLease(t, h.db, wsID, 900)
	breakLeaseRuleReads(t, h.db)

	if rr := approveEscalation(t, h, userID, wsID, escID); rr.Code != http.StatusOK {
		t.Fatalf("approve: status = %d body=%s", rr.Code, rr.Body.String())
	}
	if n := countGrants(t, h.db, leadID, credID); n != 0 {
		t.Fatalf("approve left %d grant row(s) without a readable lease rule; want none", n)
	}
}
