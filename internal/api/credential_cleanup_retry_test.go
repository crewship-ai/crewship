package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

// switchableCtr is a container provider whose exec result and container state
// a test can change between requests.
type switchableCtr struct {
	*mockContainerExec
	mu      sync.Mutex
	execErr error
	status  *provider.ContainerStatus
	statErr error
	calls   []provider.ExecConfig
	// inspectErr and stillRunning shape what ExecInspect answers.
	inspectErr   error
	stillRunning bool
	// statusHangs makes ContainerStatus wait for its context, like a wedged
	// daemon.
	statusHangs bool
}

func (c *switchableCtr) ExecInspect(context.Context, string) (bool, int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inspectErr != nil {
		return false, 0, c.inspectErr
	}
	return c.stillRunning, 0, nil
}

func newSwitchableCtr() *switchableCtr {
	return &switchableCtr{mockContainerExec: &mockContainerExec{}, status: &provider.ContainerStatus{State: "running"}}
}

func (c *switchableCtr) set(execErr error, status *provider.ContainerStatus, statErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.execErr, c.status, c.statErr = execErr, status, statErr
}

func (c *switchableCtr) execCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func (c *switchableCtr) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.mu.Lock()
	c.calls = append(c.calls, cfg)
	err := c.execErr
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return c.mockContainerExec.Exec(ctx, cfg)
}

func (c *switchableCtr) ContainerStatus(ctx context.Context, _ string) (*provider.ContainerStatus, error) {
	c.mu.Lock()
	hangs := c.statusHangs
	st, err := c.status, c.statErr
	c.mu.Unlock()
	if hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return st, err
}

func shortReconcileDeadline(t *testing.T) {
	t.Helper()
	prev := credReconcileTimeout
	credReconcileTimeout = 300 * time.Millisecond
	t.Cleanup(func() { credReconcileTimeout = prev })
}

func deleteCredential(t *testing.T, h *CredentialHandler, wsID, userID, credID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("DELETE", "/api/v1/credentials/"+credID, nil)
	req.SetPathValue("credentialId", credID)
	rr := httptest.NewRecorder()
	h.Delete(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
	return rr
}

func pendingCleanups(t *testing.T, db *sql.DB, credID string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM credential_file_cleanups WHERE credential_id = ?`, credID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantUnfinished(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (removal unfinished); body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["code"] != codeCredentialCleanupUnfinished || body["files_removed"] != false || body["success"] == true {
		t.Fatalf("body = %v, want an unfinished removal that does not claim success", body)
	}
}

func wantDeferred(t *testing.T, rr *httptest.ResponseRecorder, crews float64) {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["removal_deferred_crews"] != crews {
		t.Fatalf("body = %v, want %v crews waiting for their next start", body, crews)
	}
}

func seedDeletableCred(t *testing.T, db *sql.DB) (wsID, credID, userID string) {
	t.Helper()
	wsID, credID = seedFileMountCred(t, db, "SECRET")
	if err := db.QueryRow(`SELECT created_by FROM credentials WHERE id = ?`, credID).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return wsID, credID, userID
}

// A run start that keeps writing the credential past the removal's deadline:
// the DELETE answers at its deadline that the removal did not finish (it does
// not hang, and it does not claim success), and a repeated DELETE once the
// write has landed removes it and reports success.
func TestCredentialDelete_RemovalHeldPastItsDeadlineIsRetried(t *testing.T) {
	shortReconcileDeadline(t)
	db := setupTestDB(t)
	wsID, credID, userID := seedDeletableCred(t, db)
	ctr := newSwitchableCtr()
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(ctr)

	releaseDelivery, err := orchestrator.HoldCredentialDelivery(t.Context(), []string{credID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseDelivery) // the guard is process-wide; never leak a hold
	start := time.Now()
	rr := deleteCredential(t, h, wsID, userID, credID)
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("DELETE took %v with a 300ms deadline", waited)
	}
	wantUnfinished(t, rr)
	if ctr.execCount() != 0 {
		t.Fatal("removal ran while a run was still writing the credential")
	}
	if pendingCleanups(t, db, credID) != 1 {
		t.Fatal("the unfinished removal was not kept for a retry")
	}

	releaseDelivery()
	rr = deleteCredential(t, h, wsID, userID, credID)
	if rr.Code != http.StatusOK {
		t.Fatalf("retry = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if ctr.execCount() != 1 || !strings.Contains(strings.Join(ctr.calls[0].Cmd, " "), "rm -f '/secrets/writer/GH_TOKEN'") {
		t.Fatalf("calls = %+v, want one removal on the retry", ctr.calls)
	}
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("a finished removal was kept")
	}
	if rr := deleteCredential(t, h, wsID, userID, credID); rr.Code != http.StatusNotFound {
		t.Fatalf("DELETE after a finished removal = %d, want 404", rr.Code)
	}
}

// The removal itself fails in a running container: not success, kept for a
// retry, and the retry that removes it reports success.
func TestCredentialDelete_FailedRemovalIsRetried(t *testing.T) {
	db := setupTestDB(t)
	wsID, credID, userID := seedDeletableCred(t, db)
	ctr := newSwitchableCtr()
	ctr.set(errors.New("daemon: exec create failed"), &provider.ContainerStatus{State: "running"}, nil)
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(ctr)

	wantUnfinished(t, deleteCredential(t, h, wsID, userID, credID))
	if pendingCleanups(t, db, credID) != 1 {
		t.Fatal("the unfinished removal was not kept for a retry")
	}
	// Still failing: still unfinished.
	wantUnfinished(t, deleteCredential(t, h, wsID, userID, credID))

	ctr.set(nil, &provider.ContainerStatus{State: "running"}, nil)
	rr := deleteCredential(t, h, wsID, userID, credID)
	if rr.Code != http.StatusOK {
		t.Fatalf("retry = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("a finished removal was kept")
	}
}

// An exec that fails because the container is gone or stopped is proof
// enough: no agent process can read anything in it. A container whose state
// cannot be read is not.
func TestCredentialDelete_ContainerStateDecidesAFailedExec(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  *provider.ContainerStatus
		statErr error
		want    int
	}{
		// 200, but the removal stays recorded for the container's next start.
		{"gone", nil, fmt.Errorf("inspect: %w", provider.ErrContainerNotFound), http.StatusOK},
		{"stopped", &provider.ContainerStatus{State: "stopped"}, nil, http.StatusOK},
		{"running", &provider.ContainerStatus{State: "running"}, nil, http.StatusServiceUnavailable},
		{"stopping", &provider.ContainerStatus{State: "stopping"}, nil, http.StatusServiceUnavailable},
		{"unknown", nil, errors.New("daemon unreachable"), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			wsID, credID, userID := seedDeletableCred(t, db)
			ctr := newSwitchableCtr()
			ctr.set(errors.New("exec failed"), tc.status, tc.statErr)
			h := NewCredentialHandler(db, newTestLogger())
			h.SetContainer(ctr)
			if rr := deleteCredential(t, h, wsID, userID, credID); rr.Code != tc.want {
				t.Fatalf("DELETE = %d, want %d; body=%s", rr.Code, tc.want, rr.Body.String())
			}
			if pendingCleanups(t, db, credID) != 1 {
				t.Fatal("a removal that did not run in the container was dropped")
			}
		})
	}
}

// The sidecar's REVOKED status change waits for the removal too, reports one
// that did not finish, and sending it again retries.
func TestUpdateCredentialStatus_RevokedReportsAnUnfinishedRemoval(t *testing.T) {
	setTestEncryptionKey(t)
	shortReconcileDeadline(t)
	db := setupTestDB(t)
	_, credID := seedFileMountCred(t, db, "SECRET")
	ctr := newSwitchableCtr()
	h := NewInternalHandler(db, "tok", newTestLogger())
	h.SetContainer(ctr)
	revoke := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("PATCH", "/api/v1/internal/credentials/"+credID,
			strings.NewReader(`{"status":"REVOKED"}`))
		req.SetPathValue("credentialId", credID)
		rr := httptest.NewRecorder()
		h.UpdateCredentialStatus(rr, req)
		return rr
	}

	// Held by a run start past the deadline.
	releaseDelivery, err := orchestrator.HoldCredentialDelivery(t.Context(), []string{credID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(releaseDelivery) // the guard is process-wide; never leak a hold
	wantUnfinished(t, revoke())
	releaseDelivery()

	// The removal fails in a running container.
	ctr.set(errors.New("exec failed"), &provider.ContainerStatus{State: "running"}, nil)
	wantUnfinished(t, revoke())

	ctr.set(nil, &provider.ContainerStatus{State: "running"}, nil)
	if rr := revoke(); rr.Code != http.StatusOK {
		t.Fatalf("retry = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM credentials WHERE id = ?`, credID).Scan(&status); err != nil || status != "REVOKED" {
		t.Fatalf("status = %q (%v), want REVOKED throughout", status, err)
	}
}

// The removal's exit is read back, not assumed: an exec whose result cannot be
// read, or that is still running at the deadline, is unfinished and stays
// recorded.
func TestCredentialDelete_UnreadableOrUnfinishedExecIsNotSuccess(t *testing.T) {
	for _, tc := range []struct {
		name         string
		inspectErr   error
		stillRunning bool
	}{
		{"inspect error", errors.New("daemon: no such exec"), false},
		{"still running", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortReconcileDeadline(t)
			db := setupTestDB(t)
			wsID, credID, userID := seedDeletableCred(t, db)
			ctr := newSwitchableCtr()
			ctr.inspectErr, ctr.stillRunning = tc.inspectErr, tc.stillRunning
			h := NewCredentialHandler(db, newTestLogger())
			h.SetContainer(ctr)

			start := time.Now()
			wantUnfinished(t, deleteCredential(t, h, wsID, userID, credID))
			if waited := time.Since(start); waited > 5*time.Second {
				t.Fatalf("DELETE took %v with a 300ms deadline", waited)
			}
			if pendingCleanups(t, db, credID) != 1 {
				t.Fatal("an unconfirmed removal was dropped")
			}

			ctr.mu.Lock()
			ctr.inspectErr, ctr.stillRunning = nil, false
			ctr.mu.Unlock()
			if rr := deleteCredential(t, h, wsID, userID, credID); rr.Code != http.StatusOK {
				t.Fatalf("retry = %d; body=%s", rr.Code, rr.Body.String())
			}
			if pendingCleanups(t, db, credID) != 0 {
				t.Fatal("a confirmed removal was kept")
			}
		})
	}
}

// fsCtr is a crew container backed by a real directory: its exec runs the
// removal script with sh against that directory, and it can be stopped and
// started. What it wrote stays on disk while it is stopped, as a HOME on a
// persistent volume does.
type fsCtr struct {
	*mockContainerExec
	root    string
	mu      sync.Mutex
	running bool
	execs   []string
}

func (c *fsCtr) setRunning(v bool) { c.mu.Lock(); c.running = v; c.mu.Unlock() }

func (c *fsCtr) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.mu.Lock()
	running := c.running
	c.execs = append(c.execs, cfg.ContainerID)
	c.mu.Unlock()
	if !running {
		return nil, errors.New("container is not running")
	}
	script := strings.NewReplacer("'/secrets", "'"+c.root+"/secrets", "'/crew", "'"+c.root+"/crew").Replace(cfg.Cmd[2])
	code := "0"
	if err := exec.Command("sh", "-c", script).Run(); err != nil {
		code = "1"
	}
	return &provider.ExecResult{ExecID: code, Reader: io.NopCloser(strings.NewReader(""))}, nil
}

func (c *fsCtr) ExecInspect(_ context.Context, execID string) (bool, int, error) {
	if execID == "0" {
		return false, 0, nil
	}
	return false, 1, nil
}

func (c *fsCtr) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running {
		return &provider.ContainerStatus{State: "running"}, nil
	}
	return &provider.ContainerStatus{State: "stopped"}, nil
}

// Deleted while the crew's container is stopped: nothing can read the file
// then, but it is still on disk and comes back with the container. The
// removal stays recorded, and the crew's next start removes it before anything
// runs there.
func TestCredentialDelete_StoppedCrewIsClearedBeforeItRunsAgain(t *testing.T) {
	db := setupTestDB(t)
	wsID, credID, userID := seedDeletableCred(t, db)
	root := t.TempDir()
	secret := filepath.Join(root, "secrets", "writer", "run-1", "GH_TOKEN")
	if err := os.MkdirAll(filepath.Dir(secret), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("old value"), 0o400); err != nil {
		t.Fatal(err)
	}
	ctr := &fsCtr{mockContainerExec: &mockContainerExec{}, root: root}
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(ctr)

	wantDeferred(t, deleteCredential(t, h, wsID, userID, credID), 1)
	if pendingCleanups(t, db, credID) != 1 {
		t.Fatal("the removal for the stopped crew was not kept")
	}

	// The crew starts again: the start gate runs before anything else.
	ctr.setRunning(true)
	gate := CrewCredentialRemovalGate(db, ctr, newTestLogger())
	if err := gate(t.Context(), "crew-rec", "started-container"); err != nil {
		t.Fatalf("gate: %v", err)
	}
	if _, err := os.Stat(secret); !os.IsNotExist(err) {
		t.Fatalf("the deleted credential is readable after the restart: %v", err)
	}
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("a finished removal was kept")
	}
	ctr.mu.Lock()
	last := ctr.execs[len(ctr.execs)-1]
	ctr.mu.Unlock()
	if last != "started-container" {
		t.Errorf("gate ran in %q, want the started container", last)
	}
	// Nothing left: the next start runs no exec.
	n := len(ctr.execs)
	if err := gate(t.Context(), "crew-rec", "started-container"); err != nil || len(ctr.execs) != n {
		t.Fatalf("second start: err=%v, execs %d -> %d", err, n, len(ctr.execs))
	}
}

// A removal that does not finish in the started container refuses the start.
func TestCrewCredentialRemovalGate_RefusesWhenTheRemovalFails(t *testing.T) {
	db := setupTestDB(t)
	wsID, credID, userID := seedDeletableCred(t, db)
	ctr := newSwitchableCtr()
	ctr.set(errors.New("not running"), &provider.ContainerStatus{State: "stopped"}, nil)
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(ctr)
	wantDeferred(t, deleteCredential(t, h, wsID, userID, credID), 1)

	ctr.set(nil, &provider.ContainerStatus{State: "running"}, nil)
	ctr.mu.Lock()
	ctr.inspectErr = errors.New("no such exec")
	ctr.mu.Unlock()
	if err := CrewCredentialRemovalGate(db, ctr, newTestLogger())(t.Context(), "crew-rec", "c1"); err == nil {
		t.Fatal("the start was cleared although the removal was not confirmed")
	}
	if pendingCleanups(t, db, credID) != 1 {
		t.Fatal("an unconfirmed removal was dropped")
	}
}

// Saving the same approved-hosts list again retries a removal the first save
// could not finish.
func TestSetAllowedHosts_SameListRetriesAnUnfinishedRemoval(t *testing.T) {
	db, wsID, ownerID := seedHostBoundRig(t, "restricted", `["api.github.com"]`, "")
	ctr := newSwitchableCtr()
	ctr.set(errors.New("exec failed"), &provider.ContainerStatus{State: "running"}, nil)
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(ctr)
	body := `{"allowed_hosts":["evil.example.net"]}`
	filesRemoved := func(rr *httptest.ResponseRecorder) any {
		t.Helper()
		if rr.Code != http.StatusOK {
			t.Fatalf("%d %s", rr.Code, rr.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out["files_removed"]
	}

	if got := filesRemoved(hostsPut(t, h, ownerID, wsID, AuthKindSession, nil, "", body, nil)); got != false {
		t.Fatalf("files_removed = %v, want false", got)
	}
	if pendingCleanups(t, db, "hb-cred") != 1 {
		t.Fatal("the unfinished removal was not kept")
	}
	before := ctr.execCount()
	ctr.set(nil, &provider.ContainerStatus{State: "running"}, nil)
	if got := filesRemoved(hostsPut(t, h, ownerID, wsID, AuthKindSession, nil, "", body, nil)); got != true {
		t.Fatalf("files_removed on the same list = %v, want true", got)
	}
	if ctr.execCount() == before {
		t.Fatal("saving the same list did not run the removal again")
	}
	if pendingCleanups(t, db, "hb-cred") != 0 {
		t.Fatal("a finished removal was kept")
	}
}

// The status probe after a failed exec shares the removal's deadline: a
// wedged daemon cannot stretch the request past it.
func TestCredentialDelete_StatusProbeKeepsTheDeadline(t *testing.T) {
	shortReconcileDeadline(t)
	db := setupTestDB(t)
	wsID, credID, userID := seedDeletableCred(t, db)
	ctr := newSwitchableCtr()
	ctr.set(errors.New("exec create failed"), nil, nil)
	ctr.statusHangs = true
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(ctr)

	start := time.Now()
	wantUnfinished(t, deleteCredential(t, h, wsID, userID, credID))
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("DELETE took %v with a 300ms deadline", waited)
	}
}

func secretFilesFor(credID, envVar string) credentialFiles {
	return credentialFiles{credentialID: credID, targets: []credentialFileTarget{{
		agentSlug: "writer", crewID: "crew-rec", crewSlug: "recrew", envVar: envVar, credType: "SECRET",
	}}}
}

// blockingCtr records each removal script and can hold an exec until the test
// lets it finish.
type blockingCtr struct {
	*mockContainerExec
	mu      sync.Mutex
	scripts []string
	entered chan struct{}
	release chan struct{}
}

func (c *blockingCtr) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.mu.Lock()
	c.scripts = append(c.scripts, cfg.Cmd[2])
	entered, release := c.entered, c.release
	c.entered, c.release = nil, nil
	c.mu.Unlock()
	if entered != nil {
		close(entered)
		<-release
	}
	return c.mockContainerExec.Exec(ctx, cfg)
}

func (c *blockingCtr) lastScript() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.scripts) == 0 {
		return ""
	}
	return c.scripts[len(c.scripts)-1]
}

// A second withdrawal that records different paths adds to the first; it does
// not replace it.
func TestRecordCredentialRemovals_KeepsEarlierPaths(t *testing.T) {
	db := setupTestDB(t)
	_, credID, _ := seedDeletableCred(t, db)
	ctr := &blockingCtr{mockContainerExec: &mockContainerExec{}}
	for _, envVar := range []string{"GH_TOKEN", "RENAMED_TOKEN"} {
		if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", secretFilesFor(credID, envVar), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runCredentialRemovals(t.Context(), db, newTestLogger(), ctr, credID); err != nil {
		t.Fatal(err)
	}
	script := ctr.lastScript()
	for _, want := range []string{"'/secrets/writer/GH_TOKEN'", "'/secrets/writer/RENAMED_TOKEN'"} {
		if !strings.Contains(script, want) {
			t.Errorf("removal does not reach %s: %s", want, script)
		}
	}
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("finished items were kept")
	}
}

// A removal that loaded its items before a newer item was recorded drops only
// what it ran: the newer item stays pending and the next removal runs it.
func TestRunCredentialRemovals_DoesNotConfirmNewerWork(t *testing.T) {
	db := setupTestDB(t)
	_, credID, _ := seedDeletableCred(t, db)
	ctr := &blockingCtr{mockContainerExec: &mockContainerExec{}, entered: make(chan struct{}), release: make(chan struct{})}
	entered, release := ctr.entered, ctr.release
	if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", secretFilesFor(credID, "GH_TOKEN"), nil); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := runCredentialRemovals(t.Context(), db, newTestLogger(), ctr, credID)
		done <- err
	}()
	<-entered // A has loaded its items and is executing them.
	// B records new work, as DELETE does in its transaction before it takes
	// the removal hold.
	if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", secretFilesFor(credID, "NEWER_TOKEN"), nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ctr.lastScript(), "NEWER_TOKEN") {
		t.Fatal("A ran B's item although it loaded before B recorded it; the test does not interleave")
	}
	if n := pendingCleanups(t, db, credID); n != 1 {
		t.Fatalf("pending items after A = %d, want B's 1 still pending", n)
	}

	// The crew's next start (or B's own removal) runs B's item.
	if err := CrewCredentialRemovalGate(db, ctr, newTestLogger())(t.Context(), "crew-rec", "c1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ctr.lastScript(), "'/secrets/writer/NEWER_TOKEN'") {
		t.Fatalf("B's item was not run: %s", ctr.lastScript())
	}
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("B's item was kept after it ran")
	}
}

// The gate loads a credential's items only under its removal hold and looks
// again until nothing is pending, so an item recorded while it ran is run
// before the start is allowed.
func TestCrewCredentialRemovalGate_RunsItemsRecordedWhileItRan(t *testing.T) {
	db := setupTestDB(t)
	_, credID, _ := seedDeletableCred(t, db)
	ctr := &blockingCtr{mockContainerExec: &mockContainerExec{}, entered: make(chan struct{}), release: make(chan struct{})}
	entered, release := ctr.entered, ctr.release
	if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", secretFilesFor(credID, "GH_TOKEN"), nil); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- CrewCredentialRemovalGate(db, ctr, newTestLogger())(t.Context(), "crew-rec", "c1") }()
	<-entered
	if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", secretFilesFor(credID, "NEWER_TOKEN"), nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("the gate allowed the start with an item still pending")
	}
	if !strings.Contains(ctr.lastScript(), "'/secrets/writer/NEWER_TOKEN'") {
		t.Fatalf("the newer item was not run: %s", ctr.lastScript())
	}
}

// hookCtr runs onExec on every removal exec, after recording its script.
type hookCtr struct {
	*mockContainerExec
	mu      sync.Mutex
	scripts []string
	onExec  func(n int)
}

func (c *hookCtr) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.mu.Lock()
	c.scripts = append(c.scripts, cfg.Cmd[2])
	n := len(c.scripts)
	c.mu.Unlock()
	if c.onExec != nil {
		c.onExec(n)
	}
	return c.mockContainerExec.Exec(ctx, cfg)
}

// A queue longer than one batch drains in batches; each exec carries only its
// own items, and each confirmation drops only the ids that exec ran.
func TestRunCredentialRemovals_DrainsALongQueueInBatches(t *testing.T) {
	db := setupTestDB(t)
	_, credID, _ := seedDeletableCred(t, db)
	const total = 2*removalBatchItems + 20
	ctr := &hookCtr{mockContainerExec: &mockContainerExec{}}
	for i := range total {
		if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", secretFilesFor(credID, fmt.Sprintf("TOKEN_%03d", i)), nil); err != nil {
			t.Fatal(err)
		}
	}
	var pendingAtExec []int
	ctr.onExec = func(int) { pendingAtExec = append(pendingAtExec, pendingCleanups(t, db, credID)) }

	if _, err := runCredentialRemovals(t.Context(), db, newTestLogger(), ctr, credID); err != nil {
		t.Fatal(err)
	}
	if len(ctr.scripts) != 3 {
		t.Fatalf("%d execs, want 3 batches", len(ctr.scripts))
	}
	// Before each exec, exactly the earlier batches are confirmed.
	if want := []int{total, total - removalBatchItems, total - 2*removalBatchItems}; fmt.Sprint(pendingAtExec) != fmt.Sprint(want) {
		t.Fatalf("pending before each exec = %v, want %v", pendingAtExec, want)
	}
	for b, script := range ctr.scripts {
		first, last := b*removalBatchItems, min((b+1)*removalBatchItems, total)-1
		if !strings.Contains(script, fmt.Sprintf("/TOKEN_%03d'", first)) || !strings.Contains(script, fmt.Sprintf("/TOKEN_%03d'", last)) {
			t.Errorf("batch %d does not carry items %d..%d", b, first, last)
		}
		if b+1 < len(ctr.scripts) && strings.Contains(script, fmt.Sprintf("/TOKEN_%03d'", last+1)) {
			t.Errorf("batch %d carries item %d of the next batch", b, last+1)
		}
	}
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("items left after the queue drained")
	}
}

// The gate refuses on its pass limit only when something is still pending.
func TestCrewCredentialRemovalGate_PassLimitRefusesOnlyWhatIsLeft(t *testing.T) {
	for _, tc := range []struct {
		name     string
		addsUpTo int // execs that record one more item while they run
		wantErr  bool
	}{
		{"last pass empties the queue", crewGatePasses - 1, false},
		{"items remain after the last pass", crewGatePasses, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			_, credID, _ := seedDeletableCred(t, db)
			ctr := &hookCtr{mockContainerExec: &mockContainerExec{}}
			ctr.onExec = func(n int) {
				if n <= tc.addsUpTo {
					if err := recordCredentialRemovals(context.Background(), db, ctr, "ws", secretFilesFor(credID, fmt.Sprintf("NEXT_%d", n)), nil); err != nil {
						t.Error(err)
					}
				}
			}
			if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", secretFilesFor(credID, "GH_TOKEN"), nil); err != nil {
				t.Fatal(err)
			}
			err := CrewCredentialRemovalGate(db, ctr, newTestLogger())(t.Context(), "crew-rec", "c1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("gate err = %v, want error %v (execs %d)", err, tc.wantErr, len(ctr.scripts))
			}
			if len(ctr.scripts) != crewGatePasses {
				t.Errorf("%d execs, want one per pass (%d)", len(ctr.scripts), crewGatePasses)
			}
			want := 0
			if tc.wantErr {
				want = 1
			}
			if n := pendingCleanups(t, db, credID); n != want {
				t.Errorf("pending after the gate = %d, want %d", n, want)
			}
		})
	}
}

// bigItemFiles is one removal item reaching n agents of one crew, so its
// paths together far exceed what one command may carry.
func bigItemFiles(credID string, n int) credentialFiles {
	files := credentialFiles{credentialID: credID}
	for i := range n {
		files.targets = append(files.targets, credentialFileTarget{
			agentSlug: fmt.Sprintf("agent-%04d-with-a-fairly-long-slug", i), crewID: "crew-rec",
			crewSlug: "recrew", envVar: "GH_TOKEN", credType: "SECRET",
		})
	}
	return files
}

// One item too large for a single command runs as several commands, each
// within the cap and together removing every path, and is then confirmed.
func TestRunCredentialRemovals_SplitsAnItemTooLargeForOneCommand(t *testing.T) {
	db := setupTestDB(t)
	_, credID, _ := seedDeletableCred(t, db)
	const agents = 4000
	ctr := &hookCtr{mockContainerExec: &mockContainerExec{}}
	if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", bigItemFiles(credID, agents), nil); err != nil {
		t.Fatal(err)
	}
	if n := pendingCleanups(t, db, credID); n != 1 {
		t.Fatalf("recorded %d items, want 1", n)
	}
	if _, err := runCredentialRemovals(t.Context(), db, newTestLogger(), ctr, credID); err != nil {
		t.Fatal(err)
	}
	if len(ctr.scripts) < 3 {
		t.Fatalf("%d commands, want the item split into several", len(ctr.scripts))
	}
	seen := map[int]int{}
	for i, script := range ctr.scripts {
		if len(script) > removalCommandBytes {
			t.Errorf("command %d is %d bytes, over the %d cap", i, len(script), removalCommandBytes)
		}
		if !strings.HasSuffix(script, "exit $rc") {
			t.Errorf("command %d does not report its own result", i)
		}
		for a := range agents {
			if strings.Contains(script, fmt.Sprintf("/agent-%04d-with-a-fairly-long-slug/GH_TOKEN'", a)) {
				seen[a]++
			}
		}
	}
	for a := range agents {
		if seen[a] != 1 {
			t.Fatalf("agent %d removed by %d commands, want exactly 1", a, seen[a])
		}
	}
	if n := pendingCleanups(t, db, credID); n != 0 {
		t.Fatalf("pending after every part ran = %d, want 0", n)
	}
}

// failPartCtr fails the exec numbered failAt (1-based) and records every
// command it is given.
type failPartCtr struct {
	*mockContainerExec
	mu      sync.Mutex
	scripts []string
	failAt  int
}

func (c *failPartCtr) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.mu.Lock()
	c.scripts = append(c.scripts, cfg.Cmd[2])
	fail := len(c.scripts) == c.failAt
	c.mu.Unlock()
	if fail {
		return nil, errors.New("exec refused")
	}
	return c.mockContainerExec.Exec(ctx, cfg)
}

// When a middle part of a split item fails, the item stays pending; a retry
// runs it again in full and only then confirms it.
func TestRunCredentialRemovals_FailedMiddlePartKeepsTheItem(t *testing.T) {
	db := setupTestDB(t)
	_, credID, _ := seedDeletableCred(t, db)
	prev := removalCommandBytes
	removalCommandBytes = 2 << 10
	t.Cleanup(func() { removalCommandBytes = prev })

	ctr := &failPartCtr{mockContainerExec: &mockContainerExec{}, failAt: 2}
	if err := recordCredentialRemovals(t.Context(), db, ctr, "ws", bigItemFiles(credID, 120), nil); err != nil {
		t.Fatal(err)
	}
	parts := len(removalCommands(func() []string {
		var p []string
		for _, cr := range planCrewRemovals(newTestLogger(), ctr, bigItemFiles(credID, 120), nil) {
			p = append(p, cr.paths...)
		}
		return p
	}(), removalCommandBytes))
	if parts < 3 {
		t.Fatalf("item splits into %d parts, want at least 3 so part 2 is a middle one", parts)
	}

	if _, err := runCredentialRemovals(t.Context(), db, newTestLogger(), ctr, credID); err == nil {
		t.Fatal("a failed part reported success")
	}
	if len(ctr.scripts) != 2 {
		t.Fatalf("%d parts ran, want the run to stop at the failed part 2", len(ctr.scripts))
	}
	if n := pendingCleanups(t, db, credID); n != 1 {
		t.Fatalf("pending after the failed part = %d, want the item kept", n)
	}

	ctr.mu.Lock()
	ctr.scripts, ctr.failAt = nil, 0
	ctr.mu.Unlock()
	if _, err := runCredentialRemovals(t.Context(), db, newTestLogger(), ctr, credID); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(ctr.scripts) != parts {
		t.Fatalf("retry ran %d parts, want all %d", len(ctr.scripts), parts)
	}
	for i, s := range ctr.scripts {
		if len(s) > removalCommandBytes {
			t.Errorf("retry part %d is %d bytes, over the cap", i, len(s))
		}
	}
	if n := pendingCleanups(t, db, credID); n != 0 {
		t.Fatalf("pending after the retry = %d, want 0", n)
	}
}

func TestCredentialPolicyCleanupTransaction(t *testing.T) {
	for _, policy := range []string{"revocation", "allowed_hosts"} {
		t.Run(policy, func(t *testing.T) {
			shortReconcileDeadline(t)
			db, wsID, ownerID := seedHostBoundRig(t, "restricted", `["api.github.com"]`, "[]")
			const id = "hb-cred"
			ctr := newSwitchableCtr()
			apply := func() *httptest.ResponseRecorder {
				if policy == "allowed_hosts" {
					h := NewCredentialHandler(db, newTestLogger())
					h.SetContainer(ctr)
					return hostsPut(t, h, ownerID, wsID, AuthKindSession, nil, "", `{"allowed_hosts":["other.example.test"]}`, nil)
				}
				h := NewInternalHandler(db, "tok", newTestLogger())
				h.SetContainer(ctr)
				req := httptest.NewRequest("PATCH", "/api/v1/internal/credentials/"+id, strings.NewReader(`{"status":"REVOKED"}`))
				req.SetPathValue("credentialId", id)
				rr := httptest.NewRecorder()
				h.UpdateCredentialStatus(rr, req)
				return rr
			}
			readPolicy := func() (string, string) {
				var status, hosts string
				if err := db.QueryRow("SELECT status,allowed_hosts FROM credentials WHERE id=?", id).Scan(&status, &hosts); err != nil {
					t.Fatal(err)
				}
				return status, hosts
			}
			status, hosts := readPolicy()
			execOrFatal(t, db, `CREATE TRIGGER reject_cleanup BEFORE INSERT ON credential_file_cleanups BEGIN SELECT RAISE(ABORT,'test failure'); END`)
			if rr := apply(); rr.Code != http.StatusInternalServerError {
				t.Fatalf("queue failure: %d %s", rr.Code, rr.Body.String())
			}
			if gotStatus, gotHosts := readPolicy(); gotStatus != status || gotHosts != hosts {
				t.Fatalf("policy changed after rollback: %s %s", gotStatus, gotHosts)
			}
			execOrFatal(t, db, "DROP TRIGGER reject_cleanup")

			release, err := orchestrator.HoldCredentialDelivery(t.Context(), []string{id})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
			rr := apply()
			if policy == "revocation" {
				wantUnfinished(t, rr)
			} else {
				var response allowedHostsResponse
				if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &response) != nil || response.FilesRemoved == nil || *response.FilesRemoved {
					t.Fatalf("lock timeout: %d %s", rr.Code, rr.Body.String())
				}
			}
			gotStatus, gotHosts := readPolicy()
			if (policy == "revocation" && gotStatus != "REVOKED") || (policy == "allowed_hosts" && gotHosts != `["other.example.test"]`) {
				t.Fatalf("missing committed policy: %s %s", gotStatus, gotHosts)
			}
			if ctr.execCount() != 0 || pendingCleanups(t, db, id) != 1 {
				t.Fatal("expected queued cleanup while delivery holds the lock")
			}
			release()
			var path string
			if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			gate := CrewCredentialRemovalGate(reopened, ctr, newTestLogger())
			for range 2 {
				if err := gate(t.Context(), "hb-crew", "restarted-container"); err != nil {
					t.Fatal(err)
				}
			}
			if pendingCleanups(t, reopened, id) != 0 || ctr.execCount() != 1 {
				t.Fatal("restart did not complete the removal exactly once")
			}
		})
	}
}

// A DELETE on an installation without a container provider still records
// the removal, so the crew's next start with a provider removes the file.
func TestCredentialDelete_WithoutProviderRecordsTheRemoval(t *testing.T) {
	db := setupTestDB(t)
	wsID, credID, userID := seedDeletableCred(t, db)
	root := t.TempDir()
	secret := filepath.Join(root, "secrets", "writer", "run-1", "GH_TOKEN")
	if err := os.MkdirAll(filepath.Dir(secret), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("old value"), 0o400); err != nil {
		t.Fatal(err)
	}
	h := NewCredentialHandler(db, newTestLogger())

	wantDeferred(t, deleteCredential(t, h, wsID, userID, credID), 1)
	if pendingCleanups(t, db, credID) != 1 {
		t.Fatal("a DELETE without a container provider recorded no removal")
	}

	ctr := &fsCtr{mockContainerExec: &mockContainerExec{}, root: root}
	ctr.setRunning(true)
	if err := CrewCredentialRemovalGate(db, ctr, newTestLogger())(t.Context(), "crew-rec", "started-container"); err != nil {
		t.Fatalf("gate: %v", err)
	}
	if _, err := os.Stat(secret); !os.IsNotExist(err) {
		t.Fatalf("the deleted credential is readable after the next start: %v", err)
	}
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("a finished removal was kept")
	}
}

// Removing the files is not enough: until the queue drops the finished
// items, the DELETE must not report the removal as done.
func TestCredentialDelete_UnconfirmedQueueDropIsUnfinished(t *testing.T) {
	for name, action := range map[string]string{"abort": "RAISE(ABORT, 'blocked')", "ignore": "RAISE(IGNORE)"} {
		t.Run(name, func(t *testing.T) { testUnconfirmedQueueDrop(t, action) })
	}
}

func testUnconfirmedQueueDrop(t *testing.T, action string) {
	db := setupTestDB(t)
	wsID, credID, userID := seedDeletableCred(t, db)
	ctr := &fsCtr{mockContainerExec: &mockContainerExec{}, root: t.TempDir()}
	ctr.setRunning(true)
	h := NewCredentialHandler(db, newTestLogger())
	h.SetContainer(ctr)
	if _, err := db.Exec(`CREATE TRIGGER block_cleanup_drop BEFORE DELETE ON credential_file_cleanups
		BEGIN SELECT ` + action + `; END`); err != nil {
		t.Fatal(err)
	}

	wantUnfinished(t, deleteCredential(t, h, wsID, userID, credID))
	if pendingCleanups(t, db, credID) != 1 {
		t.Fatal("the recorded removal must stay pending")
	}

	if _, err := db.Exec(`DROP TRIGGER block_cleanup_drop`); err != nil {
		t.Fatal(err)
	}
	wantDeferred(t, deleteCredential(t, h, wsID, userID, credID), 0)
	if pendingCleanups(t, db, credID) != 0 {
		t.Fatal("the repeated DELETE did not confirm the removal")
	}
}
