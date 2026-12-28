package api

// The HTTP half of the disaster-recovery resume (#1716).
//
// The package-level flow is covered end to end in
// internal/backup/e2e_dr_files_only_test.go; what only the handler can
// get wrong is the wiring: forwarding `files_only` from the request
// body, and supplying the CALLER's workspace as the workspace whose
// provenance authorises the resume. Passing the bundle's workspace
// there instead — an easy mistake, since every other field in that
// options struct comes off the bundle — would authorise a resume
// against whichever workspace the bundle names rather than the one the
// operator is standing in.

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// restoreRig returns a handler over a migrated DB with a seeded user and
// workspace, plus a real unencrypted bundle of that workspace sitting in
// the sandboxed backups dir so validateBackupPath accepts it.
func restoreRig(t *testing.T) (h *BackupHandler, userID, wsID, bundlePath string) {
	t.Helper()
	db := setupTestDB(t)
	userID = seedTestUser(t, db)
	wsID = seedTestWorkspace(t, db, userID)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h = NewBackupHandler(db, logger, nil, "test-version")

	dir, err := backup.DefaultBackupsDir()
	if err != nil {
		t.Fatalf("default backups dir: %v", err)
	}
	res, err := backup.CreateBackup(context.Background(), db, backup.CreateOptions{
		Scope:       backup.ScopeWorkspace,
		WorkspaceID: wsID,
		OutputDir:   dir,
		Actor:       backup.Actor{UserID: userID, Email: "a@b.c", Role: "OWNER"},
		NoEncrypt:   true,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(res.Path) })
	return h, userID, wsID, res.Path
}

// postRestore posts a restore of restoreRig's unencrypted bundle, so it opts
// into the legacy plaintext form unless the body says otherwise.
func postRestore(t *testing.T, h *BackupHandler, userID, wsID string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	if _, set := body["allow_plaintext_legacy"]; !set {
		body["allow_plaintext_legacy"] = true
	}
	req := withWorkspaceUser(
		httptest.NewRequest("POST", "/api/v1/admin/backups/restore", jsonBody(body)),
		userID, wsID, "OWNER",
	)
	rr := httptest.NewRecorder()
	h.Restore(rr, req)
	return rr
}

// postRestoreConfirmed restores the way an instance administrator does who
// reads the list of people and confirms it.
func postRestoreConfirmed(t *testing.T, h *BackupHandler, userID, wsID string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	mustExec(t, h.db, `UPDATE users SET instance_role='ADMIN' WHERE id=?`, userID)
	rr := postRestore(t, h, userID, wsID, body)
	var asked struct{ Error string }
	if rr.Code != http.StatusConflict || json.Unmarshal(rr.Body.Bytes(), &asked) != nil {
		return rr
	}
	_, code, found := strings.Cut(asked.Error, "--confirm-people ")
	if !found {
		return rr
	}
	body["confirm_people"], _, _ = strings.Cut(code, " ")
	return postRestore(t, h, userID, wsID, body)
}

// files_only does not open a way into another workspace.
func TestBackup_Restore_FilesOnly_RejectsRewriteCombination(t *testing.T) {
	h, userID, wsID, bundlePath := restoreRig(t)

	rr := postRestore(t, h, userID, wsID, map[string]any{
		"path":         bundlePath,
		"files_only":   true,
		"as_workspace": "acme-dr",
	})
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "cannot become a new workspace") {
		t.Fatalf("files_only + as_workspace: %d %s", rr.Code, rr.Body)
	}
}

// The handler forwards files_only, and with it the workspace the caller stands
// in: files of one workspace do not land from another, also for the owner of
// both.
func TestBackup_Restore_FilesOnly_OnlyIntoTheWorkspaceOfTheBackup(t *testing.T) {
	h, userID, wsID, bundlePath := restoreRig(t)
	body := map[string]any{"path": bundlePath, "files_only": true}

	// This server has no containers, which only a files-only restore needs.
	if rr := postRestore(t, h, userID, wsID, body); rr.Code == http.StatusOK || !strings.Contains(rr.Body.String(), "--files-only needs a container runtime") {
		t.Fatalf("the workspace of the backup: %d %s", rr.Code, rr.Body)
	}
	execOrFatal(t, h.db, `INSERT INTO workspaces(id,name,slug) VALUES('other','Other','other')`)
	execOrFatal(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-other','other',?,'OWNER')`, userID)
	if rr := postRestore(t, h, userID, "other", body); rr.Code == http.StatusOK || strings.Contains(rr.Body.String(), "container runtime") {
		t.Fatalf("another workspace: %d %s", rr.Code, rr.Body)
	}
}

// The CLI names the crews whose files did not land, so the answer always says.
func TestBackup_Restore_ReportsDroppedCrewFilesystems(t *testing.T) {
	h, userID, wsID, bundlePath := restoreRig(t)

	rr := postRestoreConfirmed(t, h, userID, wsID, map[string]any{"path": bundlePath})
	if rr.Code != http.StatusOK {
		t.Fatalf("restore: status %d body %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{"docker_phase_skipped", "dropped_crew_filesystems", "crew_files", "artifacts_kept", "artifacts_renamed", "changes"} {
		if _, present := resp[key]; !present {
			t.Errorf("response omits %s", key)
		}
	}
}
