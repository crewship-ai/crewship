package api

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// The shared version stops being readable for an editor with the change that
// moves or withdraws it, like for every other reader.
func TestArtifactEditorReadsTheSharedVersionOnlyWhileItIsShared(t *testing.T) {
	m := newRBACMatrix(t, true)
	paths := func(version int) []string {
		return []string{fmt.Sprintf("/api/v1/pages/matrix/artifact?version=%d", version), fmt.Sprintf("/api/v1/pages/matrix/artifact/data/sales?version=%d", version)}
	}
	read := func(version int, open bool, when string) {
		t.Helper()
		for i, path := range paths(version) {
			want := 200
			if !open {
				want = []int{404, 409}[i]
			}
			wantCode(t, m.do("editor", "GET", path, ""), want, when+" "+path)
		}
	}
	read(2, true, "shared")
	read(1, false, "older")
	// Reading it gives no right to write against it.
	wantCode(t, m.do("editor", "POST", "/api/v1/pages/matrix/artifact/data/sales", `{"base_version":2,"documents":[{"id":"late","ifVersion":0,"value":{}}]}`), 409, "write against the shared version")
	wantCode(t, m.do("editor", "POST", "/api/v1/pages/matrix/artifact/versions", rbacProjectBody(2, 7)), 409, "publish over the shared version")

	wantCode(t, m.do("author", "POST", "/api/v1/pages/matrix/artifact/share", `{"base_version":3,"version":1}`), 200, "share v1")
	read(1, true, "newly shared")
	read(2, false, "no longer shared")
	mustExec(t, m.f.db, `UPDATE artifact_version_heads SET shared_version=0 WHERE page_id=?`, m.page)
	read(1, false, "withdrawn")
	read(3, true, "latest")
}

// An agent run does not gain the shared version through its human's Edit.
func TestRunScope_EditDoesNotOpenTheSharedVersion(t *testing.T) {
	g := newRunScopeRig(t)
	page := g.create(t, g.f.rig.adminID, "OWNER", "scope-edit-shared")
	g.grant(t, page, "user", g.f.a.HumanUserID, "write")
	req := pagesRequest(t, "POST", "/api/v1/pages/scope-edit-shared/artifact/versions", g.f.a.WorkspaceID, g.f.rig.adminID, "OWNER", artifactProjectBody(1, "Newer"))
	req.SetPathValue("slug", "scope-edit-shared")
	req.Header.Set("Authorization", "Bearer "+g.tokens[g.f.rig.adminID])
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.router.pages.PublishArtifactProject(w, req.WithContext(context.WithValue(req.Context(), ctxAuthKind, AuthKindCLIToken)))
	wantCode(t, w, 200, "newer version")
	g.start(t, page)
	if w := g.tool("artifact_versions", "scope-edit-shared", `{"version":2}`); w.Code != 200 || !strings.Contains(w.Body.String(), "Newer") {
		t.Fatalf("latest through the run: %d %s", w.Code, w.Body)
	}
	if w := g.tool("artifact_versions", "scope-edit-shared", `{"version":1}`); w.Code != 404 {
		t.Fatalf("shared version through the run: %d, want 404; %s", w.Code, w.Body)
	}
	if w := g.tool("artifact_files_list", "scope-edit-shared", `{"version":1}`); w.Code == 200 {
		t.Fatalf("files of the shared version through the run: %s", w.Body)
	}
}
