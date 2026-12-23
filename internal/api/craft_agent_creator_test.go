package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Removing the grant of the agent that made the document does not stop it in
// the chat where it made it, so the owner's grants answer names that agent.
func TestCraftAgentGrantsNameTheCreatorToTheOwner(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	page := r.create(t, "word", "Zahrada", "", "one").PageID
	owner := r.a.HumanUserID
	creator := func(w *httptest.ResponseRecorder) *pageCreatorAgent {
		t.Helper()
		var out pageGrantsWire
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("grants: %d %s", w.Code, w.Body)
		}
		return out.CreatorAgent
	}
	list := func(user string) *httptest.ResponseRecorder {
		req := pagesRequest(t, "GET", "/", r.a.WorkspaceID, user, "OWNER", "")
		req = req.WithContext(context.WithValue(req.Context(), ctxAuthKind, AuthKindSession))
		req.SetPathValue("slug", "@"+page)
		w := httptest.NewRecorder()
		r.f.pages.ListGrants(w, req)
		return w
	}
	r.share(t, page, r.a.AgentID, "read")
	got := creator(r.grant(t, owner, AuthKindSession, page, "agent", r.a.AgentID, ""))
	if got == nil || *got != (pageCreatorAgent{AgentID: r.a.AgentID, ChatID: r.a.ChatID, EditsOn: true}) {
		t.Fatalf("after removing its grant: %+v", got)
	}
	mustExec(t, r.db, `UPDATE craft_agent_created_documents SET edits_off_at='2026-12-23T00:00:00Z' WHERE page_id=?`, page)
	if got := creator(list(owner)); got == nil || got.EditsOn {
		t.Fatalf("with its edits off: %+v", got)
	}
	mustExec(t, r.db, `UPDATE craft_agent_created_documents SET edits_off_at=NULL WHERE page_id=?`, page)

	// A workspace owner who reads the same list learns neither agent nor chat.
	pagesSeedUser(t, r.f.pages, r.a.WorkspaceID, "ws-owner", "ws-owner@example.com", "OWNER")
	mustExec(t, r.db, `UPDATE pages SET private_audience=0 WHERE id=?`, page)
	if got := creator(list("ws-owner")); got != nil {
		t.Fatalf("somebody else was told: %+v", got)
	}
	for name, change := range map[string][2]string{
		"group chat": {`UPDATE chats SET visibility='group' WHERE id=?`, `UPDATE chats SET visibility='private' WHERE id=?`},
		"gone agent": {`UPDATE agents SET expired_at='2026-12-01T00:00:00Z' WHERE id=(SELECT agent_id FROM chats WHERE id=?)`, `UPDATE agents SET expired_at=NULL WHERE id=(SELECT agent_id FROM chats WHERE id=?)`},
	} {
		mustExec(t, r.db, change[0], r.a.ChatID)
		if got := creator(list(owner)); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
		mustExec(t, r.db, change[1], r.a.ChatID)
	}
	if creator(list(owner)) == nil {
		t.Fatal("not named at the end, so the cases above prove nothing")
	}
}
