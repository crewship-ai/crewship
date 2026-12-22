package api

import (
	"fmt"
	"testing"
)

// An administrator who transfers somebody else's private artifact to
// themselves is named as gaining Edit by it; a transfer to another person is
// not marked.
func TestOwnershipTransferToOneselfIsMarkedInTheAudit(t *testing.T) {
	for _, self := range []bool{true, false} {
		t.Run(fmt.Sprintf("self=%t", self), func(t *testing.T) {
			r, h := ownershipFixture(t, "page_artifacts")
			successor := "reader"
			if self {
				successor = r.adminID
			}
			wantCode(t, ownershipCall(t, r, h, "POST", "/", fmt.Sprintf(`{"expected_owner_user_id":%q,"successor_user_id":%q}`, r.userID, successor)), 200, "transfer")
			entry := r.spy.firstOfType(entryPageOwnerTransferred)
			if entry == nil {
				t.Fatal("transfer without its record")
			}
			gained, _ := entry.Payload[auditActorGainsEdit].(bool)
			via, _ := entry.Payload[auditActorEditVia].(string)
			if gained != self || (via == actorEditViaTransfer) != self {
				t.Errorf("gains %v via %q, want marked %v", gained, via, self)
			}
		})
	}
}

// A departing member's page changes hands together with its record: when the
// record cannot be written, the page and the membership stay.
func TestMemberRemovalKeepsPagesWithoutTheTransferRecord(t *testing.T) {
	r := wmRemoveMemberSetup(t)
	wmSeedCrew(t, r.db, r.wsID, "crewA", "Crew A", "crew-a")
	wmSeedCrewMember(t, r.db, "crewA", r.memberUser)
	wmSeedPage(t, r.db, r.wsID, "page1", "flotila", "Flotila", r.memberUser, "")
	mustExec(t, r.db, `CREATE TRIGGER deny_transfer_record BEFORE INSERT ON journal_entries WHEN NEW.entry_type='page.owner_transferred' BEGIN SELECT RAISE(ABORT,'journal unavailable'); END`)
	if w := r.removeReq(t); w.Code != 500 {
		t.Fatalf("removal without its record: %d %s", w.Code, w.Body)
	}
	if n := pageAuthorityCount(t, r.db, `SELECT COUNT(*) FROM pages p JOIN workspace_members m ON m.user_id=p.owner_user_id WHERE p.id='page1' AND m.id=?`, r.memberID); n != 1 {
		t.Error("the page or the membership changed without a record")
	}
	if r.spy.firstOfType(entryPageOwnerTransferred) != nil {
		t.Error("a transfer that did not happen was announced")
	}
}
