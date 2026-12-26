package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The web app decides from the page's detail whether to offer Share for a
// version already marked as shared, so the detail itself must say that the
// page is private: new, after sharing and after a return to private.
func TestPageDetailSaysWhetherThePageIsPrivate(t *testing.T) {
	h, ws, owner, call := artifactProjectFixture(t)
	if w := call(owner, "POST", "artifacts", `{"slug":"three-screens","name":"Three screens",`+strings.TrimPrefix(artifactProjectBody(0, "Version one"), "{")); w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	var page string
	if err := h.db.QueryRow(`SELECT id FROM pages WHERE slug='three-screens'`).Scan(&page); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, h.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, ws, owner)
	pagesSeedUser(t, h, ws, "detail-admin", "detail-admin@example.test", "ADMIN")
	pagesSeedUser(t, h, ws, "detail-reader", "detail-reader@example.test", "MEMBER")
	tokens := map[string]string{owner: "crewship_cli_artifact-project-owner"}
	as := func(user, role, method, path, body string, serve func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
		if tokens[user] == "" {
			tokens[user] = mintTokenFor(t, h.db, user, "detail-private-"+user)
		}
		req := httptest.NewRequest(method, "/api/v1/pages/three-screens"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokens[user])
		ctx := withWorkspace(withUser(req.Context(), &AuthUser{ID: user}), ws, role)
		req = req.WithContext(context.WithValue(ctx, ctxAuthKind, AuthKindCLIToken))
		req.SetPathValue("slug", "three-screens")
		w := httptest.NewRecorder()
		serve(w, req)
		return w
	}
	says := func(when string, w *httptest.ResponseRecorder, want bool) {
		t.Helper()
		var body map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: %d %s", when, w.Code, w.Body)
		}
		if got, ok := body["private_audience"].(bool); !ok || got != want {
			t.Errorf("%s: private_audience = %v, want %v", when, body["private_audience"], want)
		}
	}
	detail := func(when string, want bool) {
		t.Helper()
		says(when+", owner", as(owner, "MEMBER", "GET", "", "", h.Get), want)
		says(when+", administrator", as("detail-admin", "ADMIN", "GET", "", "", h.Get), want)
	}
	refused := func(when string) {
		t.Helper()
		if w := as("detail-reader", "MEMBER", "GET", "", "", h.Get); w.Code != 404 || strings.Contains(w.Body.String(), "private_audience") {
			t.Errorf("%s, somebody without access: %d %s", when, w.Code, w.Body)
		}
	}
	share := func() {
		t.Helper()
		if w := call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1}`); w.Code != 200 {
			t.Fatalf("share %d %s", w.Code, w.Body)
		}
	}

	detail("new", true)
	refused("new")

	share()
	execOrFatal(t, h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) VALUES(?,'user','detail-reader','read',?,datetime('now'))`, page, owner)
	detail("shared", false)
	says("shared, reader", as("detail-reader", "MEMBER", "GET", "", "", h.Get), false)

	var version int64
	if err := h.db.QueryRow(`SELECT pages_version FROM pages WHERE id=?`, page).Scan(&version); err != nil {
		t.Fatal(err)
	}
	var preview pageReturnPrivateWire
	w := as(owner, "MEMBER", "POST", "/return-private", fmt.Sprintf(`{"pages_version":%d,"dry_run":true}`, version), h.ReturnPageToPrivate)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &preview) != nil {
		t.Fatalf("preview %d %s", w.Code, w.Body)
	}
	if w = as(owner, "MEMBER", "POST", "/return-private", fmt.Sprintf(`{"pages_version":%d,"confirm":true,"review_token":%q}`, version, preview.ReviewToken), h.ReturnPageToPrivate); w.Code != 200 {
		t.Fatalf("return %d %s", w.Code, w.Body)
	}
	detail("returned to private", true)
	refused("returned to private")
	// The version is still marked as shared, which is why the client asks.
	var body struct {
		Shared int `json:"artifact_shared_version"`
	}
	if w = as(owner, "MEMBER", "GET", "", "", h.Get); json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Shared != 1 {
		t.Errorf("shared version after the return: %s", w.Body)
	}
	// An update answers with the same document.
	says("changed while private", as(owner, "MEMBER", "PATCH", "", `{"icon":"rocket"}`, h.Update), true)

	share()
	detail("shared again", false)
}
