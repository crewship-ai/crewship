package api

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"github.com/moby/moby/client"
)

type changingBuildClient struct {
	covCommitClient
	onList func()
}

func (c *changingBuildClient) ImageList(ctx context.Context, opts client.ImageListOptions) (client.ImageListResult, error) {
	c.onList()
	return c.covCommitClient.ImageList(ctx, opts)
}

func TestProvisioningConvergesAfterDefinitionChangesWithoutFailingPendingMessage(t *testing.T) {
	const oldConfig = `{"image":"ubuntu:22.04"}`
	const newConfig = `{"image":"ubuntu:24.04"}`
	h, wsID, crewID, _ := resumeTestRig(t, oldConfig)
	resumer := newFakeChatResumer()
	h.chatResumer = resumer
	job := covJob(crewID)
	h.jobs[crewID] = job
	h.rateLimiter.running[wsID] = 1
	if _, err := h.db.Exec(`UPDATE crews SET cached_image='previous' WHERE id=?`, crewID); err != nil {
		t.Fatal(err)
	}
	h.AttachPendingMessage(crewID, chatbridge.PendingChatMessage{UserID: "user-1", ChatID: "chat-1", Content: "keep waiting"})
	attempts := 0
	fake := &changingBuildClient{}
	fake.onList = func() {
		attempts++
		if attempts == 1 {
			if _, err := h.db.Exec(`UPDATE crews SET devcontainer_config=? WHERE id=?`, newConfig, crewID); err != nil {
				t.Fatal(err)
			}
		} else {
			if resumer.callCount() != 0 || len(job.Pending) != 1 {
				t.Fatal("superseded build completed or failed the pending message")
			}
			var selected string
			if err := h.db.QueryRow(`SELECT cached_image FROM crews WHERE id=?`, crewID).Scan(&selected); err != nil || selected != "previous" {
				t.Fatalf("stale build changed selection: %q %v", selected, err)
			}
		}
	}
	h.provisioner = devcontainer.NewProvisioner(fake, nil, nil, newTestLogger())
	h.runProvisioning(crewID, wsID, oldConfig, "", "", job)
	if job.Status != "completed" || attempts != 2 {
		t.Fatalf("status=%s error=%s attempts=%d", job.Status, job.Error, attempts)
	}
	h.prepareLatestCrew(crewID, wsID, oldConfig, "", "", job)
	if h.jobs[crewID] != job {
		t.Fatal("successful convergence unnecessarily enqueued another build")
	}
	if h.rateLimiter.running[wsID] != 0 {
		t.Fatal("build slot leaked")
	}
	select {
	case call := <-resumer.called:
		if call.content != "keep waiting" {
			t.Fatalf("wrong pending message: %+v", call)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending message did not resume after current build")
	}
	if resumer.callCount() != 1 {
		t.Fatal("pending message resumed more than once")
	}
}

func TestProvisioningContinuousEditsHaveBoundedRetries(t *testing.T) {
	const initial = `{"image":"ubuntu:22.04"}`
	h, wsID, crewID, _ := resumeTestRig(t, initial)
	job := covJob(crewID)
	h.jobs[crewID] = job
	h.rateLimiter.running[wsID] = 1
	attempts := 0
	fake := &changingBuildClient{}
	fake.onList = func() {
		attempts++
		next := fmt.Sprintf(`{"image":"ubuntu:edit-%d"}`, attempts)
		if _, err := h.db.Exec(`UPDATE crews SET devcontainer_config=? WHERE id=?`, next, crewID); err != nil {
			t.Fatal(err)
		}
	}
	h.provisioner = devcontainer.NewProvisioner(fake, nil, nil, newTestLogger())
	h.runProvisioning(crewID, wsID, initial, "", "", job)
	if job.Status != "failed" || !strings.Contains(job.Error, "kept changing") || attempts != 8 {
		t.Fatalf("unbounded or wrong termination: attempts=%d status=%s error=%s", attempts, job.Status, job.Error)
	}
	if h.rateLimiter.running[wsID] != 0 {
		t.Fatal("build slot leaked")
	}
}

func TestProvisioningFirstMessageWaitsForCapacity(t *testing.T) {
	h, ws, crew, _ := resumeTestRig(t, skipCfg)
	resumer := newFakeChatResumer()
	h.chatResumer = resumer
	limit := ratelimitcfg.Int(ratelimitcfg.KeyProvMaxConcurrentWS)
	h.rateLimiter.running[ws] = limit

	// Follow the first chat send: enqueue, attach, then end the request.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result, err := h.EnqueueForCrew(ctx, crew, ws)
	if err != nil || !result.Started || result.Status != "pending" {
		t.Fatalf("first build should wait at capacity: %+v, %v", result, err)
	}
	msg := chatbridge.PendingChatMessage{UserID: "user-1", ChatID: "chat-1", Content: "first message"}
	msg.Opts.UserMessagePersisted = true
	if !h.AttachPendingMessage(crew, msg) {
		t.Fatal("no job for the first message")
	}
	cancel()
	if duplicate, err := h.EnqueueForCrew(t.Context(), crew, ws); err != nil || !duplicate.AlreadyRunning || duplicate.Status != "pending" {
		t.Errorf("repeat request should join the pending build: %+v, %v", duplicate, err)
	}

	req := httptest.NewRequest("GET", "/x", nil)
	req.SetPathValue("crewId", crew)
	rr := httptest.NewRecorder()
	h.ProvisionStatus(rr, withWorkspaceUser(req, "user-1", ws, "OWNER"))
	if !strings.Contains(rr.Body.String(), "Waiting for") {
		t.Errorf("missing visible wait reason: %s", rr.Body)
	}
	h.rateLimiter.mu.Lock()
	if h.rateLimiter.running[ws] != limit || len(h.rateLimiter.recentStarts[ws]) != 0 {
		t.Error("a waiting build consumed capacity")
	}
	h.rateLimiter.mu.Unlock()
	h.rateLimiter.release(ws)
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("first build did not drain")
	}
	if h.jobs[crew].Status != "completed" || h.rateLimiter.running[ws] != limit-1 || len(h.rateLimiter.recentStarts[ws]) != 1 {
		t.Fatalf("expected one build and only its own slot released: %+v", h.jobs[crew])
	}
	if resumer.callCount() != 1 {
		t.Fatalf("resumed %d times", resumer.callCount())
	}
	if got := <-resumer.called; got.content != msg.Content || !got.opts.UserMessagePersisted {
		t.Fatalf("lost saved message on resume: %+v", got)
	}
}

func TestProvisioningFirstMessageStopsWhileStartBudgetIsFull(t *testing.T) {
	h, ws, crew, _ := resumeTestRig(t, skipCfg)
	limit := ratelimitcfg.Int(ratelimitcfg.KeyProvMaxStartsPerMin)
	for range limit {
		h.rateLimiter.recentStarts[ws] = append(h.rateLimiter.recentStarts[ws], time.Now())
	}
	res, err := h.EnqueueForCrew(t.Context(), crew, ws)
	if err != nil || res.Status != "pending" {
		t.Fatalf("first build should wait for the start budget: %+v, %v", res, err)
	}
	h.Stop()
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("pending first build did not stop")
	}
	if h.jobs[crew].Status != "failed" || h.rateLimiter.running[ws] != 0 || len(h.rateLimiter.recentStarts[ws]) != limit {
		t.Fatal("shutdown should cancel the pending build without taking a slot")
	}
}

func TestProvisioningLatestWaitsForCapacity(t *testing.T) {
	h, ws, id := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:24.04"}`)
	previous := &ProvisionJob{CrewID: id, Status: "completed"}
	h.jobs[id] = previous
	h.rateLimiter.running[ws] = ratelimitcfg.Int(ratelimitcfg.KeyProvMaxConcurrentWS)
	h.prepareLatestCrew(id, ws, `{"image":"ubuntu:22.04"}`, "", "", previous)
	h.mu.RLock()
	queued := h.jobs[id] != previous && h.jobs[id].Status == "pending"
	h.mu.RUnlock()
	if !queued {
		t.Fatal("updated definition lost while workspace at capacity")
	}
	res, err := h.EnqueueForCrew(context.Background(), id, ws)
	if err != nil || !res.AlreadyRunning || res.Status != "pending" {
		t.Errorf("duplicate: %+v %v", res, err)
	}
	h.rateLimiter.mu.Lock()
	h.rateLimiter.running[ws] = 0
	h.rateLimiter.mu.Unlock()
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("build did not drain")
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if j := h.jobs[id]; j.Status != "completed" || len(h.rateLimiter.recentStarts[ws]) != 1 {
		t.Fatalf("expected one successful build, got %s %s", j.Status, j.Error)
	}
}

func TestProvisioningLatestIndependentCrewsStopWhileRateLimited(t *testing.T) {
	h, ws, first := covProvRig(t, &covCommitClient{}, `{"image":"ubuntu:24.04"}`)
	second := seedCrewRow(t, h.db, "crew-other", ws, "Other", "other")
	ids := []string{first, second}
	for range ratelimitcfg.Int(ratelimitcfg.KeyProvMaxStartsPerMin) {
		h.rateLimiter.recentStarts[ws] = append(h.rateLimiter.recentStarts[ws], time.Now())
	}
	for _, id := range ids {
		h.jobs[id] = &ProvisionJob{CrewID: id, Status: "completed"}
	}
	for _, id := range ids {
		h.mu.RLock()
		previous := h.jobs[id]
		h.mu.RUnlock()
		h.prepareLatestCrew(id, ws, `{"image":"old"}`, "", "", previous)
	}
	h.mu.RLock()
	for _, id := range ids {
		if job := h.jobs[id]; job.Status != "pending" {
			t.Errorf("%s status %s, want pending", id, job.Status)
		}
	}
	h.mu.RUnlock()
	h.Stop()
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("pending builds did not stop")
	}
	for _, id := range ids {
		if job := h.jobs[id]; job.Status != "failed" || !strings.Contains(job.Error, "canceled") {
			t.Errorf("%s: %s %s", id, job.Status, job.Error)
		}
	}
	if h.rateLimiter.running[ws] != 0 {
		t.Fatal("acquired a slot during shutdown")
	}
}

func TestProvisioningRepairDuringFailure(t *testing.T) {
	const initial = `{"image":"ubuntu:22.04"}`
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", changed), func(t *testing.T) {
			h, ws, id, _ := resumeTestRig(t, initial)
			job := covJob(id)
			h.jobs[id] = job
			h.rateLimiter.running[ws] = 1
			fake := &changingBuildClient{}
			attempts := 0
			fake.onList = func() {
				attempts++
				fake.listErr = nil
				if attempts != 1 {
					return
				}
				fake.listErr = fmt.Errorf("broken image")
				// Pause request A after its SELECT until request B has joined.
				var stale string
				if err := h.db.QueryRow("SELECT devcontainer_config FROM crews WHERE id=?", id).Scan(&stale); err != nil {
					t.Fatal(err)
				}

				if changed {
					if _, err := h.db.Exec(`UPDATE crews SET devcontainer_config='{"image":"ubuntu:24.04"}' WHERE id=?`, id); err != nil {
						t.Fatal(err)
					}
				}
				if r, err := h.EnqueueForCrew(context.Background(), id, ws); err != nil || !r.AlreadyRunning {
					t.Fatalf("coalesce: %+v %v", r, err)
				}
				h.mu.Lock()
				_, joined := h.coalesceBuildLocked(id, false)
				h.mu.Unlock()
				if !joined || stale != initial {
					t.Fatal("delayed request A did not join with its original snapshot")
				}
			}
			h.provisioner = devcontainer.NewProvisioner(fake, nil, nil, newTestLogger())
			h.runProvisioning(id, ws, initial, "", "", job)
			if changed && (attempts != 2 || job.Status != "completed") || !changed && (attempts != 1 || job.Status != "failed") {
				t.Fatalf("attempts=%d status=%s error=%s", attempts, job.Status, job.Error)
			}
		})
	}
}
