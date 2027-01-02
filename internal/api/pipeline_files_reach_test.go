package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// The routine detail names the files a routine runs to everyone who may read
// the definition. What the crew's share says about them (whether they exist,
// size, time and the opening comment) follows the crew's files.
func TestRoutineDetailReadsTheCrewsFilesOnlyForItsPeople(t *testing.T) {
	h := newFileRouteHarness(t)
	reads := 0
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads++
		if strings.HasSuffix(r.URL.Path, "/files/download") {
			_, _ = w.Write([]byte("# Posts the ledger\nprint(1)\n"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": []map[string]any{{"path": "crews/" + h.crew + "/shared/scripts/x.py", "name": "x.py", "size": 4242}}})
	}))
	router, err := NewRouter(h.db, "test-secret-for-jwt-signing-32chars!!", newTestLogger(), WithSocketPath(sock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(router.Shutdown)
	execOrFatal(t, h.db, `INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash, created_at, updated_at, last_test_run_at, author_crew_id)
		VALUES ('pl-files', ?, 'files', 'files', '{"name":"files","steps":[{"id":"a","type":"script","script":{"path":"scripts/x.py"}}]}', 'hash', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', ?)`, h.ws, h.crew)
	detail := func(user string) (pipeline.FileRef, int) {
		t.Helper()
		before := reads
		req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+h.ws+"/pipelines/files", nil)
		req.Header.Set("Authorization", "Bearer "+h.tokenOf(user))
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		var body struct {
			Files []pipeline.FileRef `json:"files"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); rr.Code != http.StatusOK || err != nil || len(body.Files) != 1 || body.Files[0].Path != "scripts/x.py" {
			t.Fatalf("%s: %d %v %s", user, rr.Code, err, rr.Body.String())
		}
		return body.Files[0], reads - before
	}
	inside := func(user string) {
		t.Helper()
		if f, n := detail(user); !f.Present || f.SizeBytes == nil || f.Description != "Posts the ledger" || n != 2 {
			t.Errorf("%s in the crew: %+v (%d reads)", user, f, n)
		}
	}
	outside := func(user string) {
		t.Helper()
		if f, n := detail(user); f.Present || f.SizeBytes != nil || f.UpdatedAt != "" || f.Description != "" || f.Status != pipeline.FileStatusUnverified || n != 0 {
			t.Errorf("%s outside the crew: %+v (%d reads)", user, f, n)
		}
	}
	for _, user := range []string{h.owner, "u-member", "u-viewer"} {
		inside(user)
	}
	for _, user := range []string{"u-out", "u-vguest"} {
		outside(user)
	}
	execOrFatal(t, h.db, `DELETE FROM crew_members WHERE user_id = 'u-member'`)
	outside("u-member")

	// An author crew of another workspace, or none, is nobody's to read, not
	// even with a membership row or as OWNER.
	otherWS := "ws-other"
	execOrFatal(t, h.db, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'Other', 'other-files')`, otherWS)
	foreign := seedCrewRow(t, h.db, "crew-foreign", otherWS, "Foreign", "foreign")
	execOrFatal(t, h.db, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('cm-foreign', ?, 'u-viewer')`, foreign)
	for _, crew := range []any{foreign, nil} {
		execOrFatal(t, h.db, `UPDATE pipelines SET author_crew_id = ? WHERE id = 'pl-files'`, crew)
		for _, user := range []string{h.owner, "u-viewer", "u-out"} {
			outside(user)
		}
	}
	execOrFatal(t, h.db, `UPDATE pipelines SET author_crew_id = ? WHERE id = 'pl-files'`, h.crew)
	inside(h.owner)
	inside("u-viewer")

	execOrFatal(t, h.db, `ALTER TABLE crew_members RENAME TO crew_members_gone`)
	outside("u-viewer")
}
