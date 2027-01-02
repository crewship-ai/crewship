package api

import (
	"net/http"
	"sync/atomic"
	"testing"
)

// A link reads the conversation with the authority of whoever issued it, so it
// opens only while that person could open the conversation themselves.
func TestChatShareFollowsTheStandingOfItsIssuer(t *testing.T) {
	var upstream atomic.Int32
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstream.Add(1)
		_, _ = w.Write([]byte(`{"messages":[{"role":"user","content":"CHAT-CANARY-7731"}]}`))
	}))
	h, db, id, token := chatShareBoundaryFixture(t, sock)
	open := func(when string, want bool) {
		t.Helper()
		before := upstream.Load()
		rr := readSharedChatBoundary(h, id, token, "", "")
		if got := rr.Code == http.StatusOK; got != want || (upstream.Load() != before) != want {
			t.Errorf("%s: status %d, read upstream %v, want open %v", when, rr.Code, upstream.Load() != before, want)
		}
	}
	set := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	open("issuer in good standing", true)
	set(`UPDATE users SET suspended_at='2026-12-24T00:00:00Z' WHERE id='test-user-id'`)
	open("issuer suspended", false)
	set(`UPDATE users SET suspended_at=NULL WHERE id='test-user-id'`)
	open("suspension lifted", true)
	// The creator of the chat keeps the link as an ordinary member too.
	set(`UPDATE workspace_members SET role='MEMBER' WHERE user_id='test-user-id'`)
	open("issuer is an ordinary member", true)
	set(`UPDATE workspace_members SET access_mode='restricted' WHERE user_id='test-user-id'`)
	open("issuer became a guest", false)
	set(`UPDATE workspace_members SET access_mode='trusted' WHERE user_id='test-user-id'`)
	open("trusted again", true)
	set(`DELETE FROM workspace_members WHERE user_id='test-user-id'`)
	open("issuer left", false)
}
