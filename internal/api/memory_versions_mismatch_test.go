package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// overwriteVersionBlob replaces the stored bytes of a version so that they
// no longer hash to its digest, the state an older persona version is in
// after a later save.
func overwriteVersionBlob(t *testing.T, h *MemoryVersionsHandler, wsID, path, sha string) string {
	t.Helper()
	var ref string
	if err := h.db.QueryRow(`SELECT payload_ref FROM memory_versions WHERE workspace_id = ? AND path = ? AND sha256 = ?`, wsID, path, sha).Scan(&ref); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ref, []byte("later content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestMemoryVersions_Show_ContentMismatch_409(t *testing.T) {
	h, db, userID, wsID, blobRoot := newMemVerHandlerTest(t)
	sha := seedMemoryVersion(t, db, blobRoot, wsID, "crew:c1/AGENT.md", "old persona", "a1")
	ref := overwriteVersionBlob(t, h, wsID, "crew:c1/AGENT.md", sha)

	req := httptest.NewRequest("GET", "/api/v1/memory/versions/"+sha+"?path=crew:c1/AGENT.md", nil)
	req.SetPathValue("sha", sha)
	req = withWorkspaceUser(req, userID, wsID, "MANAGER")
	rr := httptest.NewRecorder()
	h.Show(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "no longer available") || strings.Contains(rr.Body.String(), ref) || strings.Contains(rr.Body.String(), "later content") {
		t.Fatalf("body %q: want the clear message, without the file path or the wrong content", rr.Body.String())
	}
}

func TestMemoryVersions_Show_MissingContent_404(t *testing.T) {
	h, db, userID, wsID, blobRoot := newMemVerHandlerTest(t)
	sha := seedMemoryVersion(t, db, blobRoot, wsID, "crew:c1/AGENT.md", "gone", "a1")
	ref := overwriteVersionBlob(t, h, wsID, "crew:c1/AGENT.md", sha)
	if err := os.Remove(ref); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v1/memory/versions/"+sha+"?path=crew:c1/AGENT.md", nil)
	req.SetPathValue("sha", sha)
	req = withWorkspaceUser(req, userID, wsID, "MANAGER")
	rr := httptest.NewRecorder()
	h.Show(rr, req)
	if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), ref) {
		t.Fatalf("status = %d body %q, want 404 without the path", rr.Code, rr.Body.String())
	}
}

func TestMemoryVersions_Restore_ContentMismatch_409(t *testing.T) {
	h, db, userID, wsID, blobRoot := newMemVerHandlerTest(t)
	sha := seedMemoryVersion(t, db, blobRoot, wsID, "crew:c1/learned-X.md", "v1 content", "a1")
	overwriteVersionBlob(t, h, wsID, "crew:c1/learned-X.md", sha)

	canonicalPath := filepath.Join(t.TempDir(), "learned-X.md")
	if err := os.WriteFile(canonicalPath, []byte("current\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]string{"path": "crew:c1/learned-X.md", "canonical_path": canonicalPath, "tier": "learned"})
	req := httptest.NewRequest("POST", "/api/v1/memory/versions/"+sha+"/restore", bytes.NewReader(payload))
	req.SetPathValue("sha", sha)
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Restore(rr, req)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "Nothing was changed") {
		t.Fatalf("status = %d body %q, want 409", rr.Code, rr.Body.String())
	}
	if got, _ := os.ReadFile(canonicalPath); string(got) != "current\n" {
		t.Fatalf("canonical file changed to %q", got)
	}
}
