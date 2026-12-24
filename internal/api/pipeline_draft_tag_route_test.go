package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// Discarding a routine draft takes the create role in its workspace and the
// revision the caller saw.
func TestDeletePipelineDraftRoute(t *testing.T) {
	f := newInstanceFixture(t) // boss: OWNER of ws-old; carol: OWNER of ws-new
	carol := mintTokenFor(t, f.db, "carol", "draftroutecarol000000000000")
	seedInstanceUser(t, f.db, "mem", "mem@ex.com", "ws-old", "MEMBER")
	seedInstanceUser(t, f.db, "man", "man@ex.com", "ws-old", "MANAGER")
	member := mintTokenFor(t, f.db, "mem", "draftroutemember00000000000")
	manager := mintTokenFor(t, f.db, "man", "draftroutemanager0000000000")

	saved := f.do(f.boss, http.MethodPost, "/api/v1/workspaces/ws-old/pipelines/drafts",
		`{"slug":"report","document":{"slug":"report","name":"Report","definition":{"name":"report","steps":[]}}}`)
	wantCode(t, saved, http.StatusOK, "save draft")
	var d struct {
		ID       string `json:"id"`
		Revision int    `json:"revision"`
	}
	if err := json.Unmarshal(saved.Body.Bytes(), &d); err != nil || d.ID == "" {
		t.Fatalf("draft: %v %s", err, saved.Body)
	}
	drafts := func() (n int) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM pipeline_drafts WHERE id=?`, d.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	path := func(ws string) string { return "/api/v1/workspaces/" + ws + "/pipelines/report/draft" }
	body := func(revision int) string { return fmt.Sprintf(`{"id":%q,"revision":%d}`, d.ID, revision) }

	wantCode(t, f.do(member, http.MethodDelete, path("ws-old"), body(d.Revision)), http.StatusForbidden, "discard as MEMBER")
	wantCode(t, f.do(carol, http.MethodDelete, path("ws-old"), body(d.Revision)), http.StatusForbidden, "discard as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodDelete, path("ws-new"), body(d.Revision)), http.StatusConflict, "discard through another workspace")
	wantCode(t, f.do(manager, http.MethodDelete, path("ws-old"), body(d.Revision+1)), http.StatusConflict, "discard another revision")
	if drafts() != 1 {
		t.Fatal("a refused request discarded the draft")
	}
	wantCode(t, f.do(manager, http.MethodDelete, path("ws-old"), body(d.Revision)), http.StatusNoContent, "discard")
	if drafts() != 0 {
		t.Fatal("the draft is still there")
	}
}

// Removing a tag takes the create role in the routine's workspace and leaves
// its other tags alone.
func TestRemovePipelineTagRoute(t *testing.T) {
	f := newInstanceFixture(t)
	carol := mintTokenFor(t, f.db, "carol", "tagroutecarol00000000000000")
	seedInstanceUser(t, f.db, "mem", "mem@ex.com", "ws-old", "MEMBER")
	seedInstanceUser(t, f.db, "man", "man@ex.com", "ws-old", "MANAGER")
	member := mintTokenFor(t, f.db, "mem", "tagroutemember0000000000000")
	manager := mintTokenFor(t, f.db, "man", "tagroutemanager000000000000")
	seedPipelineRow(t, f.db, "ws-old", "pl-report", "report")
	added := f.do(manager, http.MethodPut, "/api/v1/workspaces/ws-old/pipelines/report/tags", `{"tags":["finance","weekly"]}`)
	if added.Code != http.StatusOK && added.Code != http.StatusCreated {
		t.Fatalf("add tags: %d %s", added.Code, added.Body)
	}
	tags := func() (list string) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT COALESCE(group_concat(tag),'') FROM (SELECT tag FROM pipeline_tags WHERE pipeline_id='pl-report' ORDER BY tag)`).Scan(&list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	path := func(ws string) string { return "/api/v1/workspaces/" + ws + "/pipelines/report/tags/finance" }

	wantCode(t, f.do(member, http.MethodDelete, path("ws-old"), ""), http.StatusForbidden, "remove as MEMBER")
	wantCode(t, f.do(carol, http.MethodDelete, path("ws-old"), ""), http.StatusForbidden, "remove as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodDelete, path("ws-new"), ""), http.StatusNotFound, "remove through another workspace")
	if got := tags(); got != "finance,weekly" {
		t.Fatalf("tags after refusals = %q", got)
	}
	wantCode(t, f.do(manager, http.MethodDelete, path("ws-old"), ""), http.StatusOK, "remove")
	if got := tags(); got != "weekly" {
		t.Fatalf("tags after remove = %q", got)
	}
}
