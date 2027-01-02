package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// While Design is off for a workspace, a Design somebody already made can be
// read (document, versions, comments) by whoever could read it before, and no
// route changes anything. Through the real router, with the owner's full token.
func TestDesignOffReadsAndNeverWrites(t *testing.T) {
	f := newDesignAuthorityFixture(t)
	const node = `{"operations":[{"op":"upsert","node":{"id":"title","type":"text","x":0,"y":0,"width":200,"height":30,"text":"KEPT_DESIGN"}}]}`
	if w := f.call(t, f.owner, "apply", node); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	if w := f.call(t, f.owner, "comment", `{"version":2,"path":"design.json","selector":"title","quote":"KEPT_DESIGN","text":"KEPT_COMMENT"}`); w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	const reader = "design-off-reader"
	f.addUser(t, reader)
	if w := f.grant(t, reader, "read"); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	t.Setenv("CREWSHIP_ARTIFACTS_DESIGN_ENABLED", "false")

	router, err := NewRouter(f.h.db, "synthetic-design-read-only-secret-32-chars", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	do := func(user, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/v1/pages/"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+f.token(t, user))
		r.Header.Set("X-Workspace-ID", f.workspace)
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	type snapshot struct {
		Nodes      []json.RawMessage `json:"nodes"`
		CanEdit    bool              `json:"can_edit"`
		CanShare   bool              `json:"can_share"`
		CanComment bool              `json:"can_comment"`
		ReadOnly   bool              `json:"read_only"`
		Origin     any               `json:"origin"`
	}
	read := func(user string) (out snapshot) {
		t.Helper()
		w := do(user, http.MethodGet, "board/design", "")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("%s read: %d %s", user, w.Code, w.Body)
		}
		return out
	}

	// The owner keeps the latest version, unshared as it is, with every right off.
	if got := read(f.owner); len(got.Nodes) != 1 || !got.ReadOnly || got.CanEdit || got.CanShare || got.CanComment || got.Origin != nil {
		t.Fatalf("owner: %+v", got)
	}
	for path, want := range map[string]string{"board/design/versions": `"latest_version":2`, "board/design/comments": "KEPT_COMMENT", "board/design?version=2": "KEPT_DESIGN"} {
		if w := do(f.owner, http.MethodGet, path, ""); w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	// Turning Design off shows nobody more than before: nothing is shared with the reader.
	if w := do(reader, http.MethodGet, "board/design", ""); w.Code != 404 {
		t.Errorf("reader saw an unshared Design: %d %s", w.Code, w.Body)
	}

	state := func() [6]int {
		return [6]int{int(f.revision(t)), f.versions(t), f.count(t, `SELECT count(*) FROM pages`), f.count(t, `SELECT count(*) FROM artifact_project_comments`),
			f.count(t, `SELECT count(*) FROM artifact_project_origins`), f.count(t, `SELECT coalesce(sum(shared_version),0) FROM artifact_version_heads`)}
	}
	before := state()
	for _, write := range []struct{ method, path, body string }{
		{"POST", "design", `{"slug":"second","name":"Second"}`},
		{"POST", "board/design/operations", node},
		{"POST", "board/design/snapshots", `{}`},
		{"POST", "board/design/restore", `{"version":1}`},
		{"POST", "board/design/share", `{"version":2}`},
		{"POST", "board/design/comments", `{"version":2,"path":"design.json","selector":"title","quote":"KEPT_DESIGN","text":"late"}`},
		{"POST", "board/design/agent", `{"chat_id":"chat"}`},
		{"GET", "board/design/export", ""},
		{"GET", "board/design/ws", ""},
	} {
		if w := do(f.owner, write.method, write.path, write.body); w.Code != 404 {
			t.Errorf("%s %s with Design off: %d %s", write.method, write.path, w.Code, w.Body)
		}
	}
	if after := state(); after != before {
		t.Fatalf("a refused write changed something: %v then %v", before, after)
	}

	// Back on, the same document can be edited again.
	t.Setenv("CREWSHIP_ARTIFACTS_DESIGN_ENABLED", "true")
	if got := read(f.owner); !got.CanEdit || !got.CanShare || !got.CanComment || got.ReadOnly {
		t.Fatalf("Design on again: %+v", got)
	}
}
