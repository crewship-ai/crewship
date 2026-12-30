package api

import (
	"context"
	"errors"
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
		if job := h.jobs[id]; job.Status != "failed" || !strings.Contains(job.Error, "it was stopped before it finished") {
			t.Errorf("%s: %s %s", id, job.Status, job.Error)
		}
	}
	if h.rateLimiter.running[ws] != 0 || len(h.rateLimiter.reserved) != 0 {
		t.Fatal("slot or reservation leaked during shutdown")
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
				_, joined := h.coalesceBuildLocked(id, false, false)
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

func TestProvisioningQueueFullStillAcceptsExistingCrew(t *testing.T) {
	h, ws, crew, _ := resumeTestRig(t, skipCfg)
	h.rateLimiter.running[ws] = ratelimitcfg.Int(ratelimitcfg.KeyProvMaxConcurrentWS)
	for i := range maxWaitingBuildsPerWorkspace {
		id := fmt.Sprintf("waiting-%d", i)
		seedCrewRow(t, h.db, id, ws, id, id)
		if res, err := h.EnqueueForCrew(t.Context(), id, ws); err != nil || res.Status != "pending" {
			t.Fatalf("queue %d: %+v %v", i, res, err)
		}
	}
	if _, err := h.EnqueueForCrew(t.Context(), crew, ws); !errors.Is(err, chatbridge.ErrBuildQueueFull) {
		t.Errorf("overflow: %v", err)
	}
	if res, err := h.EnqueueForCrew(t.Context(), "waiting-0", ws); err != nil || !res.AlreadyRunning {
		t.Errorf("duplicate rejected while queue full: %+v %v", res, err)
	}
	h.Stop()
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("waiters did not drain")
	}
	if h.jobs[crew] != nil || len(h.waitingByWorkspace) != 0 || len(h.rateLimiter.recentStarts[ws]) != 0 {
		t.Fatal("overflow published a job, leaked a waiter or consumed a start")
	}
}

func TestProvisioningQueueDeletedCrewReleasesPlace(t *testing.T) {
	h, ws, crew, _ := resumeTestRig(t, skipCfg)
	fake := newFakeChatResumer()
	h.chatResumer = fake
	limit := ratelimitcfg.Int(ratelimitcfg.KeyProvMaxConcurrentWS)
	h.rateLimiter.running[ws] = limit
	if _, err := h.EnqueueForCrew(t.Context(), crew, ws); err != nil {
		t.Fatal(err)
	}
	if !h.AttachPendingMessage(crew, chatbridge.PendingChatMessage{UserID: "user-1", ChatID: "deleted-chat", Content: "first"}) {
		t.Fatal("no pending job")
	}
	if _, err := h.db.Exec("UPDATE crews SET deleted_at=CURRENT_TIMESTAMP WHERE id=?", crew); err != nil {
		t.Fatal(err)
	}
	h.rateLimiter.release(ws)
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("deleted crew did not drain")
	}
	if job := h.jobs[crew]; job.Status != "failed" || job.builtDefinition != nil || fake.callCount() != 0 {
		t.Fatalf("deleted crew must not build or resume: %+v", job)
	}
	if len(h.waitingByWorkspace) != 0 || h.rateLimiter.running[ws] != limit-1 {
		t.Fatal("waiting place or build slot leaked")
	}
}

func TestProvisioningQueueTimeoutOffersRetry(t *testing.T) {
	h, ws, crew, hub := resumeTestRig(t, skipCfg)
	rec := &recordingResumer{fakeChatResumer: newFakeChatResumer()}
	h.chatResumer = rec
	h.rateLimiter.running[ws] = ratelimitcfg.Int(ratelimitcfg.KeyProvMaxConcurrentWS)
	ctx, expire := context.WithCancelCause(h.bgCtx)
	defer expire(nil)
	h.bgCtx = ctx
	if _, err := h.EnqueueForCrew(t.Context(), crew, ws); err != nil {
		t.Fatal(err)
	}
	obs := hub.AddObserver("session:waiting-chat", "user-1", 12)
	defer hub.RemoveObserver("session:waiting-chat", obs)
	msg := chatbridge.PendingChatMessage{UserID: "user-1", ChatID: "waiting-chat", Content: "first"}
	msg.Opts.UserMessagePersisted = true
	msg.Opts.OriginalTriggerMessageID = "first"
	if !h.AttachPendingMessage(crew, msg) {
		t.Fatal("missing job")
	}
	expire(errBuildWaitExpired)
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("wait did not expire")
	}
	if len(h.waitingByWorkspace) != 0 || len(h.rateLimiter.recentStarts[ws]) != 0 || h.jobs[crew].Status != "failed" {
		t.Fatal("expired job consumed capacity")
	}
	ev := nextChatEvent(t, obs)
	if ev.Type != "error" || !strings.Contains(ev.Content, "Send your message again") || strings.Contains(ev.Content, "configuration") {
		t.Fatalf("wrong timeout event: %+v", ev)
	}
	// A send may attach just after the timeout drained the queue.
	msg.Opts.OriginalTriggerMessageID = "late"
	if !h.AttachPendingMessage(crew, msg) || !waitForBackgroundWork(5*time.Second) {
		t.Fatal("late attach not handled")
	}
	reasons := rec.reasonList()
	if len(reasons) != 2 || reasons[0] != reasons[1] || !strings.Contains(reasons[0], "no build slot") || strings.Contains(reasons[0], "build failed") || rec.callCount() != 0 {
		t.Fatalf("unexpected saved reasons: %v", reasons)
	}
}

func TestProvisioningLatestFullQueue(t *testing.T) {
	const initial = `{"image":"ubuntu:22.04"}`
	const latest = `{"image":"ubuntu:24.04"}`
	h, ws, id := covProvRig(t, &covCommitClient{}, initial)
	limits := ratelimitcfg.New(h.db)
	const concurrency = 2 * maxConcurrentProvisionsPerWorkspace
	if err := limits.Set(t.Context(), ratelimitcfg.KeyProvMaxConcurrentWS, concurrency, ""); err != nil {
		t.Fatal(err)
	}
	ratelimitcfg.SetGlobal(limits)
	defer ratelimitcfg.SetGlobal(nil)
	h.waitingByWorkspace[ws] = maxWaitingBuildsPerWorkspace
	h.rateLimiter.running[ws] = concurrency
	// The definition changed after publication but before the final recheck.
	prev := &ProvisionJob{CrewID: id, Status: "completed", builtDefinition: &provisionDefinition{Config: initial}}
	h.jobs[id] = prev
	if _, err := h.db.Exec("UPDATE crews SET devcontainer_config=? WHERE id=?", latest, id); err != nil {
		t.Fatal(err)
	}
	h.prepareLatestCrew(id, ws, initial, "", "", prev)
	h.mu.RLock()
	queued := h.jobs[id] != prev && h.jobs[id].Status == "pending" && h.waitingByWorkspace[ws] == maxWaitingBuildsPerWorkspace
	h.mu.RUnlock()
	if !queued {
		t.Fatal("full first-build queue lost the follow-up or charged it to a new crew")
	}
	h.rateLimiter.release(ws)
	if err := h.rateLimiter.tryAcquire(ws); !errors.Is(err, ErrRateLimited) {
		t.Error("another crew stole the follow-up slot")
	}
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("follow-up did not drain")
	}
	j := h.jobs[id]
	if j.Status != "completed" || j.builtDefinition == nil || j.builtDefinition.Config != latest {
		t.Fatalf("latest definition not built: %s %s %+v", j.Status, j.Error, j.builtDefinition)
	}
	if h.rateLimiter.running[ws] != concurrency-1 || len(h.rateLimiter.recentStarts[ws]) != 1 {
		t.Fatal("wrong concurrency or start count")
	}
	if err := h.rateLimiter.tryAcquire(ws); err != nil {
		t.Fatalf("slot leaked: %v", err)
	}
	h.rateLimiter.release(ws)
}

func TestProvisioningLatestSingleSlotHandoff(t *testing.T) {
	const initial = `{"image":"ubuntu:22.04"}`
	const latest = `{"image":"ubuntu:24.04"}`
	h, ws, id := covProvRig(t, &covCommitClient{}, initial)
	limits := ratelimitcfg.New(h.db)
	if err := limits.Set(t.Context(), ratelimitcfg.KeyProvMaxConcurrentWS, 1, ""); err != nil {
		t.Fatal(err)
	}
	ratelimitcfg.SetGlobal(limits)
	defer ratelimitcfg.SetGlobal(nil)
	// Change the definition during publication, after the last comparison.
	if _, err := h.db.Exec(`CREATE TRIGGER edit_on_publish AFTER UPDATE OF cached_image ON crews
 WHEN OLD.devcontainer_config='{"image":"ubuntu:22.04"}'
 BEGIN UPDATE crews SET devcontainer_config='{"image":"ubuntu:24.04"}' WHERE id=NEW.id; END`); err != nil {
		t.Fatal(err)
	}
	if err := h.rateLimiter.tryAcquire(ws); err != nil {
		t.Fatal(err)
	}
	first := covJob(id)
	h.jobs[id] = first
	h.runProvisioning(id, ws, initial, "", "", first)
	h.mu.RLock()
	next := h.jobs[id]
	queued := next != first && next.Status == "pending" && next.waitingForSlot
	h.mu.RUnlock()
	if !queued {
		t.Error("single slot was not handed to a waiting successor")
	}
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("single-slot handoff did not drain")
	}
	if first.Status != "completed" || next.Status != "completed" || next.builtDefinition == nil || next.builtDefinition.Config != latest {
		t.Fatalf("first=%s next=%s definition=%+v", first.Status, next.Status, next.builtDefinition)
	}
	if len(h.rateLimiter.recentStarts[ws]) != 2 || h.rateLimiter.running[ws] != 0 || h.rateLimiter.reserved[ws] != 0 {
		t.Fatal("expected exactly two starts and no outstanding slots")
	}
}

func TestProvisioningLatestTimeoutReleasesReservation(t *testing.T) {
	const cfg = `{"image":"ubuntu:24.04"}`
	h, ws, id := covProvRig(t, &covCommitClient{}, cfg)
	other := seedCrewRow(t, h.db, "other-crew", ws, "Other", "other")
	if _, err := h.db.Exec("UPDATE crews SET devcontainer_config=? WHERE id=?", cfg, other); err != nil {
		t.Fatal(err)
	}
	parent := h.bgCtx
	ctx, expire := context.WithCancelCause(parent)
	defer expire(nil)
	h.bgCtx = ctx
	prev := &ProvisionJob{CrewID: id, Status: "completed"}
	h.jobs[id] = prev
	limit := ratelimitcfg.Int(ratelimitcfg.KeyProvMaxConcurrentWS)
	h.rateLimiter.running[ws] = limit
	h.prepareLatestCrew(id, ws, `{"image":"old"}`, "", "", prev)
	h.rateLimiter.mu.Lock()
	reserved := h.rateLimiter.reserved[ws]
	h.rateLimiter.mu.Unlock()
	if reserved != 1 {
		t.Fatalf("reservations=%d, want one", reserved)
	}
	expire(errBuildWaitExpired)
	if !waitForBackgroundWork(5 * time.Second) {
		t.Fatal("follow-up did not expire")
	}
	if !errors.Is(h.jobs[id].slotWaitErr, errBuildWaitExpired) || h.rateLimiter.reserved[ws] != 0 || len(h.rateLimiter.recentStarts[ws]) != 0 {
		t.Fatal("expired follow-up leaked a reservation or consumed a start")
	}
	h.bgCtx = parent
	h.rateLimiter.release(ws)
	if result, err := h.enqueueForCrew(t.Context(), other, ws, false); err != nil || !result.Started {
		t.Fatalf("next crew: %+v %v", result, err)
	}
	if !waitForBackgroundWork(5*time.Second) || h.jobs[other].Status != "completed" || h.rateLimiter.running[ws] != limit-1 {
		t.Fatal("other crew could not finish using the released slot")
	}
}
