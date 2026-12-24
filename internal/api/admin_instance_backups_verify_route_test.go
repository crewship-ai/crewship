package api

import (
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

// Verifying a backup is for instance administrators, whichever workspace the
// backup is of, and only for a file in the catalog.
func TestInstanceBackupVerifyRoute(t *testing.T) {
	f := newInstanceFixture(t) // boss: instance admin, not in ws-new; carol: OWNER of ws-new
	carol := mintTokenFor(t, f.db, "carol", "backupverifycarol0000000000")
	bundle := covBk2WriteBundle(t, t.TempDir(), "ws-new")
	stranger := covBk2WriteBundle(t, t.TempDir(), "ws-new")
	info, err := os.Stat(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := backup.UpsertCatalogEntry(t.Context(), f.db, backup.CatalogEntry{
		FilePath: bundle, Scope: "workspace", WorkspaceID: "ws-new", Slug: "ws-new", CreatedAt: time.Now(),
		Size: info.Size(), FormatVersion: backup.FormatVersion,
	}); err != nil {
		t.Fatal(err)
	}
	const route = "/api/v1/admin/instance/backups/bundles/verify"
	path := func(file string) string { return route + "?path=" + url.QueryEscape(file) }

	wantCode(t, f.do(f.wsAdmin, http.MethodGet, path(bundle), ""), http.StatusForbidden, "verify as a workspace ADMIN")
	wantCode(t, f.do(carol, http.MethodGet, path(bundle), ""), http.StatusForbidden, "verify as the OWNER of the backed up workspace")
	wantCode(t, f.do(f.boss, http.MethodGet, route, ""), http.StatusBadRequest, "verify without a path")
	wantCode(t, f.do(f.boss, http.MethodGet, path(stranger), ""), http.StatusNotFound, "verify a file outside the catalog")

	w := f.do(f.boss, http.MethodGet, path(bundle), "")
	wantCode(t, w, http.StatusOK, "verify")
	got := decodeAs[backupVerifyResponse](t, w.Body.Bytes())
	if !got.Valid || got.Error != "" || got.SizeBytes != info.Size() || got.Manifest == nil ||
		got.Manifest.Contents.Workspace == nil || got.Manifest.Contents.Workspace.ID != "ws-new" {
		t.Fatalf("verify = %s", w.Body)
	}

	// A file cut short is reported as invalid, not as a failed request.
	if err := os.Truncate(bundle, info.Size()/2); err != nil {
		t.Fatal(err)
	}
	w = f.do(f.boss, http.MethodGet, path(bundle), "")
	wantCode(t, w, http.StatusOK, "verify a damaged backup")
	if got := decodeAs[backupVerifyResponse](t, w.Body.Bytes()); got.Valid || got.Error == "" {
		t.Fatalf("damaged backup = %s", w.Body)
	}
}
