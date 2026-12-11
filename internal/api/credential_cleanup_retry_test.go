package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func (c *switchableCtr) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status, c.statErr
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
		{"gone", nil, fmt.Errorf("inspect: %w", provider.ErrContainerNotFound), http.StatusOK},
		{"stopped", &provider.ContainerStatus{State: "stopped"}, nil, http.StatusOK},
		{"running", &provider.ContainerStatus{State: "running"}, nil, http.StatusServiceUnavailable},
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
