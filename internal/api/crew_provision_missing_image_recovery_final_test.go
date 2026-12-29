package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// A crew whose selected environment image is not on the host (a recovered
// instance on a clean host) is refused with 409 and a sentence that says
// what to do, not a bare 500.
func TestProvisionTrigger_MissingSelectedEnvironmentIs409(t *testing.T) {
	h, wsID, crewID := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:22.04"}`)
	ref := "sha256:" + strings.Repeat("b", 64)
	if _, err := h.db.Exec(`UPDATE crews SET cached_image=? WHERE id=?`, ref, crewID); err != nil {
		t.Fatal(err)
	}
	resourcelifecycle.Images(h.db).SetReferenceProtector(imageProtectionFunc(func(context.Context, []resourcelifecycle.ImageReference) (map[string]string, error) {
		return nil, fmt.Errorf("selected environment %q unavailable; restore its image or explicitly rebuild: %w", ref, cerrdefs.ErrNotFound)
	}))
	req := httptest.NewRequest("POST", "/x", nil)
	req.SetPathValue("crewId", crewID)
	req = withWorkspaceUser(req, "test-user-id", wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.ProvisionTrigger(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, "restore its image or explicitly rebuild") || !strings.Contains(body, ref) {
		t.Fatalf("409 does not say what to do: %s", body)
	}
	// The chat asks through the same call and must recognise the refusal.
	if _, err := h.EnqueueForCrew(t.Context(), crewID, wsID); !errors.Is(err, chatbridge.ErrEnvironmentMissing) {
		t.Fatalf("EnqueueForCrew = %v, want ErrEnvironmentMissing", err)
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.jobs) != 0 {
		t.Fatal("a missing selected image started a build")
	}
}

// Any other protection failure stays an internal error.
func TestProvisionTrigger_OtherProtectionFailureStays500(t *testing.T) {
	h, wsID, crewID := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:22.04"}`)
	if _, err := h.db.Exec(`UPDATE crews SET cached_image=? WHERE id=?`, "sha256:"+strings.Repeat("c", 64), crewID); err != nil {
		t.Fatal(err)
	}
	resourcelifecycle.Images(h.db).SetReferenceProtector(imageProtectionFunc(func(context.Context, []resourcelifecycle.ImageReference) (map[string]string, error) {
		return nil, fmt.Errorf("engine timed out")
	}))
	req := httptest.NewRequest("POST", "/x", nil)
	req.SetPathValue("crewId", crewID)
	req = withWorkspaceUser(req, "test-user-id", wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.ProvisionTrigger(rr, req)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%s", rr.Code, rr.Body.String())
	}
}
