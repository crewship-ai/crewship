package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/keeper"
)

func decideFourEyesFixture(h *QueryHandler, user, workspace, role, action string) *httptest.ResponseRecorder {
	req := withWorkspaceUser(httptest.NewRequest("PATCH", "/api/v1/escalations/"+inboxFourEyesEscID+"/resolve",
		strings.NewReader(`{"action":"`+action+`"}`)), user, workspace, role)
	req.SetPathValue("escalationId", inboxFourEyesEscID)
	rr := httptest.NewRecorder()
	h.ResolveEscalation(rr, req)
	return rr
}

// A request nobody may approve still needs a way out: anybody who may decide it
// can reject it, whoever owns the agent and also when nobody is recorded.
func TestCredentialRequest_RejectNeedsNoSecondApprover(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owned bool
	}{{"the agent has no recorded owner", false}, {"the agent's own owner", true}} {
		t.Run(tc.name, func(t *testing.T) {
			_, h, user, workspace := seedInboxFourEyesFixture(t, "CREDENTIAL", keeper.SecurityLevelL4, "", false, tc.owned)
			if rr := decideFourEyesFixture(h, user, workspace, "MEMBER", "reject"); rr.Code != http.StatusForbidden {
				t.Fatalf("a member rejected the request: %d %s", rr.Code, rr.Body)
			}
			if rr := decideFourEyesFixture(h, user, workspace, "OWNER", "reject"); rr.Code != http.StatusOK {
				t.Fatalf("reject = %d %s, want 200", rr.Code, rr.Body)
			}
			var status, action, credential string
			var deleted bool
			if err := h.db.QueryRow(`SELECT e.status, e.action, c.status, c.deleted_at IS NOT NULL
				FROM escalations e JOIN credentials c ON c.id = e.credential_id WHERE e.id = ?`, inboxFourEyesEscID).
				Scan(&status, &action, &credential, &deleted); err != nil {
				t.Fatal(err)
			}
			if status != "RESOLVED" || action != "reject" || credential != "REJECTED" || !deleted {
				t.Fatalf("request %s/%s, credential %s deleted=%v", status, action, credential, deleted)
			}
			var grants int
			if err := h.db.QueryRow(`SELECT COUNT(*) FROM agent_credentials WHERE credential_id = ?`, inboxFourEyesCredID).Scan(&grants); err != nil || grants != 0 {
				t.Fatalf("grants after a rejection = %d, %v", grants, err)
			}
		})
	}
}
