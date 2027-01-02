package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestWorkspacePagesTheme(t *testing.T) {
	db := setupTestDB(t)
	h := &WorkspaceHandler{db: db, logger: slog.Default()}
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	patch := func(role, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("PATCH", "/api/v1/workspaces/"+ws, strings.NewReader(body))
		ctx := context.WithValue(r.Context(), ctxWorkspaceID, ws)
		ctx = context.WithValue(ctx, ctxUser, &AuthUser{ID: user})
		ctx = context.WithValue(ctx, ctxRole, role)
		w := httptest.NewRecorder()
		h.Update(w, r.WithContext(ctx))
		return w
	}
	for _, role := range []string{"MEMBER", "VIEWER", "MANAGER"} {
		if w := patch(role, `{"pages_theme":{"accent":"#123abc"}}`); w.Code != 403 {
			t.Fatalf("%s wrote theme: %d", role, w.Code)
		}
	}
	for _, value := range []string{`null`, `[]`, `{"accent":"red"}`, `{"accent":"url(https://example.com)"}`, `{"accent":"#abcdef;display:none"}`, `{"secret":"#abcdef"}`, `{"accent":17}`} {
		if w := patch("OWNER", `{"pages_theme":`+value+`}`); w.Code != 400 {
			t.Fatalf("invalid %s accepted: %d", value, w.Code)
		}
	}
	w := patch("OWNER", `{"pages_theme":{"accent":"#123abc","text":"#ffffff"}}`)
	if w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	var result workspaceResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !strings.Contains(string(result.PagesTheme), "#123abc") {
		t.Fatalf("theme missing in response: %s %v", w.Body, err)
	}
	// An unrelated update must preserve the palette, and list must expose it to members.
	if w := patch("ADMIN", `{"name":"New workspace name"}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	req := httptest.NewRequest("GET", "/api/v1/workspaces", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxUser, &AuthUser{ID: user}))
	list := httptest.NewRecorder()
	h.List(list, req)
	if list.Code != 200 || !strings.Contains(list.Body.String(), "#123abc") {
		t.Fatalf("palette not persisted/listed: %s", list.Body)
	}
	var audit int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE workspace_id=? AND action='workspace.update' AND metadata LIKE '%pages_theme%'`, ws).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	if audit != 1 {
		t.Fatalf("theme audit count %d", audit)
	}
	if w := patch("OWNER", `{"pages_theme":{}}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	var raw string
	if err := db.QueryRow("SELECT pages_theme FROM workspaces WHERE id=?", ws).Scan(&raw); err != nil || raw != "{}" {
		t.Fatalf("reset: %s %v", raw, err)
	}
}

// pages_theme_changes sets the colours it names and keeps the rest;
// pages_theme goes on replacing the whole object, as the CLI relies on.
func TestWorkspacePagesThemeChanges(t *testing.T) {
	db := setupTestDB(t)
	h := &WorkspaceHandler{db: db, logger: slog.Default()}
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	patch := func(role, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("PATCH", "/api/v1/workspaces/"+ws, strings.NewReader(body))
		ctx := context.WithValue(r.Context(), ctxWorkspaceID, ws)
		ctx = context.WithValue(ctx, ctxUser, &AuthUser{ID: user})
		ctx = context.WithValue(ctx, ctxRole, role)
		w := httptest.NewRecorder()
		h.Update(w, r.WithContext(ctx))
		return w
	}
	expect := func(want string) {
		t.Helper()
		var raw string
		if err := db.QueryRow("SELECT pages_theme FROM workspaces WHERE id=?", ws).Scan(&raw); err != nil || raw != want {
			t.Fatalf("stored %s (%v), want %s", raw, err, want)
		}
	}

	for _, role := range []string{"MEMBER", "VIEWER", "MANAGER"} {
		if w := patch(role, `{"pages_theme_changes":{"accent":"#123abc"}}`); w.Code != 403 {
			t.Fatalf("%s wrote a colour: %d", role, w.Code)
		}
	}
	for _, body := range []string{
		`{"pages_theme_changes":null}`, `{"pages_theme_changes":{}}`, `{"pages_theme_changes":[]}`,
		`{"pages_theme_changes":{"accent":"red"}}`, `{"pages_theme_changes":{"secret":"#abcdef"}}`,
		`{"pages_theme":{},"pages_theme_changes":{"accent":"#123abc"}}`,
	} {
		if w := patch("OWNER", body); w.Code != 400 {
			t.Fatalf("%s: %d", body, w.Code)
		}
	}

	if w := patch("OWNER", `{"pages_theme":{"accent":"#111111","text":"#222222"}}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	w := patch("ADMIN", `{"pages_theme_changes":{"text":"#333333"}}`)
	var result workspaceResponse
	if err := json.Unmarshal(w.Body.Bytes(), &result); w.Code != 200 || err != nil || string(result.PagesTheme) != `{"accent":"#111111","text":"#333333"}` {
		t.Fatalf("one colour: %d %s %v", w.Code, w.Body, err)
	}
	expect(`{"accent":"#111111","text":"#333333"}`)
	var audits int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE workspace_id=? AND action='workspace.update' AND metadata LIKE '%"pages_theme"%'`, ws).Scan(&audits); err != nil || audits != 2 {
		t.Fatalf("audits %d %v", audits, err)
	}

	// Different colours changed at the same moment both stay.
	var wg sync.WaitGroup
	for _, key := range []string{"background", "surface", "muted", "border"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := patch("OWNER", `{"pages_theme_changes":{"`+key+`":"#444444"}}`); w.Code != 200 {
				t.Errorf("%s: %d %s", key, w.Code, w.Body)
			}
		}()
	}
	wg.Wait()
	expect(`{"accent":"#111111","background":"#444444","border":"#444444","muted":"#444444","surface":"#444444","text":"#333333"}`)

	if w := patch("OWNER", `{"pages_theme":{"accent":"#555555"}}`); w.Code != 200 {
		t.Fatal(w.Body)
	}
	expect(`{"accent":"#555555"}`)
}
