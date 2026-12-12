package api

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Deleting a credential erases the links that say which agents hold it, so the
// files to remove from running containers must be known before that happens.
func TestCredentialDelete_RemovesFilesFromRunningContainers(t *testing.T) {
	for _, source := range []string{"direct", "crew_binding", "workspace_binding", "crew_link"} {
		t.Run(source, func(t *testing.T) {
			db := setupTestDB(t)
			wsID, credID := seedFileMountCred(t, db, "SECRET")
			execOrFatal(t, db, `UPDATE credentials SET name = 'GH_TOKEN' WHERE id = ?`, credID)
			execOrFatal(t, db, `INSERT INTO credential_fields (credential_id, key, value, is_secret, ordinal) VALUES (?, 'username', 'u', 0, 0)`, credID)
			if source != "direct" {
				execOrFatal(t, db, `DELETE FROM agent_credentials WHERE id = 'ac-rec'`)
			}
			switch source {
			case "crew_binding":
				execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, crew_id, slot) VALUES ('binding-rec', ?, ?, 'CREW', 'crew-rec', 'GH_TOKEN')`, wsID, credID)
			case "workspace_binding":
				execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, slot) VALUES ('binding-rec', ?, ?, 'WORKSPACE', 'GH_TOKEN')`, wsID, credID)
			case "crew_link":
				execOrFatal(t, db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES (?, 'crew-rec')`, credID)
			}
			var userID string
			if err := db.QueryRow(`SELECT created_by FROM credentials WHERE id = ?`, credID).Scan(&userID); err != nil {
				t.Fatal(err)
			}

			var calls []provider.ExecConfig
			h := NewCredentialHandler(db, newTestLogger())
			h.SetContainer(newRecordingCtr(&calls, nil))
			req := httptest.NewRequest("DELETE", "/api/v1/credentials/"+credID, nil)
			req.SetPathValue("credentialId", credID)
			rr := httptest.NewRecorder()
			h.Delete(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
			if rr.Code != http.StatusOK {
				t.Fatalf("delete = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
			if len(calls) != 1 {
				t.Fatalf("exec called %d times, want 1", len(calls))
			}
			script := strings.Join(calls[0].Cmd, " ")
			for _, file := range []string{"'/secrets/writer/GH_TOKEN'", "/secrets/writer/GH_TOKEN_USERNAME"} {
				if !strings.Contains(script, file) {
					t.Errorf("script does not remove %s: %s", file, script)
				}
			}
		})
	}
}

// A run that read the default credential may write its file long after an
// override was created, so the file goes whatever its time says.
func TestCredentialDelete_RemovesAnOverriddenSlotsFile(t *testing.T) {
	db := setupTestDB(t)
	wsID, credID := seedFileMountCred(t, db, "SECRET")
	execOrFatal(t, db, `DELETE FROM agent_credentials WHERE id = 'ac-rec'`)
	execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, created_by)
		SELECT 'cred-override', workspace_id, 'gh-crew', 'y', type, provider, scope, status, created_by FROM credentials WHERE id = ?`, credID)
	execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, slot) VALUES ('b-default', ?, ?, 'WORKSPACE', 'GH_TOKEN')`, wsID, credID)
	execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, crew_id, slot, created_at) VALUES ('b-override', ?, 'cred-override', 'CREW', 'crew-rec', 'GH_TOKEN', '2026-01-01T00:00:00Z')`, wsID)

	files, err := listCredentialFiles(t.Context(), db, credID, wsID)
	if err != nil {
		t.Fatal(err)
	}
	var calls []provider.ExecConfig
	removeCredentialFiles(t.Context(), newTestLogger(), newRecordingCtr(&calls, nil), files, nil)
	if len(calls) != 1 || !strings.Contains(calls[0].Cmd[2], "rm -f '/secrets/writer/GH_TOKEN' '/secrets/writer/'*'/GH_TOKEN'") {
		t.Fatalf("calls = %+v, want one unconditional removal", calls)
	}
}

// Runs the joined script: a failure must show even when later removals work.
func TestJoinCredRemovals_ReportsAnyFailure(t *testing.T) {
	// rm -f without -r fails on a directory, also when the tests run as root.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "GH_TOKEN"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b", "GH_TOKEN"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(paths ...string) error {
		var lines []string
		for _, p := range paths {
			lines = append(lines, credRemoveScript([]string{p}))
		}
		return exec.Command("sh", "-c", strings.ReplaceAll(joinCredRemovals(lines), "/secrets", dir)).Run()
	}
	if err := run("/secrets/a/GH_TOKEN", "/secrets/b/GH_TOKEN"); err == nil {
		t.Error("a failed removal was hidden by a later one")
	}
	if _, err := os.Stat(filepath.Join(dir, "b", "GH_TOKEN")); !os.IsNotExist(err) {
		t.Errorf("the failure stopped the next removal: %v", err)
	}
	if err := run("/secrets/b/GH_TOKEN"); err != nil {
		t.Errorf("removing a missing file failed: %v", err)
	}
}

type hangingCtr struct {
	*mockContainerExec
	mu      sync.Mutex
	reached []string
}

func (c *hangingCtr) CrewContainerName(_, slug string) string { return slug }

func (c *hangingCtr) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.mu.Lock()
	c.reached = append(c.reached, cfg.ContainerID)
	c.mu.Unlock()
	if cfg.ContainerID == "stuck" {
		r, _ := io.Pipe() // never written, never closed, like a wedged exec
		return &provider.ExecResult{ExecID: "stuck", Reader: r}, nil
	}
	return &provider.ExecResult{ExecID: "ok", Reader: io.NopCloser(strings.NewReader(""))}, nil
}

func TestRemoveCredentialFiles_HangingContainerDoesNotBlockTheRest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	ctr := &hangingCtr{mockContainerExec: &mockContainerExec{}}
	var logs bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		removeCredentialFiles(ctx, slog.New(slog.NewTextHandler(&logs, nil)), ctr, credentialFiles{credentialID: "c", targets: []credentialFileTarget{
			{agentSlug: "a", crewID: "1", crewSlug: "stuck", envVar: "GH_TOKEN", credType: "SECRET"},
			{agentSlug: "b", crewID: "2", crewSlug: "fine", envVar: "GH_TOKEN", credType: "SECRET"},
			{agentSlug: "c", crewID: "2", crewSlug: "fine", envVar: "GH_TOKEN", credType: "SECRET"},
		}}, nil)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("removal still blocked after its deadline")
	}
	slices.Sort(ctr.reached)
	if !slices.Equal(ctr.reached, []string{"fine", "stuck"}) {
		t.Errorf("containers reached = %v, want each once", ctr.reached)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "crew_id=1") {
		t.Errorf("the unfinished removal was not reported: %s", logs.String())
	}
}

// A run that read the credential before the delete may be writing it into its
// container right now. The delete must not answer, nor remove anything, until
// that write has landed: a removal that runs first leaves the late write in
// place for the container's whole life.
func TestCredentialDelete_WaitsForARunWritingTheCredential(t *testing.T) {
	db := setupTestDB(t)
	wsID, credID := seedFileMountCred(t, db, "SECRET")
	var userID string
	if err := db.QueryRow(`SELECT created_by FROM credentials WHERE id = ?`, credID).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	// The run start: it holds the credential while it writes it.
	releaseDelivery, err := orchestrator.HoldCredentialDelivery(t.Context(), []string{credID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseDelivery) // the guard is process-wide; never leak a hold

	var calls []provider.ExecConfig
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(newRecordingCtr(&calls, nil))
	req := httptest.NewRequest("DELETE", "/api/v1/credentials/"+credID, nil)
	req.SetPathValue("credentialId", credID)
	rr := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Delete(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
	}()

	select {
	case <-done:
		t.Fatalf("the delete answered (%d) while a run was still writing the credential", rr.Code)
	case <-time.After(200 * time.Millisecond):
	}

	releaseDelivery() // the write landed
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the delete never finished after the write landed")
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("delete = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if len(calls) != 1 || !strings.Contains(strings.Join(calls[0].Cmd, " "), "rm -f") {
		t.Fatalf("calls = %+v, want one removal after the write", calls)
	}
}
