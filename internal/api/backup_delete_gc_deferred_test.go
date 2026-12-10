package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// Deleting a bundle succeeds even when a bundle beside the environment
// store cannot be read; the layer collection that would follow is
// deferred, and the response says so in a header (the reason, which names
// a server path, stays in the log).
func TestBackupDelete_FlagsDeferredEnvironmentGC(t *testing.T) {
	h, userID, wsID, dir := covBk2Rig(t)
	path := covBk2WriteBundle(t, dir, wsID)
	if err := os.WriteFile(filepath.Join(dir, "damaged.tar.zst"), []byte("not a bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := withWorkspaceUser(httptest.NewRequest("DELETE", "/api/v1/admin/backups?path="+path, nil), userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Delete(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body=%s", rr.Code, rr.Body.String())
	}
	if got := rr.Header().Get(environmentGCDeferredHeader); got != "deferred" {
		t.Fatalf("%s = %q, want deferred", environmentGCDeferredHeader, got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("bundle still on disk: %v", err)
	}

	// Without an unreadable neighbour the header is absent.
	if err := os.Remove(filepath.Join(dir, "damaged.tar.zst")); err != nil {
		t.Fatal(err)
	}
	second := covBk2WriteBundle(t, dir, wsID)
	rr = httptest.NewRecorder()
	h.Delete(rr, withWorkspaceUser(httptest.NewRequest("DELETE", "/api/v1/admin/backups?path="+second, nil), userID, wsID, "OWNER"))
	if rr.Code != http.StatusNoContent || rr.Header().Get(environmentGCDeferredHeader) != "" {
		t.Fatalf("clean delete: status %d header %q", rr.Code, rr.Header().Get(environmentGCDeferredHeader))
	}
}
