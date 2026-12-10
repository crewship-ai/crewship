package api

import (
	"bytes"
	"context"
	"database/sql"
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

// Deleting a workspace-wide default must not take the file of a credential
// that overrides it for a crew, but must reach a run that started before the
// override existed.
func TestCredentialDelete_KeepsTheOverridingCredentialsFile(t *testing.T) {
	db := setupTestDB(t)
	wsID, credID := seedFileMountCred(t, db, "SECRET")
	execOrFatal(t, db, `DELETE FROM agent_credentials WHERE id = 'ac-rec'`)
	execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, created_by)
		SELECT 'cred-override', workspace_id, 'gh-crew', 'y', type, provider, scope, status, created_by FROM credentials WHERE id = ?`, credID)
	execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, slot) VALUES ('b-default', ?, ?, 'WORKSPACE', 'GH_TOKEN')`, wsID, credID)
	execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, crew_id, slot, created_at) VALUES ('b-override', ?, 'cred-override', 'CREW', 'crew-rec', 'GH_TOKEN', '2026-01-01T00:00:00Z')`, wsID)

	list := func(id string) credentialFileTarget {
		t.Helper()
		files, err := listCredentialFiles(t.Context(), db, id, wsID)
		if err != nil || len(files.targets) != 1 {
			t.Fatalf("listCredentialFiles(%s) = %+v, %v; want one target", id, files.targets, err)
		}
		return files.targets[0]
	}
	since := list(credID).undeliveredSince
	if want := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix(); !since.Valid || since.Int64 != want {
		t.Fatalf("default overridden since %+v, want %d", since, want)
	}
	if got := list("cred-override").undeliveredSince; got.Valid {
		t.Errorf("the overriding credential counts as overridden: %+v", got)
	}
}

// Runs the script for real. A fake stat covers systems without GNU's -c.
func TestCredRemoveScript_OverriddenSlotKeepsOnlyNewerFiles(t *testing.T) {
	dir := t.TempDir()
	for name, mtime := range map[string]string{"older": "100", "same": "200", "starting": "320", "newer": "321", "unreadable": ""} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "GH_TOKEN"), []byte(mtime), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := credRemoveScript([]string{"/secrets/writer/GH_TOKEN", "/secrets/writer/*/GH_TOKEN"}, sql.NullInt64{Int64: 200, Valid: true})
	script = `stat() { cat "$3"; }; ` + strings.ReplaceAll(script, "/secrets/writer", dir)
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	for name, want := range map[string]bool{"older": false, "same": false, "starting": false, "newer": true, "unreadable": false} {
		_, err := os.Stat(filepath.Join(dir, name, "GH_TOKEN"))
		if got := err == nil; got != want {
			t.Errorf("%s file kept = %v, want %v", name, got, want)
		}
	}
	if s := credRemoveScript(agentHomeCredPaths("writer", "auth.json"), sql.NullInt64{Int64: 200, Valid: true}); !strings.HasPrefix(s, "rm -f ") {
		t.Errorf("login files must always be removed, got %s", s)
	}
}

// An expired credential's slot may already hold its replacement, whatever kind
// of link delivers either of them.
func TestListCredentialFiles_InactiveCredentialKeepsLaterFiles(t *testing.T) {
	for name, link := range map[string]string{
		"agent grant": `SELECT 1`,
		"binding": `DELETE FROM agent_credentials WHERE id = 'ac-rec';
			INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, slot) SELECT 'b', workspace_id, id, 'WORKSPACE', 'GH_TOKEN' FROM credentials`,
		"crew link": `DELETE FROM agent_credentials WHERE id = 'ac-rec';
			INSERT INTO credential_crews (credential_id, crew_id) SELECT id, 'crew-rec' FROM credentials`,
	} {
		t.Run(name, func(t *testing.T) {
			db := setupTestDB(t)
			wsID, credID := seedFileMountCred(t, db, "SECRET")
			execOrFatal(t, db, link)
			for status, want := range map[string]sql.NullInt64{
				"ACTIVE":  {},
				"EXPIRED": {Int64: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), Valid: true},
			} {
				execOrFatal(t, db, `UPDATE credentials SET status = ?, updated_at = '2026-01-01T00:00:00Z' WHERE id = ?`, status, credID)
				files, err := listCredentialFiles(t.Context(), db, credID, wsID)
				if err != nil || len(files.targets) != 1 || files.targets[0].undeliveredSince != want {
					t.Errorf("%s: targets = %+v, %v; want one undelivered since %+v", status, files.targets, err, want)
				}
			}
		})
	}
}

// Runs the joined script: a failure must show even when later removals work.
func TestJoinCredRemovals_ReportsAnyFailure(t *testing.T) {
	// rm -f without -r fails on a directory, also when the tests run as root.
	since := sql.NullInt64{Int64: 200, Valid: true}
	for name, guard := range map[string]sql.NullInt64{"plain": {}, "guarded": since} {
		t.Run(name, func(t *testing.T) {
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
			run := func(paths ...[]string) error {
				var lines []string
				for _, p := range paths {
					lines = append(lines, credRemoveScript(p, guard))
				}
				script := "stat() { echo 0; }\n" + strings.ReplaceAll(joinCredRemovals(lines), "/secrets", dir)
				return exec.Command("sh", "-c", script).Run()
			}
			if err := run([]string{"/secrets/a/GH_TOKEN", "/secrets/none/GH_TOKEN"}, []string{"/secrets/b/GH_TOKEN"}); err == nil {
				t.Error("a failed removal was hidden by a later one")
			}
			if _, err := os.Stat(filepath.Join(dir, "b", "GH_TOKEN")); !os.IsNotExist(err) {
				t.Errorf("the failure stopped the next removal: %v", err)
			}
			if err := run([]string{"/secrets/b/GH_TOKEN"}); err != nil {
				t.Errorf("removing a missing file failed: %v", err)
			}
		})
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
