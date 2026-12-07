package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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

	created := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	recordCrewHomeBackup(t, h, dir, userID, workspaceID, "old-slug", crewID, created, []string{"home"})
	for i := 1; i <= 21; i++ {
		recordCrewHomeBackup(t, h, dir, userID, workspaceID, fmt.Sprintf("other-%d", i), "other-crew", created.Add(time.Duration(i)*time.Minute), []string{"home"})
	}
	stale := recordCrewHomeBackup(t, h, dir, userID, workspaceID, "stale", crewID, created.Add(22*time.Minute), []string{"home"})
	if err := os.Remove(stale); err != nil {
		t.Fatal(err)
	}
	corrupt := recordCrewHomeBackup(t, h, dir, userID, workspaceID, "corrupt", crewID, created.Add(23*time.Minute), []string{"home"})
	if err := os.WriteFile(corrupt, []byte("unreadable archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	latest, err := h.latestCrewHomeBackup(ctx, crewID, workspaceID)
	if err != nil || latest == nil || !latest.HomeCaptured || !latest.CreatedAt.Equal(created) {
		t.Fatalf("latest home backup = %+v, %v", latest, err)
	}
	created = created.Add(24 * time.Minute)
	recordCrewHomeBackup(t, h, dir, userID, workspaceID, "current-slug", crewID, created, nil)
	latest, err = h.latestCrewHomeBackup(ctx, crewID, workspaceID)
	if err != nil || latest == nil || latest.HomeCaptured || !latest.CreatedAt.Equal(created) {
		t.Fatalf("latest backup without a home volume = %+v, %v", latest, err)
	}
}

func TestLatestCrewHomeBackupWithinSameCatalogSecond(t *testing.T) {
	h, userID, workspaceID, crewID := newProxyHandlerWithCrewWorkspace(t, "/tmp/no-such-socket")
	dir := t.TempDir()
	second := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	newest := second.Add(900 * time.Millisecond)
	for _, entry := range []struct {
		id      string
		created time.Time
		volumes []string
	}{
		{"z-older", second.Add(time.Millisecond), []string{"home"}},
		{"a-newer", newest, nil},
	} {
		file := recordCrewHomeBackup(t, h, dir, userID, workspaceID, entry.id, crewID, entry.created, entry.volumes)
		if _, err := h.db.ExecContext(t.Context(), "UPDATE backup_catalog SET id = ? WHERE file_path = ?", entry.id, file); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := h.latestCrewHomeBackup(t.Context(), crewID, workspaceID)
	if err != nil || latest == nil || latest.HomeCaptured || !latest.CreatedAt.Equal(newest) {
		t.Fatalf("latest backup = %+v, %v; want uncaptured home at %v", latest, err, newest)
	}
}

func TestCrewHomeFoldersReportsBackupAndLiveScanIndependently(t *testing.T) {
	tests := []struct {
		name        string
		ipcStatus   int
		evidence    string
		wantStatus  string
		wantFolders bool
	}{
		{name: "stopped runtime with backup", ipcStatus: http.StatusConflict, evidence: "readable", wantStatus: "available"},
		{name: "unreachable IPC with backup", evidence: "readable", wantStatus: "available"},
		{name: "empty catalog", ipcStatus: http.StatusOK, wantStatus: "none", wantFolders: true},
		{name: "only stale catalog evidence", ipcStatus: http.StatusOK, evidence: "missing", wantStatus: "unavailable", wantFolders: true},
		{name: "only unreadable evidence", ipcStatus: http.StatusOK, evidence: "corrupt", wantStatus: "unavailable", wantFolders: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "missing.sock")
			if tt.ipcStatus != 0 {
				socket = newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tt.ipcStatus)
					if tt.ipcStatus == http.StatusOK {
						_, _ = io.WriteString(w, `{"folders":[]}`)
					}
				}))
			}
			h, userID, workspaceID, crewID := newProxyHandlerWithCrewWorkspace(t, socket)
			created := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
			if tt.evidence != "" {
				file := recordCrewHomeBackup(t, h, t.TempDir(), userID, workspaceID, "crew", crewID, created, []string{"home"})
				switch tt.evidence {
				case "missing":
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
				case "corrupt":
					if err := os.WriteFile(file, []byte("unreadable archive"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			request := httptest.NewRequest(http.MethodGet, "/home-folders", nil)
			request.SetPathValue("crewId", crewID)
			request = withWorkspaceUser(request, userID, workspaceID, "OWNER")
			response := httptest.NewRecorder()
			h.CrewHomeFolders(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("got HTTP %d: %s", response.Code, response.Body)
			}
			var data crewHomeFoldersResponse
			if err := json.Unmarshal(response.Body.Bytes(), &data); err != nil {
				t.Fatal(err)
			}
			if data.Folders == nil || data.FoldersAvailable != tt.wantFolders || data.BackupStatus != tt.wantStatus {
				t.Fatalf("unexpected response: %s", response.Body)
			}
			if tt.wantStatus == "available" {
				if data.LatestBackup == nil || !data.LatestBackup.HomeCaptured || !data.LatestBackup.CreatedAt.Equal(created) {
					t.Fatalf("wrong backup evidence: %s", response.Body)
				}
			} else if data.LatestBackup != nil {
				t.Fatalf("unexpected backup evidence: %s", response.Body)
			}
		})
	}
}

func recordCrewHomeBackup(t *testing.T, h *ProxyHandler, dir, userID, workspaceID, slug, crewID string, created time.Time, volumes []string) string {
	t.Helper()
	file := filepath.Join(dir, slug+".tar.zst")
	manifest := &backup.Manifest{
		Scope: backup.ScopeCrew, CompatibleTargets: []backup.Target{backup.TargetSameInstance},
		CreatedAt: created, CreatedBy: backup.Actor{UserID: userID},
		Contents: backup.Contents{
			Workspace: &backup.WorkspaceSummary{ID: workspaceID},
			Crews:     []backup.CrewSummary{{ID: crewID, Slug: slug, VolumesIncluded: volumes}},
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
	if err := backup.UpsertCatalogEntry(t.Context(), h.db, entry); err != nil {
		t.Fatal(err)
	}
	return file
}
