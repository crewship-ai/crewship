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

// A chat card, the viewer and the Page take both what is marked as shared and
// whether the Page is private from one answer, so that answer must follow each
// change: private, shared, returned to private and shared again.
func TestProjectAndDesignReadsSayWhetherThePageIsPrivate(t *testing.T) {
	type answer struct {
		Shared  int   `json:"shared_version"`
		Private *bool `json:"private_audience"`
	}
	check := func(t *testing.T, when string, w *httptest.ResponseRecorder, shared int, private bool) {
		t.Helper()
		var got answer
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatalf("%s: %d %s", when, w.Code, w.Body)
		}
		if got.Private == nil || *got.Private != private || got.Shared != shared {
			t.Errorf("%s: %s, want shared_version %d and private_audience %v", when, w.Body, shared, private)
		}
	}
	giveBack := func(t *testing.T, h *PageHandler, ws, owner, slug string) {
		t.Helper()
		execOrFatal(t, h.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, ws, owner)
		// The fixture already minted the owner's token under its fixed ID.
		token := "crewship_cli_give-back-" + slug
		execOrFatal(t, h.db, `INSERT INTO cli_tokens (id, user_id, name, token_hash, created_at) VALUES (?, ?, 't', ?, datetime('now'))`, "clt-give-back-"+slug, owner, sha256Hex(token))
		send := func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest("POST", "/api/v1/pages/"+slug+"/return-private", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			ctx := withWorkspace(withUser(req.Context(), &AuthUser{ID: owner}), ws, "MEMBER")
			req = req.WithContext(context.WithValue(ctx, ctxAuthKind, AuthKindCLIToken))
			req.SetPathValue("slug", slug)
			w := httptest.NewRecorder()
			h.ReturnPageToPrivate(w, req)
			return w
		}
		var version int64
		if err := h.db.QueryRow(`SELECT pages_version FROM pages WHERE slug=? AND workspace_id=?`, slug, ws).Scan(&version); err != nil {
			t.Fatal(err)
		}
		var preview pageReturnPrivateWire
		if w := send(fmt.Sprintf(`{"pages_version":%d,"dry_run":true}`, version)); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &preview) != nil {
			t.Fatalf("preview %d %s", w.Code, w.Body)
		}
		if w := send(fmt.Sprintf(`{"pages_version":%d,"confirm":true,"review_token":%q}`, version, preview.ReviewToken)); w.Code != 200 {
			t.Fatalf("return %d %s", w.Code, w.Body)
		}
	}

	t.Run("project", func(t *testing.T) {
		h, ws, owner, call := artifactProjectFixture(t)
		if w := call(owner, "POST", "artifacts", `{"slug":"three-screens","name":"Three screens",`+strings.TrimPrefix(artifactProjectBody(0, "Version one"), "{")); w.Code != 201 {
			t.Fatalf("create %d %s", w.Code, w.Body)
		}
		read := func(when string, shared int, private bool) {
			t.Helper()
			check(t, when, call(owner, "GET", "three-screens/artifact", ""), shared, private)
		}
		share := func() {
			t.Helper()
			if w := call(owner, "POST", "three-screens/artifact/share", `{"base_version":1,"version":1}`); w.Code != 200 {
				t.Fatalf("share %d %s", w.Code, w.Body)
			}
		}
		read("new", 0, true)
		share()
		read("shared", 1, false)
		giveBack(t, h, ws, owner, "three-screens")
		read("returned to private", 1, true)
		share()
		read("shared again", 1, false)
	})

	t.Run("design", func(t *testing.T) {
		h, ws, owner, call := designFixture(t)
		// A design starts open to its workspace, and the app does not return one
		// to private yet. A row that is private must still be answered as such.
		setPrivate := func(private int) {
			t.Helper()
			execOrFatal(t, h.db, `UPDATE pages SET private_audience=? WHERE slug='board' AND workspace_id=?`, private, ws)
		}
		if w := call(owner, "create", `{"slug":"board","name":"Board"}`); w.Code != 201 {
			t.Fatalf("create %d %s", w.Code, w.Body)
		}
		read := func(when string, shared int, private bool) {
			t.Helper()
			check(t, when+", design", call(owner, "get", ""), shared, private)
			check(t, when+", versions", call(owner, "versions", ""), shared, private)
		}
		share := func() {
			t.Helper()
			if w := call(owner, "share", `{"version":1}`); w.Code != 200 {
				t.Fatalf("share %d %s", w.Code, w.Body)
			}
		}
		read("new", 0, false)
		setPrivate(1)
		read("private", 0, true)
		setPrivate(0)
		share()
		read("shared", 1, false)
		setPrivate(1)
		read("private again", 1, true)
		setPrivate(0)
		read("open again", 1, false)
	})
}
