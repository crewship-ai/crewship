package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// Someone with Read gets the whole file of a shared version of every file application, and nothing before
// a version is shared: the editor asks for Edit, the shared preview does not.
func TestCraftFileReaderGetsOnlyTheSharedVersion(t *testing.T) {
	for id, sample := range map[string]string{
		craftapps.PDF:  "form.pdf",
		craftapps.CAD:  "apartment.dxf",
		craftapps.Fig:  "glass-and-vectors.figcraft",
		craftapps.Deck: "blank.pptx",
	} {
		t.Run(id, func(t *testing.T) {
			raw, err := os.ReadFile("../../public/craft-samples/" + sample)
			if err != nil {
				t.Fatal(err)
			}
			g := newCrewDocRig(t)
			app, _ := craftapps.Lookup(id)
			kinds, bundle := craftNativeFileKinds(app), strings.Repeat("9", 64)
			g.d.mu.Lock()
			g.d.applications[id] = craftNativeApplication{EditorURL: "/_editor/b/" + bundle + "/index.html",
				Store: mooring.NativeStoreConfig{Application: id, Format: mooring.NativeFormatFile, FileKinds: kinds, Validate: mooring.ValidateNativeFile(kinds),
					EngineRevision: strings.Repeat("8", 40), EngineSHA256: strings.Repeat("7", 64), EditorBundle: bundle}}
			g.d.mu.Unlock()
			g.wordAttachment(t, "att-file", sample, raw)
			w := g.openInChat(g.upload, "att-file")
			var made craftNativeInitializeResponse
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &made) != nil || made.ApplicationID != id {
				t.Fatalf("open: %d %s", w.Code, w.Body)
			}
			mustExec(t, g.f.db, `INSERT INTO users (id, email) VALUES ('file-reader', 'file-reader@example.test')`)
			mustExec(t, g.f.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-file-reader', ?, 'file-reader', 'MEMBER')`, g.f.wsID)
			mustExec(t, g.f.db, `INSERT INTO page_grants (page_id, subject_type, subject_id, level, granted_by_user_id) VALUES (?, 'user', 'file-reader', 'read', ?)`, made.PageID, g.f.userID)
			reader := crewDocHuman(t, g.f, "file-reader")
			preview := func() (int, craftNativePreviewResponse) {
				req := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@"+made.PageID+"/craft/preview", nil).WithContext(reader)
				req.SetPathValue("slug", "@"+made.PageID)
				rec := httptest.NewRecorder()
				g.d.preview(rec, req)
				var out craftNativePreviewResponse
				_ = json.Unmarshal(rec.Body.Bytes(), &out)
				return rec.Code, out
			}
			if code, out := preview(); code != http.StatusForbidden || len(out.Bytes) != 0 {
				t.Fatalf("private document: %d", code)
			}
			// What sharing does to the page and to the version.
			mustExec(t, g.f.db, `UPDATE pages SET private_audience=0 WHERE id=?`, made.PageID)
			if code, out := preview(); code != http.StatusNotFound || len(out.Bytes) != 0 {
				t.Fatalf("no shared version: %d", code)
			}
			store := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: id})
			if err := store.Share(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: made.PageID}, 1, 1, func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.userID, nil }); err != nil {
				t.Fatal(err)
			}
			if code, out := preview(); code != http.StatusOK || out.Version != "1" || out.ApplicationID != id || !bytes.Equal(out.Bytes, raw) {
				t.Fatalf("shared version: %d %s, %d bytes", code, out.ApplicationID, len(out.Bytes))
			}
		})
	}
}
