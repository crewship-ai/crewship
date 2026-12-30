package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

func TestProvisionRebuildConflictPreservesWorkingCache(t *testing.T) {
	h, wsID, crewID := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:22.04"}`)
	if _, err := h.db.Exec(`UPDATE crews SET cached_image = 'crewship-cache:previous', config_hash = 'previous' WHERE id = ?`, crewID); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.jobs[crewID] = &ProvisionJob{CrewID: crewID, Status: "running"}
	h.mu.Unlock()
	req := httptest.NewRequest("POST", "/x", nil)
	req.SetPathValue("crewId", crewID)
	req = withWorkspaceUser(req, "test-user-id", wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.ProvisionRebuild(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var image, hash string
	if err := h.db.QueryRow(`SELECT cached_image, config_hash FROM crews WHERE id = ?`, crewID).Scan(&image, &hash); err != nil {
		t.Fatal(err)
	}
	if image != "crewship-cache:previous" || hash != "previous" {
		t.Fatalf("rejected rebuild erased cache: %q %q", image, hash)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.jobs[crewID].forceRebuild {
		t.Fatal("a rebuild must not mutate an admitted job")
	}
}

func TestProvisionRebuildAdmitsForcedJob(t *testing.T) {
	h, wsID, crewID := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:22.04"}`)
	req := httptest.NewRequest("POST", "/x", nil)
	req.SetPathValue("crewId", crewID)
	req = withWorkspaceUser(req, "test-user-id", wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.ProvisionRebuild(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	job := h.jobs[crewID]
	if job == nil || !job.forceRebuild {
		t.Fatal("explicit rebuild did not carry cache bypass into the admitted job")
	}
}

func waitingFollowUp(t *testing.T, cfg string) (*ProvisioningHandler, string, string) {
	t.Helper()
	h, ws, id := covProvRig(t, &covCommitClient{}, cfg)
	prev := &ProvisionJob{CrewID: id, Status: "completed"}
	h.jobs[id] = prev
	h.rateLimiter.running[ws] = ratelimitcfg.Int(ratelimitcfg.KeyProvMaxConcurrentWS)
	h.prepareLatestCrew(id, ws, `{"image":"old"}`, "", "", prev)
	return h, ws, id
}

func finishFollowUp(t *testing.T, h *ProvisioningHandler, ws, id string) *ProvisionJob {
	t.Helper()
	h.rateLimiter.release(ws)
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("follow-up did not drain")
	}
	job := h.jobs[id]
	if job.Status != "completed" || len(h.rateLimiter.recentStarts[ws]) != 1 {
		t.Fatalf("want one successful start: %s %s starts=%d", job.Status, job.Error, len(h.rateLimiter.recentStarts[ws]))
	}
	return job
}

func TestProvisionRebuildWaitingForCapacity(t *testing.T) {
	h, ws, id := waitingFollowUp(t, `{"image":"ubuntu:22.04"}`)
	req := httptest.NewRequest("POST", "/x", nil)
	req.SetPathValue("crewId", id)
	rr := httptest.NewRecorder()
	h.ProvisionRebuild(rr, withWorkspaceUser(req, "test-user-id", ws, "OWNER"))
	if rr.Code != http.StatusAccepted || !strings.Contains(rr.Body.String(), `"status":"pending"`) {
		t.Errorf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !finishFollowUp(t, h, ws, id).forceRebuild {
		t.Fatal("lost cache bypass")
	}
}

func TestProvisionWaitingReloadsDefinition(t *testing.T) {
	h, ws, id := waitingFollowUp(t, `{invalid`)
	const fixed = `{"image":"ubuntu:24.04"}`
	if _, err := h.db.Exec("UPDATE crews SET devcontainer_config=? WHERE id=?", fixed, id); err != nil {
		t.Fatal(err)
	}
	if res, err := h.EnqueueForCrew(context.Background(), id, ws); err != nil || !res.AlreadyRunning {
		t.Fatalf("coalesce: %+v %v", res, err)
	}
	job := finishFollowUp(t, h, ws, id)
	if job.builtDefinition == nil || job.builtDefinition.Config != fixed {
		t.Fatal("wrong definition")
	}
}

func TestProvisionStopAfterSlotAcquired(t *testing.T) {
	const cfg = `{"image":"ubuntu:22.04"}`
	h, ws, id := covProvRig(t, &covCommitClient{}, cfg)
	job := covJob(id)
	h.jobs[id] = job
	if err := h.rateLimiter.tryAcquire(ws); err != nil {
		t.Fatal(err)
	}
	h.Stop()
	h.runProvisioning(id, ws, cfg, "", "", job)
	if job.Status != "failed" || !strings.Contains(job.Error, "it was stopped before it finished") || h.rateLimiter.running[ws] != 0 {
		t.Fatalf("status=%s err=%s slots=%d", job.Status, job.Error, h.rateLimiter.running[ws])
	}
}
