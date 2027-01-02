package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/keeper"
)

// A command that the Keeper leaves to a person puts a card in the Inbox of those
// who may decide. The card repeats neither the command nor the reason, others do
// not learn that it exists, and it goes away with the decision.
func TestEscalatedCommandAsksAPersonInTheInbox(t *testing.T) {
	for _, decision := range []string{"ALLOW", "DENY"} {
		t.Run(decision, func(t *testing.T) {
			db := setupTestDB(t)
			ws, crew, agent, cred := seedL4Fixture(t, db)
			ran := false
			h, _ := newL4Handler(t, db, nil, &spyContainerExec{mockContainerExec: &mockContainerExec{output: "ok"}, execCalled: &ran})

			const command = "deploy --token MARK-in-command"
			asked, _ := escalateL4Execute(t, h, ws, crew, agent, cred, command)
			if asked.Decision != keeper.DecisionEscalate || ran {
				t.Fatalf("decision %s, command ran: %v", asked.Decision, ran)
			}

			var title, body, role, state, payload string
			var blocking bool
			if err := db.QueryRow(`SELECT title,COALESCE(body_md,''),target_role,state,payload_json,blocking FROM inbox_items WHERE workspace_id=? AND source_id=?`, ws, asked.RequestID).
				Scan(&title, &body, &role, &state, &payload, &blocking); err != nil {
				t.Fatalf("nobody is asked: %v", err)
			}
			if role != "ADMIN" || !blocking || state != "unread" {
				t.Errorf("role %s, blocking %v, state %s", role, blocking, state)
			}
			for _, private := range []string{"MARK", "deploy", "rotate the production", "task context matches"} {
				if strings.Contains(title+body+payload, private) {
					t.Errorf("the card stores %q: %s %s %s", private, title, body, payload)
				}
			}

			inboxOf := func(role, user string) string {
				rec := httptest.NewRecorder()
				NewInboxHandler(db, newTestLogger(), nil).List(rec, withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/inbox?state=unread", nil), user, ws, role))
				if rec.Code != http.StatusOK {
					t.Fatalf("inbox of %s: %d %s", role, rec.Code, rec.Body)
				}
				return rec.Body.String()
			}
			for _, role := range []string{"OWNER", "ADMIN"} {
				if got := inboxOf(role, "user-approver"); !strings.Contains(got, "L4Bot wants to run a command with PROD_DB_ADMIN") {
					t.Errorf("%s cannot see who asks for what: %s", role, got)
				}
			}
			for _, role := range []string{"MANAGER", "MEMBER", "VIEWER"} {
				if got := inboxOf(role, "somebody"); strings.Contains(got, "PROD_DB_ADMIN") || strings.Contains(got, asked.RequestID) {
					t.Errorf("%s reads the card: %s", role, got)
				}
			}

			if rec := resolveDecision(t, h, ws, asked.RequestID, decision, "user-approver"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), keeperCommandHidden) || strings.Contains(rec.Body.String(), "MARK") {
				t.Fatalf("decide: %d %s", rec.Code, rec.Body)
			}
			if got := inboxOf("OWNER", "user-approver"); strings.Contains(got, asked.RequestID) {
				t.Errorf("the decided card is still there: %s", got)
			}
			var kind string
			if err := db.QueryRow(`SELECT request_type FROM keeper_request_events WHERE request_id=? ORDER BY seq DESC LIMIT 1`, asked.RequestID).Scan(&kind); err != nil || kind != "execute" {
				t.Errorf("the history of the decision names %q: %v", kind, err)
			}
		})
	}
}
