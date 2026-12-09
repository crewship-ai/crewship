package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// A crew restored while deleted keeps the selection of an environment that
// image reclaim already removed. Once revived, starting it without a build
// is refused, and a rebuild replaces the missing environment.
func TestRevivedCrewWithoutItsEnvironmentRebuilds(t *testing.T) {
	h, ws, crew := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:22.04"}`)
	gone := "sha256:" + strings.Repeat("e", 64)
	if _, err := h.db.Exec(`UPDATE crews SET cached_image=?, deleted_at=NULL WHERE id=?`, gone, crew); err != nil {
		t.Fatal(err)
	}
	resourcelifecycle.Images(h.db).SetReferenceProtector(imageProtectionFunc(func(_ context.Context, refs []resourcelifecycle.ImageReference) (map[string]string, error) {
		for _, ref := range refs {
			if ref.Ref == gone && ref.Required {
				return nil, errors.New("selected environment unavailable")
			}
		}
		return nil, nil
	}))
	if _, err := h.EnqueueForCrew(t.Context(), crew, ws); err == nil {
		t.Fatal("revived crew started on a missing environment without a build")
	}

	req := httptest.NewRequest("POST", "/x", nil)
	req.SetPathValue("crewId", crew)
	req = withWorkspaceUser(req, "test-user-id", ws, "OWNER")
	rr := httptest.NewRecorder()
	h.ProvisionRebuild(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("rebuild of a revived crew = %d: %s", rr.Code, rr.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.RLock()
		job := h.jobs[crew]
		status, jobErr := job.Status, job.Error
		h.mu.RUnlock()
		if status == "completed" {
			break
		}
		if status == "failed" || time.Now().After(deadline) {
			t.Fatalf("rebuild did not complete: %s %s", status, jobErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	var selected string
	if err := h.db.QueryRow(`SELECT COALESCE(cached_image,'') FROM crews WHERE id=?`, crew).Scan(&selected); err != nil {
		t.Fatal(err)
	}
	if selected == gone {
		t.Fatal("rebuild left the crew on the missing environment")
	}
}
