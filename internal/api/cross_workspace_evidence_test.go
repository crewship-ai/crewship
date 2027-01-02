package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A chat of another workspace answers like one that does not exist, whether it
// is asked for from the own workspace or from the other one.
func TestDocumentAccessOfAnotherWorkspacesChat(t *testing.T) {
	x, router, req := documentAccessFixture(t)
	db := x.f.rig.db
	mustExec(t, db, `INSERT INTO users(id,email) VALUES('person-b','person-b@example.test')`)
	mustExec(t, db, `INSERT INTO workspaces(id,name,slug) VALUES('ws-other','Other','other')`)
	mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-other','ws-other','person-b','OWNER')`)
	seedCrewRow(t, db, "crew-other", "ws-other", "Other", "other")
	seedAgentRow(t, db, "agent-other", "ws-other", "crew-other", "Other", "other", "AGENT")
	mustExec(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('chat-other','ws-other','agent-other','person-b','workspace')`)
	ask := func(chat, workspace string) *httptest.ResponseRecorder {
		r := req.Clone(context.WithValue(req.Context(), ctxWorkspaceID, workspace))
		r.SetPathValue("chatId", chat)
		return documentAccessCall(router, r)
	}
	own := x.f.a.WorkspaceID
	if rr := ask(x.f.a.ChatID, own); rr.Code != http.StatusOK {
		t.Fatalf("own chat: %d %s", rr.Code, rr.Body)
	}
	unknown, other := ask("no-such-chat", own), ask("chat-other", own)
	if unknown.Code != http.StatusNotFound || other.Code != unknown.Code || other.Body.String() != unknown.Body.String() {
		t.Errorf("another workspace's chat: %d %s, an unknown one: %d %s", other.Code, other.Body, unknown.Code, unknown.Body)
	}
	if rr := ask("chat-other", "ws-other"); rr.Code != http.StatusForbidden && rr.Code != http.StatusNotFound {
		t.Errorf("from the other workspace: %d %s", rr.Code, rr.Body)
	}
}

// Pictures of people are the one thing here that is open on purpose, see
// docs/api-reference/auth.mdx. This fails when that changes, so that the
// decision about the route is made again.
func TestPictureOfAPersonIsOpenToOtherWorkspaces(t *testing.T) {
	h, userID, _ := newAvatarHandler(t)
	up := httptest.NewRecorder()
	h.UploadAvatar(up, avatarUploadReq(t, userID, "file", realPNG(t, 24, 24)))
	if up.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", up.Code, up.Body)
	}
	mustExec(t, h.db, `INSERT INTO users(id,email) VALUES('person-b','person-b@example.test')`)
	req := httptest.NewRequest("GET", "/x", nil)
	req.SetPathValue("id", userID)
	rr := httptest.NewRecorder()
	h.ServeAvatar(rr, req.WithContext(context.WithValue(req.Context(), ctxUser, &AuthUser{ID: "person-b"})))
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "image/png" {
		t.Errorf("a person of another workspace: %d %s", rr.Code, rr.Header().Get("Content-Type"))
	}
}
