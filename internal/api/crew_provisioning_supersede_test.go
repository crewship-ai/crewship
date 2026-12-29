package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/ws"
)

func addAgent(t *testing.T, h *ProvisioningHandler, wsID, crewID, slug, adapter string) {
	t.Helper()
	if _, err := h.db.Exec(`INSERT INTO agents (id, workspace_id, crew_id, name, slug, cli_adapter) VALUES (?, ?, ?, ?, ?, ?)`,
		"agent-"+slug, wsID, crewID, slug, slug, adapter); err != nil {
		t.Fatal(err)
	}
}

// A crew that gets its agent while it builds used to finish the useless build
// first; the person waited for both.
func TestProvisioningStopsABuildTheCrewNoLongerNeeds(t *testing.T) {
	h, builds, _, wsID := aheadRig(t)
	resumer := newFakeChatResumer()
	h.chatResumer = resumer
	h.wsHub = ws.NewHub(newTestLogger(), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
	stopped := make(chan error, 1)
	builds.run = func(ctx context.Context, n int) error {
		if n > 1 {
			return nil
		}
		select {
		case <-ctx.Done():
			stopped <- context.Cause(ctx)
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("the superseded build ran on")
		}
	}
	crew := seedCrewRow(t, h.db, "crew-late", wsID, "late", "late")
	if _, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil {
		t.Fatal(err)
	}
	h.AttachPendingMessage(crew, chatbridge.PendingChatMessage{UserID: "user-1", ChatID: "chat-1", Content: "hello"})
	aheadEventually(t, "first build", func() bool { return len(builds.seen()) == 1 })

	addAgent(t, h, wsID, crew, "late", "CLAUDE_CODE")
	if res, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil || !res.AlreadyRunning {
		t.Fatalf("the request did not join the running build: %+v %v", res, err)
	}
	select {
	case cause := <-stopped:
		if !errors.Is(cause, errBuildDefinitionChanged) {
			t.Fatalf("stopped because of %v", cause)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the superseded build was not stopped")
	}
	aheadEventually(t, "current build", func() bool { return aheadJobStatus(h, crew) == "completed" })
	if keys := builds.seen(); len(keys) != 2 || keys[0] == keys[1] {
		t.Fatalf("builds = %v", keys)
	}
	select {
	case call := <-resumer.called:
		if call.content != "hello" {
			t.Fatalf("wrong message: %+v", call)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the waiting message was not answered after the current build")
	}
	aheadEventually(t, "released slot", func() bool {
		h.rateLimiter.mu.Lock()
		defer h.rateLimiter.mu.Unlock()
		return h.rateLimiter.running[wsID] == 0
	})
}

// Every chat message joins a running build. None of them may restart it.
func TestProvisioningKeepsABuildThatIsStillNeeded(t *testing.T) {
	h, builds, _, wsID := aheadRig(t)
	release := make(chan struct{})
	builds.run = func(ctx context.Context, _ int) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}
	crew := aheadCrew(t, h, wsID, "same", "CLAUDE_CODE")
	for range 6 {
		if _, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Another agent with the same tool needs the same image.
	addAgent(t, h, wsID, crew, "second", "CLAUDE_CODE")
	if _, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	aheadEventually(t, "build", func() bool { return aheadJobStatus(h, crew) == "completed" })
	if n := len(builds.seen()); n != 1 {
		t.Fatalf("%d builds, want 1", n)
	}
}

// Quick edits must not spend every attempt on builds that never finish.
func TestProvisioningQuickEditsStillEndInABuild(t *testing.T) {
	h, builds, _, wsID := aheadRig(t)
	crew := aheadCrew(t, h, wsID, "edits", "CLAUDE_CODE")
	edit := func(n int) {
		if _, err := h.db.Exec(`UPDATE crews SET devcontainer_config = ? WHERE id = ?`, fmt.Sprintf(`{"image":"ubuntu:edit-%d"}`, n), crew); err != nil {
			t.Error(err)
		}
		if _, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil {
			t.Error(err)
		}
	}
	builds.run = func(ctx context.Context, n int) error {
		if n <= stoppableAttempts {
			edit(n)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
				return errors.New("an early attempt was not stopped")
			}
		}
		if n == stoppableAttempts+1 {
			edit(n)
			select {
			case <-ctx.Done():
				t.Error("a later attempt was stopped")
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		return nil
	}
	if _, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil {
		t.Fatal(err)
	}
	aheadEventually(t, "build", func() bool { return aheadJobStatus(h, crew) == "completed" || aheadJobStatus(h, crew) == "failed" })
	h.mu.RLock()
	defer h.mu.RUnlock()
	if job := h.jobs[crew]; job.Status != "completed" {
		t.Fatalf("status %s: %s", job.Status, job.Error)
	}
	if n := len(builds.seen()); n != stoppableAttempts+2 {
		t.Fatalf("%d builds, want %d", n, stoppableAttempts+2)
	}
}

// A stopped build is no failure to report; one that fails by itself is.
func TestProvisioningReportsOnlyRealFailures(t *testing.T) {
	h, _, _, wsID := aheadRig(t)
	crew := aheadCrew(t, h, wsID, "events", "CLAUDE_CODE")
	expected := provisionDefinition{Config: "something else"}
	ctx, stop := h.stopWhenSuperseded(t.Context(), crew, wsID, expected, covJob(crew))
	defer stop()
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("a definition that already differs did not stop the build")
	}
	if !supersededBuild(ctx) {
		t.Fatalf("cause = %v", context.Cause(ctx))
	}
	ended, end := h.stopWhenSuperseded(t.Context(), "no-such-crew", wsID, expected, covJob(crew))
	time.Sleep(30 * time.Millisecond)
	if ended.Err() != nil {
		t.Fatal("a crew that cannot be read stopped the build")
	}
	end()
	if supersededBuild(ended) {
		t.Fatal("an ordinary end counts as superseded")
	}
}

// startingClient holds the first scratch container at its start until the build
// is stopped, and records which containers were removed on a live context.
type startingClient struct {
	covCommitClient
	started chan struct{}
	once    sync.Once
	mu      sync.Mutex
	removed []string
}

func (c *startingClient) ContainerStart(ctx context.Context, id string, opts client.ContainerStartOptions) (client.ContainerStartResult, error) {
	first := false
	c.once.Do(func() { first = true; close(c.started) })
	if first {
		select {
		case <-ctx.Done():
			return client.ContainerStartResult{}, ctx.Err()
		case <-time.After(5 * time.Second):
			return client.ContainerStartResult{}, errors.New("the superseded build ran on")
		}
	}
	return client.ContainerStartResult{}, errors.New("no container runtime")
}

func (c *startingClient) ContainerRemove(ctx context.Context, id string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	if ctx.Err() == nil {
		c.mu.Lock()
		c.removed = append(c.removed, id)
		c.mu.Unlock()
	}
	return client.ContainerRemoveResult{}, nil
}

type failureLog struct {
	mu     sync.Mutex
	errors []string
}

func (l *failureLog) Emit(_ context.Context, e journal.Entry) (string, error) {
	if e.Payload["status"] == devcontainer.ProvStatusFailed {
		l.mu.Lock()
		l.errors = append(l.errors, fmt.Sprint(e.Payload["error"]))
		l.mu.Unlock()
	}
	return e.ID, nil
}
func (l *failureLog) Flush(context.Context) error { return nil }

// The build history shows what failed, not what was stopped on purpose, and the
// stopped build leaves no container behind.
func TestProvisioningStoppedBuildLeavesNoFailureAndNoContainer(t *testing.T) {
	h, wsID, crew, _ := resumeTestRig(t, `{"image":"ubuntu:22.04"}`)
	addAgent(t, h, wsID, crew, "first", "CLAUDE_CODE")
	fake := &startingClient{started: make(chan struct{})}
	h.provisioner = devcontainer.NewProvisioner(fake, nil, nil, newTestLogger())
	log := &failureLog{}
	h.SetJournal(log)
	job := covJob(crew)
	h.jobs[crew] = job
	h.rateLimiter.running[wsID] = 1
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.runProvisioning(crew, wsID, `{"image":"ubuntu:22.04"}`, "", "", job)
	}()
	select {
	case <-fake.started:
	case <-done:
		t.Fatalf("no scratch container was started: %s", job.Error)
	case <-time.After(3 * time.Second):
		t.Fatal("no scratch container was started")
	}
	if _, err := h.db.Exec(`UPDATE crews SET devcontainer_config = ? WHERE id = ?`, `{"image":"ubuntu:24.04"}`, crew); err != nil {
		t.Fatal(err)
	}
	if res, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil || !res.AlreadyRunning {
		t.Fatalf("the edit did not join the running build: %+v %v", res, err)
	}
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("the build did not end")
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.errors) != 1 || !strings.Contains(log.errors[0], "at step container_start") || strings.Contains(log.errors[0], "no container runtime") {
		t.Fatalf("reported failures: %q", log.errors)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.removed) < 2 {
		t.Fatalf("removed on a live context: %v, want the containers of both builds", fake.removed)
	}
}
