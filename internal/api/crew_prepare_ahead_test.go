package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/services"
	"github.com/crewship-ai/crewship/internal/ws"
)

// aheadWarnings receives log lines.
type aheadWarnings chan string

func (w aheadWarnings) Write(p []byte) (int, error) {
	select {
	case w <- string(p):
	default:
	}
	return len(p), nil
}

// aheadBuilds records every image build the handler starts.
type aheadBuilds struct {
	mu   sync.Mutex
	keys []string
	run  func(ctx context.Context, n int) error
}

func (b *aheadBuilds) provision(ctx context.Context, in crewBuildInput) (*devcontainer.ProvisionResult, error) {
	key := in.key()
	b.mu.Lock()
	b.keys = append(b.keys, key)
	n := len(b.keys)
	b.mu.Unlock()
	if b.run != nil {
		if err := b.run(ctx, n); err != nil {
			return nil, err
		}
	}
	// The finished image reports the CLIs it was built with, as a real one does.
	image := "sha256:" + strings.Repeat("a", 64)
	inventory := &devcontainer.ToolchainInventory{SchemaVersion: 1, Status: "recorded", ImageID: image}
	for _, cli := range in.plan.Catalog {
		inventory.Tools = append(inventory.Tools, devcontainer.ToolchainTool{Binary: cli.Binary, Status: "observed", Path: "/usr/local/bin/" + cli.Binary, Version: cli.Version})
	}
	result := &devcontainer.ProvisionResult{CachedImage: image, ConfigHash: "h"}
	result.Requirements.Toolchain = inventory
	result.Requirements.AdapterBinaries = devcontainer.SortedBinaries(in.plan.Binaries)
	result.Requirements.AdapterReleasePolicy = devcontainer.AdapterReleasePolicy(in.plan.Binaries)
	return result, nil
}

func (b *aheadBuilds) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.keys...)
}

func aheadRig(t *testing.T) (h *ProvisioningHandler, builds *aheadBuilds, userID, wsID string) {
	t.Helper()
	h, _, _ = covProvRig(t, &covCommitClient{}, "")
	if _, err := h.db.Exec(`DELETE FROM crews`); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(`SELECT id FROM users LIMIT 1`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRow(`SELECT id FROM workspaces LIMIT 1`).Scan(&wsID); err != nil {
		t.Fatal(err)
	}
	builds = &aheadBuilds{}
	h.provisionOverride = builds.provision
	h.SetPrepareAhead(true)
	return h, builds, userID, wsID
}

func aheadCrew(t *testing.T, h *ProvisioningHandler, wsID, slug, adapter string) string {
	t.Helper()
	id := seedCrewRow(t, h.db, "crew-"+slug, wsID, slug, slug)
	if _, err := h.db.Exec(`INSERT INTO agents (id, workspace_id, crew_id, name, slug, cli_adapter) VALUES (?, ?, ?, ?, ?, ?)`,
		"agent-"+slug, wsID, id, slug, slug, adapter); err != nil {
		t.Fatal(err)
	}
	return id
}

func aheadEventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func aheadJobStatus(h *ProvisioningHandler, crewID string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if job := h.jobs[crewID]; job != nil {
		return job.Status
	}
	return ""
}

// The stock build is worth having only if a crew created by onboarding asks
// for exactly the same image.
func TestPrepareNewInstallation_BuildsWhatTheFirstCrewNeeds(t *testing.T) {
	h, builds, _, wsID := aheadRig(t)
	h.PrepareNewInstallation()
	aheadEventually(t, "stock build", func() bool { return len(builds.seen()) == 1 })

	crew := aheadCrew(t, h, wsID, "first", "CLAUDE_CODE")
	h.PrepareAhead(crew, wsID)
	aheadEventually(t, "crew build", func() bool { return aheadJobStatus(h, crew) != "" && len(builds.seen()) == 2 })
	if keys := builds.seen(); keys[0] != keys[1] {
		t.Fatalf("the first crew would build a second image:\nstock %s\ncrew  %s", keys[0], keys[1])
	}
}

func TestPrepareNewInstallation_OnlyBeforeAnyCrewExisted(t *testing.T) {
	h, builds, _, wsID := aheadRig(t)
	crew := aheadCrew(t, h, wsID, "old", "CLAUDE_CODE")
	if _, err := h.db.Exec(`UPDATE crews SET deleted_at = '2026-01-01T00:00:00Z' WHERE id = ?`, crew); err != nil {
		t.Fatal(err)
	}
	h.PrepareNewInstallation()
	aheadEventually(t, "decision", func() bool { h.mu.RLock(); defer h.mu.RUnlock(); return h.defaultPreparation == nil })
	if n := len(builds.seen()); n != 0 {
		t.Fatalf("%d builds on an installation that is already in use", n)
	}
}

func TestPrepareNewInstallation_YieldsToACrewWithAnotherEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, adapter string
		stopped       bool
	}{{"same environment", "CLAUDE_CODE", false}, {"another environment", "CODEX_CLI", true}} {
		t.Run(tc.name, func(t *testing.T) {
			h, builds, _, wsID := aheadRig(t)
			release, stopped := make(chan struct{}), make(chan struct{})
			builds.run = func(ctx context.Context, n int) error {
				if n > 1 {
					return nil
				}
				select {
				case <-ctx.Done():
					close(stopped)
					return ctx.Err()
				case <-release:
					return nil
				}
			}
			h.PrepareNewInstallation()
			aheadEventually(t, "stock build", func() bool { return len(builds.seen()) == 1 })
			crew := aheadCrew(t, h, wsID, "person", tc.adapter)
			if _, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil {
				t.Fatal(err)
			}
			aheadEventually(t, "crew build", func() bool { return len(builds.seen()) == 2 })
			select {
			case <-stopped:
				if !tc.stopped {
					t.Fatal("the build the crew is waiting for was stopped")
				}
			case <-time.After(300 * time.Millisecond):
				if tc.stopped {
					t.Fatal("the speculative build kept running beside a build a person waits for")
				}
			}
			close(release)
		})
	}
}

func TestPrepareAhead_FailureLeavesTheBuildToTheFirstMessage(t *testing.T) {
	h, builds, _, wsID := aheadRig(t)
	builds.run = func(_ context.Context, n int) error {
		if n == 1 {
			return errors.New("registry unreachable")
		}
		return nil
	}
	crew := aheadCrew(t, h, wsID, "retry", "CLAUDE_CODE")
	h.PrepareAhead(crew, wsID)
	aheadEventually(t, "failed attempt", func() bool { return aheadJobStatus(h, crew) == "failed" })

	// The onboarding status poll repeats; it must not loop on a failing build.
	for range 5 {
		h.PrepareAhead(crew, wsID)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(builds.seen()); n != 1 {
		t.Fatalf("polling started %d builds, want 1", n)
	}
	// The first message asks the same way the chat does.
	if res, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil || !res.Started {
		t.Fatalf("the first message did not start a build: %+v %v", res, err)
	}
	aheadEventually(t, "retry", func() bool { return len(builds.seen()) == 2 })
}

func aheadSpace(t *testing.T, free uint64) *buildStorageCheck {
	return &buildStorageCheck{
		usage:         func(string) (diskusage.Stats, error) { return diskusage.Stats{FreeBytes: 1 << 40}, nil },
		imageUsage:    func(context.Context) (diskusage.Stats, error) { return diskusage.Stats{FreeBytes: free}, nil },
		dockerMinFree: 4 << 30,
		reclaim: func(context.Context) imageReclaimResult {
			t.Error("preparation ahead removed images to make room")
			return imageReclaimResult{}
		},
	}
}

func TestPrepareAhead_SkipsWhenOffOrShortOfSpace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		storage *buildStorageCheck
		want    int
	}{
		{"off", false, aheadSpace(t, 100<<30), 0},
		{"enough for a build but not to spare", true, aheadSpace(t, 6<<30), 0},
		{"room to spare", true, aheadSpace(t, 9<<30), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, builds, _, wsID := aheadRig(t)
			h.SetPrepareAhead(tc.enabled)
			h.buildStorage = tc.storage
			h.PrepareNewInstallation()
			aheadEventually(t, "stock decision", func() bool { h.mu.RLock(); defer h.mu.RUnlock(); return h.defaultPreparation == nil })
			h.PrepareAhead(aheadCrew(t, h, wsID, "space", "CLAUDE_CODE"), wsID)
			if tc.want > 0 {
				aheadEventually(t, "builds", func() bool { return len(builds.seen()) == tc.want })
			}
			time.Sleep(100 * time.Millisecond)
			if n := len(builds.seen()); n != tc.want {
				t.Fatalf("builds = %d, want %d", n, tc.want)
			}
		})
	}
}

// recordingPreparer records which crews onboarding asks to prepare.
type recordingPreparer struct{ crews []string }

func (p *recordingPreparer) PrepareAhead(crewID, _ string) { p.crews = append(p.crews, crewID) }

func TestOnboarding_PreparesTheCrewsItCreates(t *testing.T) {
	withTokenProbeSkipped(t)
	setTestEncryptionKeyParallelSafe(t)
	post := func(h *OnboardingHandler, userID, body string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		w := httptest.NewRecorder()
		h.Setup(w, req.WithContext(withUser(req.Context(), &AuthUser{ID: userID})))
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code >= 300 {
			t.Fatalf("setup: %d %s", w.Code, w.Body.String())
		}
		return out
	}
	for name, body := range map[string]string{
		"blank":    `{"crew_name":"Mine","agent_name":"Agent","cli_adapter":"CLAUDE_CODE","llm_provider":"ANTHROPIC"}`,
		"template": `{"crew_template_slug":"eng-crew","crew_name":"Mine"}`,
	} {
		t.Run(name, func(t *testing.T) {
			oph, userID, wsID := opFixture(t)
			opSeedTemplate(t, oph.db, wsID, "eng-crew", opTwoAgentRoster())
			p := &recordingPreparer{}
			h := NewOnboardingHandler(oph.db, services.NewOnboardingService(oph.db, testLogger(), generateCUID), testLogger())
			h.SetPreparer(p)
			out := post(h, userID, body)
			if len(p.crews) != 1 || p.crews[0] != out["crew_id"] {
				t.Fatalf("prepared %v, want the new crew %v", p.crews, out["crew_id"])
			}
		})
	}
	t.Run("applied proposal", func(t *testing.T) {
		oph, userID, wsID := opFixture(t)
		p := &recordingPreparer{}
		oph.SetPreparer(p)
		opSeedTemplate(t, oph.db, wsID, "eng-crew", opTwoAgentRoster())
		_, proposal := opCreate(t, oph, userID, wsID, map[string]string{"crew_name": "Chat Crew", "template_slug": "eng-crew"})
		rr := opApply(oph, userID, wsID, proposal.ID, "OWNER", nil)
		var applied onboardingProposalApplyResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &applied); err != nil || len(p.crews) != 1 || p.crews[0] != applied.Crew.CrewID {
			t.Fatalf("prepared %v, want %q (%v)", p.crews, applied.Crew.CrewID, err)
		}
	})
	t.Run("guide", func(t *testing.T) {
		oph, userID, wsID := opFixture(t)
		h := NewOnboardingHandler(oph.db, nil, testLogger())
		p := &recordingPreparer{}
		h.SetPreparer(p)
		status := func() {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			w := httptest.NewRecorder()
			h.Status(w, req.WithContext(withUser(req.Context(), &AuthUser{ID: userID})))
			if w.Code != http.StatusOK {
				t.Fatalf("status: %d %s", w.Code, w.Body.String())
			}
		}
		status()
		if len(p.crews) != 0 {
			t.Fatal("prepared a Guide before the workspace has a credential")
		}
		if err := insertOnboardingCredential(t.Context(), oph.db, userID, wsID, "Key", "ANTHROPIC", "", "test-value", isoMillisNow()); err != nil {
			t.Fatal(err)
		}
		status()
		var guide string
		if err := oph.db.QueryRow(`SELECT id FROM crews WHERE workspace_id = ? AND kind = ?`, wsID, setupCrewKindSetup).Scan(&guide); err != nil {
			t.Fatal(err)
		}
		if len(p.crews) != 1 || p.crews[0] != guide {
			t.Fatalf("prepared %v, want the Guide %q", p.crews, guide)
		}

		// Someone who skipped the wizard, or finished it, still polls.
		if _, err := oph.db.Exec(`UPDATE users SET onboarding_completed = 1, onboarding_skipped_at = ? WHERE id = ?`, isoMillisNow(), userID); err != nil {
			t.Fatal(err)
		}
		p.crews = nil
		status()
		if len(p.crews) != 0 {
			t.Fatalf("prepared %v after onboarding was over", p.crews)
		}
	})
}

func TestRefreshRecentCrews(t *testing.T) {
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format("2006-01-02T15:04:05.000Z") }
	chat := func(t *testing.T, h *ProvisioningHandler, wsID, slug, at string) {
		t.Helper()
		if _, err := h.db.Exec(`INSERT INTO chats (id, agent_id, workspace_id, last_activity_at) VALUES (?, ?, ?, ?)`,
			"chat-"+slug, "agent-"+slug, wsID, at); err != nil {
			t.Fatal(err)
		}
	}
	// ready gives a crew an image this server accepts, as a finished build does.
	ready := func(t *testing.T, h *ProvisioningHandler, builds *aheadBuilds, crew, wsID string) {
		t.Helper()
		before := len(builds.seen())
		if _, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil {
			t.Fatal(err)
		}
		aheadEventually(t, "ready image", func() bool { return aheadJobStatus(h, crew) == "completed" })
		if len(builds.seen()) != before+1 {
			t.Fatal("the crew was not built")
		}
	}

	t.Run("latest first, one at a time, only what needs it", func(t *testing.T) {
		h, builds, _, wsID := aheadRig(t)
		h.refreshQuiet = 20 * time.Millisecond
		current := aheadCrew(t, h, wsID, "current", "CLAUDE_CODE")
		ready(t, h, builds, current, wsID)
		older := aheadCrew(t, h, wsID, "older", "CODEX_CLI")
		newer := aheadCrew(t, h, wsID, "newer", "CLAUDE_CODE")
		stale := aheadCrew(t, h, wsID, "stale", "CLAUDE_CODE")
		unused := aheadCrew(t, h, wsID, "unused", "CLAUDE_CODE")
		chat(t, h, wsID, "current", ago(time.Minute))
		chat(t, h, wsID, "older", ago(48*time.Hour))
		chat(t, h, wsID, "newer", ago(time.Hour))
		chat(t, h, wsID, "stale", ago(refreshRecentUse+time.Hour))

		started, release := make(chan struct{}, 8), make(chan struct{})
		builds.run = func(ctx context.Context, _ int) error {
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return nil
			}
		}
		h.RefreshRecentCrews()
		<-started
		time.Sleep(100 * time.Millisecond)
		if aheadJobStatus(h, newer) != "running" || aheadJobStatus(h, older) != "" {
			t.Fatalf("newer %q, older %q; want only the latest crew building", aheadJobStatus(h, newer), aheadJobStatus(h, older))
		}
		release <- struct{}{}
		<-started
		release <- struct{}{}
		aheadEventually(t, "both crews", func() bool { return aheadJobStatus(h, older) == "completed" })
		time.Sleep(50 * time.Millisecond)
		if n := len(builds.seen()); n != 3 || aheadJobStatus(h, stale) != "" || aheadJobStatus(h, unused) != "" {
			t.Fatalf("%d builds, stale %q, unused %q", n, aheadJobStatus(h, stale), aheadJobStatus(h, unused))
		}
	})

	t.Run("says that a crew whose image is gone needs a rebuild, and goes on", func(t *testing.T) {
		h, builds, _, wsID := aheadRig(t)
		h.refreshQuiet = 20 * time.Millisecond
		logs := make(aheadWarnings, 8)
		h.logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		gone := aheadCrew(t, h, wsID, "gone", "CLAUDE_CODE")
		next := aheadCrew(t, h, wsID, "next", "CODEX_CLI")
		chat(t, h, wsID, "gone", ago(time.Minute))
		chat(t, h, wsID, "next", ago(time.Hour))
		ref := "sha256:" + strings.Repeat("d", 64)
		if _, err := h.db.Exec(`UPDATE crews SET cached_image=? WHERE id=?`, ref, gone); err != nil {
			t.Fatal(err)
		}
		resourcelifecycle.Images(h.db).SetReferenceProtector(imageProtectionFunc(func(_ context.Context, refs []resourcelifecycle.ImageReference) (map[string]string, error) {
			for _, r := range refs {
				if r.Ref == ref {
					return nil, fmt.Errorf("selected environment %q unavailable: %w", ref, cerrdefs.ErrNotFound)
				}
			}
			return nil, nil
		}))
		h.RefreshRecentCrews()
		aheadEventually(t, "the next crew", func() bool { return aheadJobStatus(h, next) == "completed" })
		if s, n := aheadJobStatus(h, gone), len(builds.seen()); s != "" || n != 1 {
			t.Fatalf("crew without its image %q, %d builds; want only the other crew built", s, n)
		}
		select {
		case line := <-logs:
			if !strings.Contains(line, "crewship crew rebuild") || !strings.Contains(line, gone) || strings.Contains(line, "next message will build") {
				t.Fatalf("log = %s", line)
			}
		default:
			t.Fatal("nothing was logged")
		}
	})

	t.Run("waits for a build a person asked for", func(t *testing.T) {
		h, builds, _, wsID := aheadRig(t)
		h.refreshQuiet = 20 * time.Millisecond
		person := aheadCrew(t, h, wsID, "person", "CODEX_CLI")
		recent := aheadCrew(t, h, wsID, "recent", "CLAUDE_CODE")
		chat(t, h, wsID, "recent", ago(time.Hour))
		release := make(chan struct{})
		builds.run = func(ctx context.Context, n int) error {
			if n == 1 {
				<-release
			}
			return nil
		}
		if _, err := h.EnqueueForCrew(t.Context(), person, wsID); err != nil {
			t.Fatal(err)
		}
		h.RefreshRecentCrews()
		time.Sleep(100 * time.Millisecond)
		if s := aheadJobStatus(h, recent); s != "" {
			t.Fatalf("refresh %q beside a build a person waits for", s)
		}
		close(release)
		aheadEventually(t, "refresh", func() bool { return aheadJobStatus(h, recent) == "completed" })
	})

	for _, tc := range []struct {
		name, limit string
		refresh     bool
	}{
		{"one start per minute", ratelimitcfg.KeyProvMaxStartsPerMin, true},
		{"one concurrent build", ratelimitcfg.KeyProvMaxConcurrentWS, true},
		{"refresh off", ratelimitcfg.KeyProvMaxStartsPerMin, false},
	} {
		t.Run("chat with stale image/"+tc.name, func(t *testing.T) {
			h, builds, _, wsID := aheadRig(t)
			h.refreshQuiet = 20 * time.Millisecond
			h.SetPrepareAhead(tc.refresh)
			limits := ratelimitcfg.New(h.db)
			if err := limits.Set(t.Context(), tc.limit, 1, ""); err != nil {
				t.Fatal(err)
			}
			ratelimitcfg.SetGlobal(limits)
			defer ratelimitcfg.SetGlobal(nil)
			aheadCrew(t, h, wsID, "recent", "CLAUDE_CODE")
			chat(t, h, wsID, "recent", ago(time.Hour))
			other := aheadCrew(t, h, wsID, "other", "CODEX_CLI")
			const ref = "local-previous"
			mustExec(t, h.db, `UPDATE crews SET cached_image=? WHERE id=?`, ref, other)
			if _, err := resourcelifecycle.Images(h.db).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: ref, Required: true}}); err != nil {
				t.Fatal(err)
			}
			needs, ready, reason, err := crewImageReady(t.Context(), h.db, other, wsID, func(image string) bool { return image == ref })
			if err != nil || !needs || ready || !strings.Contains(reason, "adapter CLIs") {
				t.Fatalf("want a local image missing Codex: %v, %v", reason, err)
			}
			resumer := newFakeChatResumer()
			h.chatResumer = resumer
			h.wsHub = ws.NewHub(newTestLogger(), nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
			cleanup := make(chan struct{})
			release := sync.OnceFunc(func() { close(cleanup) })
			defer release()
			builds.run = func(ctx context.Context, n int) error {
				if tc.refresh && n == 1 {
					<-ctx.Done()
					if tc.limit == ratelimitcfg.KeyProvMaxConcurrentWS {
						<-cleanup // retain the slot until the chat has queued
					}
					return ctx.Err()
				}
				return nil
			}
			h.RefreshRecentCrews()
			if tc.refresh {
				aheadEventually(t, "refresh started", func() bool { return len(builds.seen()) == 1 })
			}
			result, err := h.EnqueueForCrew(t.Context(), other, wsID)
			if err != nil || !result.Started || (tc.refresh && result.Status != "pending") {
				t.Fatalf("chat build: %+v, %v", result, err)
			}
			msg := chatbridge.PendingChatMessage{UserID: "user-1", ChatID: "chat-other", Content: "first message"}
			msg.Opts.UserMessagePersisted = true
			if !h.AttachPendingMessage(other, msg) {
				t.Fatal("chat had no build to join")
			}
			release()
			if tc.refresh && tc.limit == ratelimitcfg.KeyProvMaxStartsPerMin {
				h.rateLimiter.mu.Lock()
				h.rateLimiter.recentStarts[wsID][0] = time.Now().Add(-time.Minute)
				h.rateLimiter.mu.Unlock()
			}
			select {
			case call := <-resumer.called:
				if call.content != msg.Content || !call.opts.UserMessagePersisted || resumer.callCount() != 1 {
					t.Fatalf("expected one resume of the saved message, got %+v", call)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("chat did not resume")
			}
			h.Stop()
			if !waitForBackgroundWork(5 * time.Second) {
				t.Fatal("builds did not stop")
			}
			// The refresh can retry after the chat finishes.
			var chatBuilds int
			for _, key := range builds.seen() {
				if strings.Contains(key, `"codex"`) {
					chatBuilds++
				}
			}
			if chatBuilds != 1 || resumer.callCount() != 1 {
				t.Fatalf("got %d Codex builds and %d resumes", chatBuilds, resumer.callCount())
			}
		})
	}

	t.Run("gives way to whoever starts another crew, and comes back", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			person func(h *ProvisioningHandler, builds *aheadBuilds, other, wsID string) error
			total  int
		}{
			{"first chat with a new crew", func(h *ProvisioningHandler, _ *aheadBuilds, other, wsID string) error {
				_, err := h.EnqueueForCrew(context.Background(), other, wsID)
				return err
			}, 3},
			{"starting a crew that is ready", func(h *ProvisioningHandler, builds *aheadBuilds, other, wsID string) error {
				return h.EnsureProvisioned(context.Background(), other, wsID, 5*time.Second)
			}, 3},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h, builds, _, wsID := aheadRig(t)
				h.refreshQuiet = 20 * time.Millisecond
				recent := aheadCrew(t, h, wsID, "recent", "CLAUDE_CODE")
				other := aheadCrew(t, h, wsID, "other", "CODEX_CLI")
				chat(t, h, wsID, "recent", ago(time.Hour))
				if tc.name == "starting a crew that is ready" {
					ready(t, h, builds, other, wsID)
				}
				first := len(builds.seen()) + 1
				stopped := make(chan struct{})
				builds.run = func(ctx context.Context, n int) error {
					if n != first {
						return nil
					}
					<-ctx.Done()
					close(stopped)
					return ctx.Err()
				}
				h.RefreshRecentCrews()
				aheadEventually(t, "refresh", func() bool { return len(builds.seen()) == first })
				if err := tc.person(h, builds, other, wsID); err != nil {
					t.Fatal(err)
				}
				select {
				case <-stopped:
				case <-time.After(3 * time.Second):
					t.Fatal("the refresh kept building beside a crew a person started")
				}
				aheadEventually(t, "second try", func() bool { return aheadJobStatus(h, recent) == "completed" })
				if n := len(builds.seen()); n != tc.total {
					t.Fatalf("%d builds, want %d", n, tc.total)
				}
			})
		}
	})

	t.Run("goes on when its own crew is asked for", func(t *testing.T) {
		h, builds, _, wsID := aheadRig(t)
		h.refreshQuiet = 20 * time.Millisecond
		recent := aheadCrew(t, h, wsID, "recent", "CLAUDE_CODE")
		other := aheadCrew(t, h, wsID, "other", "CODEX_CLI")
		chat(t, h, wsID, "recent", ago(time.Hour))
		release := make(chan struct{})
		builds.run = func(ctx context.Context, n int) error {
			if n != 1 {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return nil
			}
		}
		h.RefreshRecentCrews()
		aheadEventually(t, "refresh", func() bool { return len(builds.seen()) == 1 })
		for _, crew := range []string{recent, other} { // the second must not stop what the first waits for
			if _, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil {
				t.Fatal(err)
			}
		}
		aheadEventually(t, "other crew", func() bool { return aheadJobStatus(h, other) == "completed" })
		if s := aheadJobStatus(h, recent); s != "running" {
			t.Fatalf("the awaited build is %q", s)
		}
		close(release)
		aheadEventually(t, "awaited build", func() bool { return aheadJobStatus(h, recent) == "completed" })
		if n := len(builds.seen()); n != 2 {
			t.Fatalf("%d builds, want 2", n)
		}
	})

	// Someone starts a crew after the refresh found the server quiet and before its build is queued.
	t.Run("waits again when someone comes first", func(t *testing.T) {
		h, builds, _, wsID := aheadRig(t)
		h.refreshQuiet = 200 * time.Millisecond
		recent := aheadCrew(t, h, wsID, "recent", "CLAUDE_CODE")
		chat(t, h, wsID, "recent", ago(time.Hour))
		var asked, built atomic.Int64
		check := aheadSpace(t, 1<<40)
		check.imageUsage = func(context.Context) (diskusage.Stats, error) {
			if asked.Load() == 0 {
				h.yieldRefresh("somebody else's crew")
				asked.Store(time.Now().UnixNano())
			}
			return diskusage.Stats{FreeBytes: 1 << 40}, nil
		}
		h.buildStorage = check
		builds.run = func(context.Context, int) error { built.Store(time.Now().UnixNano()); return nil }
		h.RefreshRecentCrews()
		aheadEventually(t, "refresh", func() bool { return aheadJobStatus(h, recent) == "completed" })
		if wait := time.Duration(built.Load() - asked.Load()); asked.Load() == 0 || wait < 190*time.Millisecond {
			t.Fatalf("the refresh started %v after someone started a crew", wait)
		}
		if n := len(builds.seen()); n != 1 {
			t.Fatalf("%d builds, want 1", n)
		}
	})

	t.Run("is queued only on a quiet server", func(t *testing.T) {
		for name, busy := range map[string]func(h *ProvisioningHandler){
			"someone just started a crew": func(h *ProvisioningHandler) { h.lastBuildDemand = time.Now() },
			"another crew is being built": func(h *ProvisioningHandler) { h.jobs["other"] = covJob("other") },
		} {
			t.Run(name, func(t *testing.T) {
				h, builds, _, wsID := aheadRig(t)
				h.refreshQuiet = time.Minute
				crew := aheadCrew(t, h, wsID, "recent", "CLAUDE_CODE")
				busy(h)
				refresh := provisionBuildRequest{automatic: true, ahead: &aheadBuild{yields: true}}
				if _, err := h.enqueueBuild(t.Context(), crew, wsID, refresh); !errors.Is(err, errRefreshBusy) {
					t.Fatalf("err = %v, want errRefreshBusy", err)
				}
				if s := aheadJobStatus(h, crew); s != "" || len(builds.seen()) != 0 {
					t.Fatalf("a refresh was queued: %q", s)
				}
				h.mu.Lock()
				h.lastBuildDemand = time.Time{}
				delete(h.jobs, "other")
				h.mu.Unlock()
				if res, err := h.enqueueBuild(t.Context(), crew, wsID, refresh); err != nil || !res.Started {
					t.Fatalf("on a quiet server: %+v %v", res, err)
				}
				aheadEventually(t, "refresh", func() bool { return aheadJobStatus(h, crew) == "completed" })
			})
		}
	})

	// The crew changed while its refresh was built, and someone starts another
	// crew after that build finished and before the follow-up is queued.
	t.Run("its follow-up build gives way too", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			ahead          *aheadBuild
			asked, started bool
		}{
			{"someone comes first", &aheadBuild{yields: true}, true, false},
			{"nobody does", &aheadBuild{yields: true}, false, true},
			{"somebody waits for this crew", nil, true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h, builds, _, wsID := aheadRig(t)
				h.refreshQuiet = time.Minute
				crew := aheadCrew(t, h, wsID, "changed", "CLAUDE_CODE")
				done := &ProvisionJob{CrewID: crew, Status: "completed", ahead: tc.ahead}
				h.jobs[crew] = done
				if tc.asked {
					h.yieldRefresh("somebody else's crew")
				}
				h.prepareLatestCrew(crew, wsID, `{"image":"old"}`, "", "", done)
				h.mu.RLock()
				started := h.jobs[crew] != done
				h.mu.RUnlock()
				if started != tc.started {
					t.Fatalf("follow-up started = %v, want %v", started, tc.started)
				}
				if started {
					aheadEventually(t, "follow-up", func() bool { return aheadJobStatus(h, crew) == "completed" })
				}
				if n := len(builds.seen()); (n > 0) != tc.started {
					t.Fatalf("%d builds", n)
				}
			})
		}
	})

	t.Run("gives up on a server that stays busy", func(t *testing.T) {
		h, builds, _, wsID := aheadRig(t)
		h.refreshQuiet = 20 * time.Millisecond
		recent := aheadCrew(t, h, wsID, "recent", "CLAUDE_CODE")
		chat(t, h, wsID, "recent", ago(time.Hour))
		builds.run = func(ctx context.Context, _ int) error {
			h.yieldRefresh("somebody else's crew")
			<-ctx.Done()
			return ctx.Err()
		}
		h.RefreshRecentCrews()
		aheadEventually(t, "tries", func() bool { return len(builds.seen()) == refreshMaxYields })
		time.Sleep(200 * time.Millisecond)
		if n := len(builds.seen()); n != refreshMaxYields || aheadJobStatus(h, recent) != "" {
			t.Fatalf("%d builds, job %q", n, aheadJobStatus(h, recent))
		}
	})

	t.Run("leaves out what was deleted or may not run", func(t *testing.T) {
		for name, change := range map[string]string{
			"deleted crew":      `UPDATE crews SET deleted_at = '2026-01-01T00:00:00Z' WHERE id = 'crew-gone'`,
			"deleted agent":     `UPDATE agents SET deleted_at = '2026-01-01T00:00:00Z' WHERE id = 'agent-gone'`,
			"deleted workspace": `UPDATE workspaces SET deleted_at = '2026-01-01T00:00:00Z'`,
			"awaiting approval": `UPDATE agents SET status = 'PENDING_REVIEW' WHERE id = 'agent-gone'`,
			"expired agent":     `UPDATE agents SET expired_at = '2026-01-01T00:00:00Z' WHERE id = 'agent-gone'`,
		} {
			t.Run(name, func(t *testing.T) {
				h, _, _, wsID := aheadRig(t)
				gone := aheadCrew(t, h, wsID, "gone", "CLAUDE_CODE")
				chat(t, h, wsID, "gone", ago(time.Hour))
				if crews, err := h.recentlyUsedCrews(t.Context()); err != nil || len(crews) != 1 || crews[0].id != gone {
					t.Fatalf("before: %v %v", crews, err)
				}
				if _, err := h.db.Exec(change); err != nil {
					t.Fatal(err)
				}
				if crews, err := h.recentlyUsedCrews(t.Context()); err != nil || len(crews) != 0 {
					t.Fatalf("after: %v %v", crews, err)
				}
			})
		}
	})

	t.Run("a restart in the middle leaves nothing behind", func(t *testing.T) {
		h, builds, _, wsID := aheadRig(t)
		h.refreshQuiet = 20 * time.Millisecond
		recent := aheadCrew(t, h, wsID, "recent", "CLAUDE_CODE")
		chat(t, h, wsID, "recent", ago(time.Hour))
		builds.run = func(ctx context.Context, _ int) error { <-ctx.Done(); return ctx.Err() }
		h.RefreshRecentCrews()
		aheadEventually(t, "refresh", func() bool { return len(builds.seen()) == 1 })
		h.Stop()
		aheadEventually(t, "stopped build", func() bool {
			h.rateLimiter.mu.Lock()
			defer h.rateLimiter.mu.Unlock()
			return aheadJobStatus(h, recent) == "" && h.rateLimiter.running[wsID] == 0
		})

		// The next process has only the database.
		next := &aheadBuilds{}
		h2 := NewProvisioningHandler(h.db, newTestLogger(), nil, nil, nil, nil, "", nil)
		h2.provisioner = h.provisioner
		h2.provisionOverride = next.provision
		h2.refreshQuiet = 20 * time.Millisecond
		h2.SetPrepareAhead(true)
		t.Cleanup(h2.Stop)
		h2.RefreshRecentCrews()
		aheadEventually(t, "refresh after the restart", func() bool { return aheadJobStatus(h2, recent) == "completed" })
	})

	t.Run("a failure does not stop the next crew", func(t *testing.T) {
		h, builds, _, wsID := aheadRig(t)
		h.refreshQuiet = 20 * time.Millisecond
		broken := aheadCrew(t, h, wsID, "broken", "CLAUDE_CODE")
		next := aheadCrew(t, h, wsID, "next", "CLAUDE_CODE")
		chat(t, h, wsID, "broken", ago(time.Minute))
		chat(t, h, wsID, "next", ago(time.Hour))
		builds.run = func(_ context.Context, n int) error {
			if n == 1 {
				return errors.New("registry unreachable")
			}
			return nil
		}
		h.RefreshRecentCrews()
		aheadEventually(t, "next crew", func() bool { return aheadJobStatus(h, next) == "completed" })
		if s := aheadJobStatus(h, broken); s != "failed" || len(builds.seen()) != 2 {
			t.Fatalf("broken %q after %d builds", s, len(builds.seen()))
		}
	})

	t.Run("bounded, and off when switched off or short of space", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			enabled bool
			free    uint64
			want    int
		}{
			{"bounded", true, 1 << 50, refreshMaxCrews},
			{"off", false, 1 << 50, 0},
			{"short of space", true, 1, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h, builds, _, wsID := aheadRig(t)
				h.refreshQuiet = 4 * time.Millisecond
				h.SetPrepareAhead(tc.enabled)
				h.buildStorage = aheadSpace(t, tc.free)
				for i := range refreshMaxCrews + 2 {
					slug := "many-" + string(rune('a'+i))
					aheadCrew(t, h, wsID, slug, "CLAUDE_CODE")
					chat(t, h, wsID, slug, ago(time.Duration(i)*time.Hour))
				}
				h.RefreshRecentCrews()
				if tc.want > 0 {
					aheadEventually(t, "builds", func() bool { return len(builds.seen()) == tc.want })
				}
				time.Sleep(150 * time.Millisecond)
				if n := len(builds.seen()); n != tc.want {
					t.Fatalf("%d builds, want %d", n, tc.want)
				}
			})
		}
	})
}

// Another build can fill the disk while this one waits for its turn, so what
// counts is the last check, made by the provisioner itself.
func TestBuildAhead_NeverFreesSpaceWhenItsTurnComes(t *testing.T) {
	type request func(h *ProvisioningHandler, crew, wsID string)
	prepare := func(h *ProvisioningHandler, crew, wsID string) { h.PrepareAhead(crew, wsID) }
	refresh := func(h *ProvisioningHandler, _, _ string) { h.RefreshRecentCrews() }
	person := func(h *ProvisioningHandler, crew, wsID string) {
		_, _ = h.EnqueueForCrew(context.Background(), crew, wsID)
	}
	prepareAgain := func(h *ProvisioningHandler, crew, wsID string) {
		res, err := h.enqueueBuild(context.Background(), crew, wsID, provisionBuildRequest{automatic: true, ahead: &aheadBuild{}})
		if err != nil || !res.AlreadyRunning {
			t.Errorf("the second preparation did not join: %+v %v", res, err)
		}
	}
	for _, tc := range []struct {
		name    string
		start   request
		join    request // arrives just before the last check
		reclaim int32
		status  string
	}{
		{"created by onboarding", prepare, nil, 0, ""},
		{"refreshed after an upgrade", refresh, nil, 0, ""},
		{"asked for by a person", person, nil, 1, "failed"},
		{"prepared twice", prepare, prepareAgain, 0, ""},
		{"refreshed and prepared", refresh, prepareAgain, 0, ""},
		{"prepared, then asked for", prepare, person, 1, "failed"},
		{"asked for, then prepared", person, prepareAgain, 1, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _, wsID := aheadRig(t)
			h.provisionOverride = nil // the real provisioner makes the last check
			h.refreshQuiet = 20 * time.Millisecond
			crew := aheadCrew(t, h, wsID, "space", "CLAUDE_CODE")
			if _, err := h.db.Exec(`UPDATE crews SET devcontainer_config = '{"image":"debian:12"}' WHERE id = ?`, crew); err != nil {
				t.Fatal(err)
			}
			if _, err := h.db.Exec(`INSERT INTO chats (id, agent_id, workspace_id, last_activity_at) VALUES ('chat-space', 'agent-space', ?, ?)`,
				wsID, time.Now().UTC().Format(time.RFC3339)); err != nil {
				t.Fatal(err)
			}
			var checks, reclaims atomic.Int32
			var free atomic.Uint64
			free.Store(1 << 40)
			check := aheadSpace(t, 0)
			check.imageUsage = func(context.Context) (diskusage.Stats, error) {
				return diskusage.Stats{FreeBytes: free.Load()}, nil
			}
			check.reclaim = func(context.Context) imageReclaimResult { reclaims.Add(1); return imageReclaimResult{} }
			h.buildStorage = check
			h.provisioner.SetBuildPreflight(func(ctx context.Context) error {
				free.Store(1 << 30) // filled while this build waited
				if tc.join != nil {
					tc.join(h, crew, wsID)
				}
				defer checks.Add(1)
				return check.check(ctx)
			})
			tc.start(h, crew, wsID)
			aheadEventually(t, "the last check", func() bool { return checks.Load() > 0 })
			aheadEventually(t, "the outcome", func() bool { return aheadJobStatus(h, crew) == tc.status })
			time.Sleep(100 * time.Millisecond)
			if got := reclaims.Load(); got != tc.reclaim || checks.Load() != 1 {
				t.Fatalf("cleaned up %d times, want %d; %d checks", got, tc.reclaim, checks.Load())
			}
		})
	}
}

// A person who asks while the build is under way gets the ordinary check.
func TestBuildAhead_BecomesOrdinaryWhenSomebodyWaits(t *testing.T) {
	h, _, _, wsID := aheadRig(t)
	crew := aheadCrew(t, h, wsID, "joined", "CLAUDE_CODE")
	job := covJob(crew)
	job.ahead = &aheadBuild{}
	h.jobs[crew] = job
	ctx, stop := h.aheadContext(t.Context(), job)
	defer stop()
	reclaims := 0
	check := aheadSpace(t, 1<<30)
	check.reclaim = func(context.Context) imageReclaimResult { reclaims++; return imageReclaimResult{} }
	if err := check.check(ctx); !errors.Is(err, errNoRoomAhead) || reclaims != 0 {
		t.Fatalf("ahead: %v, %d clean-ups", err, reclaims)
	}
	if res, err := h.EnqueueForCrew(t.Context(), crew, wsID); err != nil || !res.AlreadyRunning {
		t.Fatalf("join: %+v %v", res, err)
	}
	if err := check.check(ctx); errors.Is(err, errNoRoomAhead) || !errors.Is(err, ErrBuildStorage) || reclaims != 1 {
		t.Fatalf("awaited: %v, %d clean-ups", err, reclaims)
	}
	if h.withdrawAhead(job, errNoRoomAhead) {
		t.Fatal("a build somebody waits for was withdrawn")
	}
}
