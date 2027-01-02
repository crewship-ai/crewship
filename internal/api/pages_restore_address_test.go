package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/pagebuild"
	"github.com/crewship-ai/crewship/internal/pages"
)

func TestRestoredPageAtNewAddress(t *testing.T) {
	h, _, _, ws, user := newPagesFixture(t)
	dir := storageDir(t)
	h.SetProjectStore(&pages.ProjectStore{Directory: dir})
	h.SetBuildWorker(&testPageBuilder{}, &pagebuild.Store{Directory: filepath.Join(dir, "artifacts")})
	h.pageRuntimeOrigin = "https://pages.example.net"
	h.pageStudioOrigin = "https://studio.example.com"
	original := strings.Repeat("x", 64)
	pagesCreate(t, h, ws, user, original)
	if w := projectPut(t, h, ws, user, "OWNER", original, 0, projectTestSource()); w.Code != 200 {
		t.Fatal(w.Body.String())
	}

	call := func(method, slug, body string, handler http.HandlerFunc, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := pagesRequest(t, method, "/", ws, user, "OWNER", body)
		r.SetPathValue("slug", slug)
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d: %s", method, slug, w.Code, want, w.Body.String())
		}
		return w
	}
	build := func(slug string, revision int) string {
		t.Helper()
		w := call("POST", slug, fmt.Sprintf(`{"expected_revision":%d}`, revision), h.BuildProject, 202)
		var job pageBuildRecord
		if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		if !waitForBackgroundWork(5e9) {
			t.Fatal("build did not finish")
		}
		return job.ID
	}
	old := build(original, 1)

	// Both the old address and its first replacement will be in use.
	actor := backup.Actor{UserID: user, Email: "test@example.com", Role: "OWNER"}
	recipients, identities := restoreFixtureKeys(t)
	bundle, err := backup.CreateBackup(t.Context(), h.db, backup.CreateOptions{
		Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(),
		Actor: actor, Recipients: recipients, PageProjectsPath: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("DELETE FROM pages WHERE slug=?", original); err != nil {
		t.Fatal(err)
	}
	pagesCreate(t, h, ws, user, original)
	pagesCreate(t, h, ws, user, strings.Repeat("x", 55)+"-restored")
	restored, err := restoreConfirmed(t.Context(), h.db, backup.RestoreOptions{
		Path: bundle.Path, Actor: actor, Identities: identities, PageProjectsPath: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.ArtifactsRenamed) != 1 {
		t.Fatal(restored.ArtifactsRenamed)
	}
	slug := restored.ArtifactsRenamed[0]
	if want := strings.Repeat("x", 53) + "-restored-2"; slug != want {
		t.Fatalf("restored address %q, want %q", slug, want)
	}
	call("PATCH", slug, `{"name":"Edited after restore"}`, h.Update, 200)
	call("POST", slug, `{"to":1}`, h.Rollback, 200)

	// An archived build still belongs to the old address. Publish a new revision.
	zero := int64(0)
	publish := func(id string, rev int64) *httptest.ResponseRecorder {
		return publishCall(t, h, ws, user, "OWNER", slug, pageProjectPublishRequest{
			BuildID: id, ExpectedRevision: rev, ExpectedPublication: &zero, ReviewedCode: true,
		})
	}
	if w := publish(old, 1); w.Code != 409 || !strings.Contains(w.Body.String(), "different Page identity") {
		t.Fatalf("old build: %d %s", w.Code, w.Body.String())
	}
	var raw string
	if err := h.db.QueryRow(`SELECT d.spec_json FROM page_project_drafts d JOIN pages p ON p.id=d.page_id WHERE p.workspace_id=? AND p.slug=?`, ws, slug).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var doc pages.Document
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Metadata.Slug != original {
		t.Fatal("restore changed the saved definition")
	}
	doc.Metadata.Slug = slug
	body, err := json.Marshal(map[string]any{"expected_revision": 1, "project": projectTestSource(), "definition": doc})
	if err != nil {
		t.Fatal(err)
	}
	call("PUT", slug, string(body), h.PutProject, 200)
	if w := publish(build(slug, 2), 2); w.Code != 200 {
		t.Fatalf("new build: %d %s", w.Code, w.Body.String())
	}
}
