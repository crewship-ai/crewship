package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

func TestCrewHomeFoldersCrossWorkspace(t *testing.T) {
	h, userID, _, crewID := newProxyHandlerWithCrewWorkspace(t, "/tmp/no-such-socket")
	request := httptest.NewRequest(http.MethodGet, "/home-folders", nil)
	request.SetPathValue("crewId", crewID)
	request = withWorkspaceUser(request, userID, "another-workspace", "OWNER")
	response := httptest.NewRecorder()
	h.CrewHomeFolders(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("got HTTP %d, want %d", response.Code, http.StatusNotFound)
	}
}

func TestLatestCrewHomeBackupUsesCrewIDAndReportsCapture(t *testing.T) {
	h, userID, workspaceID, crewID := newProxyHandlerWithCrewWorkspace(t, "/tmp/no-such-socket")
	ctx := t.Context()
	dir := t.TempDir()
	record := func(name, id string, at time.Time, volumes []string) {
		t.Helper()
		file := filepath.Join(dir, name+".tar.zst")
		manifest := &backup.Manifest{
			Scope: backup.ScopeCrew, CompatibleTargets: []backup.Target{backup.TargetSameInstance},
			CreatedAt: at, CreatedBy: backup.Actor{UserID: userID},
			Contents: backup.Contents{
				Workspace: &backup.WorkspaceSummary{ID: workspaceID},
				Crews:     []backup.CrewSummary{{ID: id, Slug: name, VolumesIncluded: volumes}},
			},
		}
		var bundle bytes.Buffer
		if err := backup.WriteBundle(&bundle, manifest, strings.NewReader("synthetic"), backup.WriteBundleOptions{NoEncrypt: true}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, bundle.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		entry := backup.CatalogEntryFromResult(&backup.CreateResult{Path: file}, manifest)
		if err := backup.UpsertCatalogEntry(ctx, h.db, entry); err != nil {
			t.Fatal(err)
		}
	}

	created := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	record("old-slug", crewID, created, []string{"home"})
	record("unrelated", "other-crew", created.Add(time.Minute), []string{"home"})
	latest, err := h.latestCrewHomeBackup(ctx, crewID, workspaceID)
	if err != nil || latest == nil || !latest.HomeCaptured || !latest.CreatedAt.Equal(created) {
		t.Fatalf("latest home backup = %+v, %v", latest, err)
	}
	created = created.Add(2 * time.Minute)
	record("pf", crewID, created, nil)
	latest, err = h.latestCrewHomeBackup(ctx, crewID, workspaceID)
	if err != nil || latest == nil || latest.HomeCaptured || !latest.CreatedAt.Equal(created) {
		t.Fatalf("latest backup without a home volume = %+v, %v", latest, err)
	}
}
