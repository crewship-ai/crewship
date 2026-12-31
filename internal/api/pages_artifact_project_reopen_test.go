package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// A successful publish receipt alone does not prove a new reader sees the edit.
func TestArtifactProjectCreatePublishReopenContent(t *testing.T) {
	h, ws, owner, call := artifactProjectFixture(t)
	initial := strings.TrimPrefix(artifactProjectBody(0, "Original"), "{")
	created := call(owner, http.MethodPost, "artifacts", `{"slug":"three-screens","name":"Three screens",`+initial)
	var first, second artifactProjectMutationResponse
	if created.Code != http.StatusCreated || json.Unmarshal(created.Body.Bytes(), &first) != nil || first.PageID == "" || first.Version != 1 {
		t.Fatalf("create: HTTP %d, receipt %+v", created.Code, first)
	}
	update := artifactProjectBody(1, "Updated summary")
	saved := call(owner, http.MethodPost, "three-screens/artifact/versions", update)
	if saved.Code != http.StatusOK || json.Unmarshal(saved.Body.Bytes(), &second) != nil || second.PageID != first.PageID || second.Version != 2 {
		t.Fatalf("publish: HTTP %d, receipt %+v", saved.Code, second)
	}

	path := reviewDBPath(t, h.db)
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reader := NewPageHandler(reopened.DB, nil, newTestLogger())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/pages/three-screens/artifact", nil)
	req.SetPathValue("slug", "three-screens")
	req.Header.Set("Authorization", "Bearer "+mintTokenFor(t, reopened.DB, owner, "reopen-project"))
	ctx := withWorkspace(withUser(req.Context(), &AuthUser{ID: owner}), ws, "OWNER")
	out := httptest.NewRecorder()
	reader.GetArtifactProject(out, req.WithContext(context.WithValue(ctx, ctxAuthKind, AuthKindCLIToken)))

	var got struct {
		PageID   string `json:"page_id"`
		Latest   int64  `json:"latest_version"`
		Manifest struct {
			Version    int64                 `json:"version"`
			EntryPoint string                `json:"entrypoint"`
			Files      []artifactProjectFile `json:"files"`
		} `json:"manifest"`
	}
	if out.Code != http.StatusOK {
		t.Fatalf("reopen: HTTP %d", out.Code)
	}
	if err := json.Unmarshal(out.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.PageID != first.PageID || got.Latest != 2 || got.Manifest.Version != 2 || got.Manifest.EntryPoint != "index.html" {
		t.Fatalf("wrong project or version after reopen: %+v", got)
	}
	var want artifactProjectPublish
	if err := json.Unmarshal([]byte(update), &want); err != nil {
		t.Fatal(err)
	}
	files := make(map[string]artifactProjectFile)
	for _, file := range want.Files {
		files[file.Path] = file
	}
	for _, file := range got.Manifest.Files {
		if expected, ok := files[file.Path]; !ok || file != expected {
			t.Fatalf("unexpected or changed file %q", file.Path)
		}
		delete(files, file.Path)
	}
	if len(files) != 0 {
		t.Fatalf("missing %d files after reopen", len(files))
	}
}
