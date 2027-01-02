package api

// ProvisionJob lifecycle + status / trigger / rebuild handlers.
// Extracted from crew_provisioning.go for readability — no behavioral
// change. Public handler entry points (ProvisionStatus, ProvisionTrigger,
// ProvisionRebuild) are unchanged.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/crewship-ai/crewship/internal/askforms"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/setupfail"
	"github.com/crewship-ai/crewship/internal/toolchain"
	"github.com/crewship-ai/crewship/internal/ws"
)

// provisionLogTailCap bounds the in-memory ring buffer of progress messages
// that ProvisionStatus returns to clients connecting mid-build (e.g. after a
// page reload). 50 is plenty for the longest realistic build (1 pull + ~30
// features + mise + commit) without growing the JSON response unboundedly.
const provisionLogTailCap = 50

// finishLocked wakes all synchronous callers. The job status and signal
// share h.mu so a caller cannot miss completion while registering.
func (job *ProvisionJob) finishLocked(status string) {
	job.Status = status
	if job.done != nil {
		close(job.done)
		job.done = nil
	}
}

type ProvisionJob struct {
	done              chan struct{} // created by the first synchronous waiter under h.mu
	CrewID            string
	Status            string // "pending", "running", "completed", "failed"
	StartedAt         time.Time
	CompletedAt       *time.Time
	Error             string
	CachedImage       string
	ConfigHash        string
	adapters          []string             // adapter snapshot used by this build; guarded by mu
	implicitConfig    bool                 // origin of the effective config for this build attempt
	waitingForSlot    bool                 // guarded by h.mu until admission
	slotWaitErr       error                // retained for a message attached after timeout
	failure           error                // the failure behind Error, safe to show; guarded by mu
	forceRebuild      bool                 // immutable after admission
	ahead             *aheadBuild          // set while nobody waits for this build; guarded by mu
	recheck           chan struct{}        // asks the running attempt to compare its definition; guarded by mu
	requestGeneration uint64               // requests coalesced since the last reload; guarded by mu
	builtDefinition   *provisionDefinition // successful final attempt; guarded by mu

	Step      int       // 1-based current milestone
	Total     int       // total milestones; 0 until the first progress event
	Message   string    // human-readable description of current step
	StepStart time.Time // wall clock at last step transition (for ETA hints)
	LogTail   []string  // ring buffer of past progress messages, cap = provisionLogTailCap

	// Steps is the full ordered checklist emitted up front via Provisioner's
	// WithPlan callback. Lets a UI render every row at once (done/active/
	// pending) instead of revealing them one at a time. Empty until the
	// goroutine seeds it; remains populated through completed/failed for
	// reload-replay via the GET endpoint.
	Steps []string

	// Pending holds the deferred messages in arrival order. Each saved turn
	// (identified by its trigger message id) is kept and run on its own; only a
	// repeated attach of the same turn replaces its entry. Other humans and
	// newly admitted epochs retain independent work.
	// Attached while the crew's auto-provision job is running.
	//
	// Drained (read, then set to nil) in the SAME h.mu critical section that
	// flips Status to a terminal value ("completed"/"failed") — see
	// runProvisioning's success path, markJobFailed, and the panic-recovery
	// defer. That atomicity is the whole at-most-once guarantee: a message
	// attached before the flip is captured by the drain and resumed by the
	// completion goroutine; a message attached after the flip finds Status
	// already terminal and AttachPendingMessage resumes it immediately
	// instead of adding to a map nobody will ever drain again. There is no
	// interleaving where both the drain and a late attach see the same entry.
	Pending []chatbridge.PendingChatMessage `json:"-"`
}

// orphanGCClient is the minimal slice of the Docker API used by the orphan-GC
// sweepers and CacheList. Exists as an interface so tests can swap in a fake

// Fallbacks for ratelimitcfg.KeyProvMaxConcurrentWS / KeyProvMaxStartsPerMin,
// used when no store is installed. Keep them in step with the registry — a
// mismatch means a store-less path enforces a limit nobody configured.
const (
	maxConcurrentProvisionsPerWorkspace = 32
	maxProvisionStartsPerMinute         = 120
)

// Allow one extra batch of first builds at the default concurrency, even
// when the operator raises it. This bounds waiting crews and their timers.
// Each chat holds at most 20 messages, with no fixed memory cap across chats.
const maxWaitingBuildsPerWorkspace = maxConcurrentProvisionsPerWorkspace

var errBuildWaitExpired = errors.New(setupfail.NoBuildSlot)

// provisionRateLimiter tracks in-flight provisions per workspace and caps the
// number of starts per sliding 1-minute window. In-memory only; single-instance

type provisionRateLimiter struct {
	mu           sync.Mutex
	reserved     map[string]int         // slots reserved for waiting follow-ups
	running      map[string]int         // workspace_id -> current concurrent count
	recentStarts map[string][]time.Time // workspace_id -> start timestamps in last minute
}

func newProvisionRateLimiter() *provisionRateLimiter {
	return &provisionRateLimiter{
		reserved:     make(map[string]int),
		running:      make(map[string]int),
		recentStarts: make(map[string][]time.Time),
	}
}

// tryAcquire attempts to reserve a provisioning slot for the given workspace.
// Returns an error describing the limit hit when capacity is exhausted.
// Successful acquires must be paired with release().
func (r *provisionRateLimiter) tryAcquire(workspaceID string) error {
	return r.acquire(workspaceID, false)
}

// A follow-up reserves its predecessor's place before that job releases it.
// Only reserved waiters may use those places. They still check the live
// concurrency and start limits, including after a limit reduction.
func (r *provisionRateLimiter) acquire(workspaceID string, reserved bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Prune stale timestamps (older than 1 minute).
	now := time.Now()
	cutoff := now.Add(-1 * time.Minute)
	starts := r.recentStarts[workspaceID]
	fresh := starts[:0]
	for _, t := range starts {
		if t.After(cutoff) {
			fresh = append(fresh, t)
		}
	}
	r.recentStarts[workspaceID] = fresh

	// Limits are runtime-tunable via the admin Rate Limiters console; the
	// constants remain the shipped defaults and a defensive floor.
	maxConcurrent := ratelimitcfg.Int(ratelimitcfg.KeyProvMaxConcurrentWS)
	if maxConcurrent < 1 {
		maxConcurrent = maxConcurrentProvisionsPerWorkspace
	}
	maxStarts := ratelimitcfg.Int(ratelimitcfg.KeyProvMaxStartsPerMin)
	if maxStarts < 1 {
		maxStarts = maxProvisionStartsPerMinute
	}

	if !reserved && r.reserved[workspaceID] > 0 && r.running[workspaceID]+r.reserved[workspaceID] >= maxConcurrent {
		return fmt.Errorf("%w: workspace capacity reserved for pending builds", ErrRateLimited)
	}
	if r.running[workspaceID] >= maxConcurrent {
		return fmt.Errorf("%w: %d concurrent provisions already running (max %d)",
			ErrRateLimited, r.running[workspaceID], maxConcurrent)
	}
	if len(fresh) >= maxStarts {
		return fmt.Errorf("%w: %d provisions started in last minute (max %d)",
			ErrRateLimited, len(fresh), maxStarts)
	}

	r.running[workspaceID]++
	r.recentStarts[workspaceID] = append(fresh, now)
	return nil
}

func (r *provisionRateLimiter) reserveFollowUp(workspaceID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reserved[workspaceID]++
}

func (r *provisionRateLimiter) releaseReservation(workspaceID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reserved[workspaceID]--
	if r.reserved[workspaceID] == 0 {
		delete(r.reserved, workspaceID)
	}
}

// release decrements the concurrent-provision counter. Safe to call multiple
// times per workspace; will not go below zero.
func (r *provisionRateLimiter) release(workspaceID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running[workspaceID] > 0 {
		r.running[workspaceID]--
	}
}

// NewProvisioningHandler creates a ProvisioningHandler with the given database and logger.
// Fetchers may be nil; in that case the handler falls back to the embedded catalogs.
// If docker is nil, the provisioner is disabled and ProvisionTrigger returns 503.
// wsHub may be nil — provisioning still works, but live progress events won't reach

func (h *ProvisioningHandler) cleanupOldJobs() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	const ttl = 1 * time.Hour
	for crewID, job := range h.jobs {
		if job.Status != "completed" && job.Status != "failed" {
			continue
		}
		if job.CompletedAt == nil {
			continue
		}
		if now.Sub(*job.CompletedAt) > ttl {
			delete(h.jobs, crewID)
		}
	}
}

// startJobCleanupRoutine runs cleanupOldJobs every 10 minutes.
// Shuts down when ctx is cancelled.

func (h *ProvisioningHandler) startJobCleanupRoutine(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.cleanupOldJobs()
		}
	}
}

// CatalogList returns the devcontainer feature catalog, optionally filtered
// by a search query parameter. Data comes from the dynamic fetcher when
// available; otherwise from the embedded fallback.

func (h *ProvisioningHandler) ProvisionStatus(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	crewID := r.PathValue("crewId")
	if crewID == "" {
		replyError(w, http.StatusBadRequest, "crew ID is required")
		return
	}

	var devcontainerConfig, cachedImage, cfgHash, slug, resolvedFeatures, miseConfig, requirementsJSON sql.NullString
	err := h.db.QueryRowContext(r.Context(),
		`SELECT devcontainer_config, cached_image, config_hash, slug, resolved_features, mise_config, cached_requirements
		 FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		crewID, workspaceID,
	).Scan(&devcontainerConfig, &cachedImage, &cfgHash, &slug, &resolvedFeatures, &miseConfig, &requirementsJSON)

	if err == sql.ErrNoRows {
		replyError(w, http.StatusNotFound, "crew not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "query crew provisioning status", err)
		return
	}

	visible, err := mayReadCrewSetup(r.Context(), h.db, r, crewID)
	if err != nil {
		replyInternalError(w, h.logger, "read crew Manage grant", err)
		return
	}

	// Determine status -- check in-memory jobs first, then fall back to DB.
	h.mu.RLock()
	job, hasJob := h.jobs[crewID]
	h.mu.RUnlock()

	resp := map[string]any{
		"environment": summarizeCrewEnvironment(nullStringPtr(devcontainerConfig), nullStringPtr(miseConfig), visible),
		// Surfaced separately so a crew running on a default it never chose
		// is visible rather than silently indistinguishable from one an
		// operator explicitly configured (database.CrewDevcontainerIsDefaulted).
		"devcontainer_config_defaulted": database.CrewDevcontainerIsDefaulted(devcontainerConfig.String, devcontainerConfig.Valid),
		"cached_image":                  nullStringPtr(cachedImage),
		"config_hash":                   nullStringPtr(cfgHash),
	}

	if visible {
		// The EFFECTIVE config, not the raw column: a crew with no config of
		// its own is about to be (or already was) provisioned from
		// database.DefaultCrewDevcontainerConfig, not refused.
		resp["devcontainer_config"] = database.EffectiveCrewDevcontainerConfig(devcontainerConfig.String, devcontainerConfig.Valid)
	}

	// Report desired selectors separately from evidence belonging to a built
	// image. Old requirements retained during rebuild are not the new artifact.
	var built *devcontainer.ToolchainInventory
	if cachedImage.Valid && cachedImage.String != "" && requirementsJSON.Valid {
		var requirements devcontainer.AggregatedRequirements
		if json.Unmarshal([]byte(requirementsJSON.String), &requirements) == nil {
			built = requirements.Toolchain
		}
	}
	var requested []devcontainer.ToolchainRequest
	effective := database.EffectiveCrewDevcontainerConfig(devcontainerConfig.String, devcontainerConfig.Valid)
	if cfg, err := devcontainer.ParseBytes([]byte(effective)); err == nil {
		if adapters, err := crewAgentAdapters(r.Context(), h.db, crewID); err == nil {
			requested, _ = devcontainer.RequestedToolchain(cfg, miseConfig.String, adapters)
			for i := range requested {
				if !visible && !plainToolVersion.MatchString(requested[i].Selector) {
					requested[i].Selector = ""
				}
			}
		}
	}
	resp["toolchain"] = map[string]any{"requested": requested, "built": built}

	// What the image is actually made of. Omit unrecorded (SQL NULL) or
	// invalid JSON provenance. Valid stored [] and null remain distinct
	// responses: "no features" versus "unknown" (#1779).
	if resolvedFeatures.Valid {
		var recs []devcontainer.FeatureRecord
		if err := json.Unmarshal([]byte(resolvedFeatures.String), &recs); err == nil {
			for i := range recs {
				if !visible {
					recs[i].Ref = readableFeatureRef(recs[i].Ref)
				}
			}
			resp["resolved_features"] = recs
		}
	}

	status := "idle"
	if hasJob {
		// Snapshot progress fields under the lock so the response is internally
		// consistent (step / total / message all reflect the same moment).
		h.mu.RLock()
		status = job.Status
		if job.Error != "" {
			resp["error"] = job.Error
		}
		if job.Status == "pending" && job.waitingForSlot {
			resp["message"] = "Waiting for a build slot."
		} else if job.Total > 0 {
			resp["step"] = job.Step
			resp["total"] = job.Total
			resp["message"] = job.Message
		}
		if len(job.Steps) > 0 {
			steps := make([]string, len(job.Steps))
			copy(steps, job.Steps)
			resp["steps"] = steps
		}
		if len(job.LogTail) > 0 {
			tail := make([]string, len(job.LogTail))
			copy(tail, job.LogTail)
			resp["log_tail"] = tail
		}
		startedAt := job.StartedAt.Format(time.RFC3339)
		var completedAt string
		if job.CompletedAt != nil {
			completedAt = job.CompletedAt.Format(time.RFC3339)
		}
		h.mu.RUnlock()
		resp["started_at"] = startedAt
		if completedAt != "" {
			resp["completed_at"] = completedAt
		}
	} else if fail, ok := h.latestBuildFailure(r.Context(), workspaceID, crewID); ok {
		// No live job, but the crew's most recent BUILD outcome was a
		// failure — surface it durably (#829) from the journal so the
		// BuildKit stderr tail explaining WHY is visible after the
		// in-memory job's TTL / a server restart, not just live.
		status = "failed"
		if fail.errMsg != "" {
			resp["error"] = fail.errMsg
		}
		if len(fail.logTail) > 0 {
			resp["log_tail"] = fail.logTail
		}
		if fail.at != "" {
			resp["completed_at"] = fail.at
		}
	} else if cachedImage.Valid && cachedImage.String != "" {
		status = "completed"
	}
	resp["status"] = status

	// During a build the previous image is still the selected one, so a
	// runtime census cannot describe whether the new image needs a restart.
	// Skip it while publishing progress; even after a build the count is
	// advisory and must not keep status polls waiting for the runtime.
	resp["agents_pending_restart"] = 0
	if status != "pending" && status != "running" && cachedImage.Valid && cachedImage.String != "" && slug.Valid && slug.String != "" {
		resp["agents_pending_restart"] = h.agentsPendingRestartCount(r.Context(), crewID, slug.String, cachedImage.String)
	}

	writeJSON(w, http.StatusOK, resp)
}

// durableBuildFailure is the post-hoc view of a feature-build failure,
// reconstructed from the journal when no in-memory job survives.
type durableBuildFailure struct {
	errMsg  string
	logTail []string
	at      string
}

// latestBuildFailure reports whether the crew's most recent provisioning
// outcome was a failure, returning the persisted error + (when available) the
// scrubbed BuildKit tail. It reads the newest terminal among build_failed /
// failed / complete (List returns newest-first) so a failure later fixed by a
// successful rebuild does not linger as "failed".
//
// Two rows can describe one failed build: the enriched provisioning.build_failed
// (error + tail) emitted mid-build, and the coarse provisioning.failed emitted
// by markJobFailed just after. We surface the failure off whichever is newest,
// then recover the tail from the most recent build_failed. This closes two
// fail-open gaps: a build that failed with an EMPTY tail (no build_failed row)
// still surfaces via provisioning.failed, and a plain provisioning.failed is no
// longer invisible to status.
func (h *ProvisioningHandler) latestBuildFailure(ctx context.Context, workspaceID, crewID string) (durableBuildFailure, bool) {
	terminal, _, err := journal.List(ctx, h.db, journal.Query{
		WorkspaceID: workspaceID,
		CrewID:      crewID,
		Types: []journal.EntryType{
			journal.EntryProvisioningBuildFailed,
			journal.EntryProvisioningFailed,
			journal.EntryProvisioningComplete,
		},
		Limit: 1,
	})
	if err != nil || len(terminal) == 0 {
		return durableBuildFailure{}, false
	}
	e := terminal[0]
	if e.Type == journal.EntryProvisioningComplete {
		return durableBuildFailure{}, false // most recent outcome was a success
	}

	out := durableBuildFailure{at: e.TS.Format(time.RFC3339)}
	out.errMsg = payloadString(e.Payload, "error")
	return out, true
}

// payloadString reads a string value from a journal payload, tolerating a nil
// map / missing key / non-string value.
func payloadString(payload map[string]any, key string) string {
	if payload == nil {
		return ""
	}
	s, _ := payload[key].(string)
	return s
}

// EnqueueResult captures the outcome of EnqueueForCrew so callers can tell
// "started a fresh build" from "build was already running" without having to
// double-check the in-memory jobs map.
type EnqueueResult struct {
	job            *ProvisionJob // exact build admitted or joined under h.mu
	Started        bool          // true when a new goroutine was spawned
	AlreadyRunning bool          // true when a job for this crew was pending/running
	Status         string        // existing job status, including a queued rebuild
}

// ErrProvisionerUnavailable is returned by EnqueueForCrew when the handler
// has no Docker client wired up. ErrCrewNotFound signals a load-time issue;
// ErrRateLimited surfaces the per-workspace cap; ErrInvalidCrewID covers
// caller-side argument validation. Callers MUST use errors.Is for matching —
// the rate-limit case wraps the sentinel with fmt.Errorf("%w: ...", ...) so
// the message can carry the actual counts.
//
// ErrCrewNoDevcontainer is kept but is now unreachable from EnqueueForCrew:
// database.EffectiveCrewDevcontainerConfig means every crew resolves to a
// usable config (its own, or the default), so there is no longer a "no
// devcontainer" case to refuse. It is not deleted because ProvisionTrigger's
// error-to-HTTP-status switch still names it (dead but harmless — matching an
// error that provably cannot occur is not a bug), and deleting a public
// sentinel is a breaking change for any external caller matching on it. If a
// future caller finds a real path that can still hit "there is truly nothing
// to provision", it has a name to return.
var (
	ErrProvisionerUnavailable = fmt.Errorf("provisioner not available (Docker client not configured)")
	ErrCrewNotFound           = fmt.Errorf("crew not found")
	ErrCrewNoDevcontainer     = fmt.Errorf("crew has no devcontainer_config to provision")
	ErrRateLimited            = fmt.Errorf("rate limited")
	ErrInvalidCrewID          = fmt.Errorf("invalid crew ID")
)

// SelectedEnvironmentUnavailableError: the crew's selected environment image
// is not on this host (a recovered instance on a clean host, or an image
// removed by hand). Provisioning would silently replace it, so it is refused
// until the image is restored or the crew is rebuilt explicitly. Error keeps
// the runtime's own text for logs and chat notes.
type SelectedEnvironmentUnavailableError struct {
	Ref string
	err error
}

func (e *SelectedEnvironmentUnavailableError) Error() string { return e.err.Error() }
func (e *SelectedEnvironmentUnavailableError) Unwrap() error { return e.err }

// Is lets the chat recognise the refusal without importing this package.
func (e *SelectedEnvironmentUnavailableError) Is(target error) bool {
	return target == chatbridge.ErrEnvironmentMissing
}

// Detail is the actionable sentence an API caller shows.
func (e *SelectedEnvironmentUnavailableError) Detail() string {
	return fmt.Sprintf("the crew's selected environment image %s is not present on this host; restore its image or explicitly rebuild the crew (crewship crew rebuild <crew>)", e.Ref)
}

// EnqueueForCrew requests automatic preparation. The first chat message
// needs a job to attach to even when the workspace has no free slots.
func (h *ProvisioningHandler) EnqueueForCrew(ctx context.Context, crewID, workspaceID string) (EnqueueResult, error) {
	return h.enqueueBuild(ctx, crewID, workspaceID, provisionBuildRequest{automatic: true})
}

// Explicit HTTP requests can retry on 429.
func (h *ProvisioningHandler) enqueueForCrew(ctx context.Context, crewID, workspaceID string, forceRebuild bool) (EnqueueResult, error) {
	return h.enqueueBuild(ctx, crewID, workspaceID, provisionBuildRequest{forceRebuild: forceRebuild})
}

type provisionBuildRequest struct {
	automatic    bool
	ahead        *aheadBuild // set when nobody waits for the result
	forceRebuild bool
	previous     *ProvisionJob
}

// coalesceBuildLocked requires h.mu. A queued follow-up can still take
// a cache bypass request. Admission freezes the build options.
// Only a request somebody waits for makes a build made ahead an ordinary one.
func (h *ProvisioningHandler) coalesceBuildLocked(crewID string, force, ahead bool) (EnqueueResult, bool) {
	job := h.jobs[crewID]
	if job == nil || (job.Status != "pending" && job.Status != "running") {
		return EnqueueResult{}, false
	}
	if !ahead {
		job.ahead = nil // somebody waits for this build now
	}
	job.requestGeneration++
	if job.recheck != nil {
		select {
		case job.recheck <- struct{}{}:
		default: // a check that has not started yet covers this request too
		}
	}
	if force && job.waitingForSlot {
		job.forceRebuild = true
		return EnqueueResult{job: job, Status: "pending"}, true
	}
	return EnqueueResult{job: job, AlreadyRunning: true, Status: job.Status}, true
}

func (h *ProvisioningHandler) enqueueBuild(ctx context.Context, crewID, workspaceID string, request provisionBuildRequest) (EnqueueResult, error) {
	if h.provisioner == nil {
		return EnqueueResult{}, ErrProvisionerUnavailable
	}
	if crewID == "" {
		return EnqueueResult{}, ErrInvalidCrewID
	}
	if request.ahead == nil || !request.ahead.yields {
		h.yieldRefresh(crewID)
	}

	var devcontainerCfg, miseCfg, runtimeImage, selectedImage sql.NullString
	err := h.db.QueryRowContext(ctx,
		`SELECT devcontainer_config, mise_config, runtime_image, cached_image
		 FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		crewID, workspaceID,
	).Scan(&devcontainerCfg, &miseCfg, &runtimeImage, &selectedImage)
	if err == sql.ErrNoRows {
		return EnqueueResult{}, ErrCrewNotFound
	}
	if err != nil {
		return EnqueueResult{}, fmt.Errorf("query crew: %w", err)
	}
	// A crew with no config of its own provisions from
	// database.DefaultCrewDevcontainerConfig rather than being refused — this
	// used to be `if !devcontainerCfg.Valid || devcontainerCfg.String == ""
	// { return ErrCrewNoDevcontainer }`, which is exactly the bug: it left
	// crew_templates.go / onboarding.go / recipes.go / internal_status.go
	// crews (all four omit devcontainer_config on INSERT) permanently
	// unprovisionable, so they ran on bare debian:bookworm-slim and the agent
	// died with exit 127. effectiveCfg is never empty, so ErrCrewNoDevcontainer
	// can no longer be returned from here.
	effectiveCfg := database.EffectiveCrewDevcontainerConfig(devcontainerCfg.String, devcontainerCfg.Valid)

	// First lock-and-check: if a job is already pending/running, fast-path
	// out without touching the rate limiter — no slot needed for a request
	// we're not actually starting.
	h.mu.Lock()
	if err := h.refreshMayStartLocked(request.ahead); err != nil {
		h.mu.Unlock()
		return EnqueueResult{}, err
	}
	if result, ok := h.coalesceBuildLocked(crewID, request.forceRebuild, request.ahead != nil); ok {
		h.mu.Unlock()
		return result, nil
	}
	h.mu.Unlock()

	if !request.forceRebuild {
		if _, err := resourcelifecycle.Images(h.db).Preserve(ctx, []resourcelifecycle.ImageReference{{Ref: selectedImage.String, Required: selectedImage.String != ""}}); err != nil {
			if cerrdefs.IsNotFound(err) {
				return EnqueueResult{}, &SelectedEnvironmentUnavailableError{Ref: selectedImage.String, err: err}
			}
			return EnqueueResult{}, err
		}
	}

	// A selected image can be present but lack the current agent's CLI.
	// Preserve already rejected missing images. Check coverage outside mu
	// so a chat that needs a replacement can use the bounded build queue.
	canWait := request.previous != nil
	if !canWait && request.automatic {
		if selectedImage.String == "" {
			canWait = request.ahead == nil || !request.ahead.yields
		} else if request.ahead == nil {
			needsBuild, ready, _, err := crewImageReady(ctx, h.db, crewID, workspaceID, nil)
			canWait = err == nil && needsBuild && !ready
		}
	}

	// Reserve and publish under the same lock so a concurrent retry sees
	// the winner without consuming a second start. Never sleep under mu.
	h.mu.Lock()
	if err := h.refreshMayStartLocked(request.ahead); err != nil {
		h.mu.Unlock()
		return EnqueueResult{}, err
	}
	if result, ok := h.coalesceBuildLocked(crewID, request.forceRebuild, request.ahead != nil); ok {
		h.mu.Unlock()
		return result, nil
	}
	if request.previous != nil && h.jobs[crewID] != request.previous {
		// A newer job already handled this generation, possibly to completion.
		h.mu.Unlock()
		return EnqueueResult{}, nil
	}
	admissionErr := h.rateLimiter.tryAcquire(workspaceID)
	if admissionErr != nil && (!canWait || !errors.Is(admissionErr, ErrRateLimited)) {
		h.mu.Unlock()
		return EnqueueResult{}, admissionErr
	}
	followUp := request.previous != nil
	if admissionErr != nil && followUp {
		h.rateLimiter.reserveFollowUp(workspaceID)
	} else if admissionErr != nil {
		// Both coalescing checks have already run. Joining an existing job
		// is still possible when this workspace cannot accept another crew.
		if h.waitingByWorkspace[workspaceID] >= maxWaitingBuildsPerWorkspace {
			h.mu.Unlock()
			return EnqueueResult{}, chatbridge.ErrBuildQueueFull
		}
		h.waitingByWorkspace[workspaceID]++
	}
	// Cache bypass belongs to this job. Keep the previous artifact and its
	// contract until saveProvisionResult publishes a successful replacement.
	// A failed rebuild must not erase the last usable environment.
	job := &ProvisionJob{
		waitingForSlot: admissionErr != nil,
		forceRebuild:   request.forceRebuild,
		CrewID:         crewID,
		Status:         "pending",
		StartedAt:      time.Now(),
	}
	job.implicitConfig = database.CrewDevcontainerIsDefaulted(devcontainerCfg.String, devcontainerCfg.Valid)
	job.ahead = request.ahead
	h.jobs[crewID] = job
	h.mu.Unlock()

	finish := beginBackgroundWork()
	go func() {
		defer finish()
		if admissionErr != nil {
			err := h.waitForBuildSlot(workspaceID, followUp)
			h.mu.Lock()
			if !followUp {
				h.waitingByWorkspace[workspaceID]--
				if h.waitingByWorkspace[workspaceID] == 0 {
					delete(h.waitingByWorkspace, workspaceID)
				}
			}
			job.slotWaitErr = err
			h.mu.Unlock()
			if err != nil {
				h.markJobFailed(job, workspaceID, err)
				return
			}
		}
		h.runProvisioning(crewID, workspaceID, effectiveCfg, miseCfg.String, runtimeImage.String, job)
	}()
	if admissionErr != nil {
		return EnqueueResult{job: job, Started: true, Status: "pending"}, nil
	}
	h.logger.Info("provisioning triggered", "crew_id", crewID)
	return EnqueueResult{job: job, Started: true}, nil
}

// Each pending crew waits independently. Both the concurrency limit and
// the rolling start budget must admit it before runProvisioning owns a slot.
func (h *ProvisioningHandler) waitForBuildSlot(workspaceID string, followUp bool) error {
	if followUp {
		defer h.rateLimiter.releaseReservation(workspaceID)
	}
	ctx := h.bgCtx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeoutCause(ctx, 30*time.Minute, errBuildWaitExpired)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ticker.C:
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			if err := h.rateLimiter.acquire(workspaceID, followUp); !errors.Is(err, ErrRateLimited) {
				return err
			}
		}
	}
}

// resumeMessageTimeout bounds a resumed message's own run — same ballpark as
// a live chat send would get from its adapter/orchestrator layer. This is a
// ceiling on the RESUME call itself, not on the provisioning job (which has
// its own 30-minute budget in runProvisioning); by the time resumeMessage
// runs, the build already finished.
const resumeMessageTimeout = 10 * time.Minute

// maxPendingPerChat bounds how many saved turns of one chat may wait for a
// crew build. Past it the send is refused with a visible error instead of
// queueing without limit behind a long build.
const maxPendingPerChat = 20

// busyResumeRetries and busyResumeDelay bound the wait for a chat's live run to
// end before a saved queued turn is reported as not run (about 1 minute).
const (
	busyResumeRetries = 5
	busyResumeDelay   = 2 * time.Second
)

func pendingMessageKey(msg chatbridge.PendingChatMessage) string {
	key, _ := json.Marshal([]any{msg.ChatID, msg.UserID, msg.Opts.HumanAuthority, msg.Opts.OriginalTriggerMessageID})
	return string(key)
}

// AttachPendingMessage attaches a chat send that chatbridge.Bridge deferred
// (HandleChatMessage's auto-provision branch) to crewID's tracked
// provisioning job, so the job resumes or fails the message exactly once when
// it reaches a terminal state. See ProvisionJob.Pending for the at-most-once
// mechanics this relies on: Pending is keyed by chat, sender and authority (a repeated attach within
// the same admission epoch coalesces rather than queuing a duplicate) and is drained
// atomically with the job's Status transition, so a late attach — the job
// already went terminal by the time this call takes the lock — resumes or
// fails the message immediately instead of writing into a map nobody will
// ever drain again.
//
// Returns false only when no job is tracked for crewID at all. That should
// not happen immediately after EnqueueForCrew (which is always the caller's
// preceding step), but is not treated as fatal: the crew_provisioning event
// HandleChatMessage already streamed told the user what is happening.
func (h *ProvisioningHandler) AttachPendingMessage(crewID string, msg chatbridge.PendingChatMessage) bool {
	h.mu.Lock()
	job, ok := h.jobs[crewID]
	if !ok {
		h.mu.Unlock()
		return false
	}
	switch job.Status {
	case "pending", "running":
		// A turn that was saved on its own keeps its own entry, so none is
		// dropped. Only the same turn attached twice (or turns without a
		// trigger id, from the same sender and authority) is replaced.
		key := pendingMessageKey(msg)
		replaced := false
		queued := 0
		for i := range job.Pending {
			if job.Pending[i].ChatID == msg.ChatID {
				queued++
			}
		}
		for i := range job.Pending {
			if pendingMessageKey(job.Pending[i]) == key {
				job.Pending[i] = msg
				replaced = true
				break
			}
		}
		if !replaced {
			if queued >= maxPendingPerChat {
				// The turn is saved but will not run; the caller tells the user.
				h.mu.Unlock()
				return false
			}
			job.Pending = append(job.Pending, msg)
		}
		h.mu.Unlock()
		return true
	case "completed":
		h.mu.Unlock()
		h.spawnResumeMessage(msg, nil)
		return true
	case "failed":
		buildErr := job.slotWaitErr
		if buildErr == nil {
			buildErr = job.failure
		}
		if buildErr == nil {
			buildErr = errors.New(setupfail.Text(job.Error))
		}
		h.mu.Unlock()
		h.spawnResumeMessage(msg, buildErr)
		return true
	default:
		// Unknown/unreachable status — fail closed rather than silently drop.
		h.mu.Unlock()
		return false
	}
}

// waitingMessage is a message on its way from a finished build to its run.
type waitingMessage struct {
	chatbridge.PendingChatMessage
	ctx  context.Context
	stop *ws.RunStop
}

// waitLocked makes messages ones that a stop finds. Callers hold h.mu.
func (h *ProvisioningHandler) waitLocked(messages ...chatbridge.PendingChatMessage) []waitingMessage {
	if h.resumeWaits == nil {
		h.resumeWaits = make(map[*ws.RunStop]chatbridge.PendingChatMessage)
	}
	var waiting []waitingMessage
	for _, msg := range messages {
		ctx, stop := ws.NewRunStop(context.Background())
		h.resumeWaits[stop] = msg
		waiting = append(waiting, waitingMessage{msg, ctx, stop})
	}
	return waiting
}

func (h *ProvisioningHandler) wait(messages ...chatbridge.PendingChatMessage) []waitingMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waitLocked(messages...)
}

func (h *ProvisioningHandler) endWait(w waitingMessage) {
	h.setResumeWait(w.stop, w.PendingChatMessage, false)
	w.stop.End()
}

// stopDeferredMessages stops userID's messages in the chat that the hub knows no
// run of, because they wait for the build or for their turn. None of them starts
// an agent any more; the bridge shows them as stopped. The build goes on, for
// whoever else waits for it. It reports whether there were any.
func (h *ProvisioningHandler) stopDeferredMessages(userID, chatID string) bool {
	found := false
	h.mu.Lock()
	for stop, msg := range h.resumeWaits {
		if msg.UserID == userID && msg.ChatID == chatID && stop.Request() == nil {
			found = true
		}
	}
	var withdrawn []waitingMessage
	for _, job := range h.jobs {
		var rest []chatbridge.PendingChatMessage
		for _, msg := range job.Pending {
			if msg.UserID == userID && msg.ChatID == chatID {
				withdrawn = append(withdrawn, h.waitLocked(msg)...)
			} else {
				rest = append(rest, msg)
			}
		}
		job.Pending = rest
	}
	for _, w := range withdrawn {
		_ = w.stop.Request() // new, and nothing of it is stored: it cannot fail
	}
	h.mu.Unlock()
	h.spawnPendingPerChat(withdrawn, nil)
	return found || len(withdrawn) > 0
}

// environmentWait is the notice of userID's newest message in the chat that
// stopDeferredMessages would still find.
func (h *ProvisioningHandler) environmentWait(userID, chatID string) (ws.EnvironmentWait, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, job := range h.jobs {
		for i := len(job.Pending) - 1; i >= 0; i-- {
			if msg := job.Pending[i]; msg.UserID == userID && msg.ChatID == chatID && msg.Notice.Content != "" {
				return msg.Notice, true
			}
		}
	}
	for stop, msg := range h.resumeWaits {
		if msg.UserID == userID && msg.ChatID == chatID && msg.Notice.Content != "" && !stop.Requested() {
			return msg.Notice, true
		}
	}
	return ws.EnvironmentWait{}, false
}

// setResumeWait says whether a resumed message waits. It is unset only while the
// hub has the run registered.
func (h *ProvisioningHandler) setResumeWait(stop *ws.RunStop, msg chatbridge.PendingChatMessage, waits bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !waits {
		delete(h.resumeWaits, stop)
		return
	}
	h.resumeWaits[stop] = msg
}

// resumeRegisterRetries and resumeRegisterDelay bound the short wait for the
// author's own run of the chat that is just returning.
const (
	resumeRegisterRetries = 50
	resumeRegisterDelay   = 20 * time.Millisecond
)

// resumeAttempt hands a resumed message to the bridge as a run that its author
// can stop, like a run of their socket. While another run of theirs is in the
// chat it starts nothing and reports the chat as busy. ctx belongs to stop.
func (h *ProvisioningHandler) resumeAttempt(ctx context.Context, stop *ws.RunStop, msg chatbridge.PendingChatMessage, emit func(ws.ChatEvent)) error {
	err := errors.New("resumed message panicked") // unless the bridge returns
	for try := 0; !ws.StopRequested(ctx); try++ {
		if release, ok := h.wsHub.RegisterStoppableRun(msg.UserID, msg.ChatID, stop); ok {
			h.setResumeWait(stop, msg, false)
			defer func() {
				if errors.Is(err, ws.ErrAgentBusy) {
					h.setResumeWait(stop, msg, true) // before the hub forgets it
					if ws.StopRequested(ctx) {
						release(ws.ErrRunCancelled) // it did not run, and will not
						return
					}
				}
				release(err)
			}()
			break
		}
		if try == resumeRegisterRetries || !h.sleepBeforeResume(ctx, resumeRegisterDelay) && !ws.StopRequested(ctx) {
			return ws.ErrAgentBusy
		}
	}
	// One that was stopped while it waited is handed over as well: the bridge
	// starts nothing and shows it as stopped.
	err = h.chatResumer.HandleChatMessage(ctx, msg.UserID, msg.ChatID, msg.Content, emit, msg.Opts)
	return err
}

// spawnResumeMessage runs resumeMessage on its own goroutine, registered with
// beginBackgroundWork so a test's teardown can drain it rather than race it
// (#1596) — a detached resumeMessage call outliving the request/test that
// triggered it is exactly the shape that guard exists to catch, since it goes
// on to touch the DB, the WS hub and the chat resolver well after the
// triggering handler has returned.
func (h *ProvisioningHandler) spawnResumeMessage(msg chatbridge.PendingChatMessage, buildErr error) {
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		h.resumeMessage(msg, buildErr)
	}()
}

// resumePending fires the success path of resumeMessage for every message a
// terminal-transition drained off a job. Each runs on its own goroutine: the
// messages target independent chats (a crew can have several agents/chats)
// and none should block another or the caller (runProvisioning /
// markJobFailed), which still has its own DB/journal/broadcast work to do.
func (h *ProvisioningHandler) resumePending(pending []chatbridge.PendingChatMessage) {
	h.spawnPendingPerChat(h.wait(pending...), nil)
}

// failPending fires the failure path of resumeMessage for every message a
// terminal-transition drained off a job whose build did NOT succeed.
func (h *ProvisioningHandler) failPending(pending []chatbridge.PendingChatMessage, buildErr error) {
	h.spawnPendingPerChat(h.wait(pending...), buildErr)
}

// spawnPendingPerChat runs the drained messages of one chat one after the
// other in arrival order, because a chat accepts one live run at a time: a
// second concurrent resume would be refused as busy and its saved turn would
// never be answered. Different chats still run independently.
func (h *ProvisioningHandler) spawnPendingPerChat(pending []waitingMessage, buildErr error) {
	var order []string
	byChat := make(map[string][]waitingMessage)
	for _, msg := range pending {
		if _, ok := byChat[msg.ChatID]; !ok {
			order = append(order, msg.ChatID)
		}
		byChat[msg.ChatID] = append(byChat[msg.ChatID], msg)
	}
	for _, chatID := range order {
		queue := byChat[chatID]
		finish := beginBackgroundWork()
		go func() {
			defer finish()
			for i, msg := range queue {
				// On shutdown do not hold the process for the whole queue. The
				// turns are already saved; the rest are left unrun and shown
				// as such by the transcript.
				if i > 0 && h.bgCtx != nil && h.bgCtx.Err() != nil {
					h.logger.Warn("server stopping: queued chat messages left unrun",
						"chat_id", chatID, "remaining", len(queue)-i)
					ctx, cancel := context.WithTimeout(context.Background(), notRunRecordTimeout)
					for _, left := range queue[i:] {
						h.recordNotRunCtx(ctx, left.PendingChatMessage, notRunStoppedReason)
						h.endWait(left)
					}
					cancel()
					return
				}
				h.resumeOne(msg, buildErr)
				if !ws.StopRequested(msg.ctx) {
					continue
				}
				// Their author stopped the work in this chat, not only this part.
				for _, next := range queue[i+1:] {
					if next.UserID == msg.UserID {
						_ = next.stop.Request()
					}
				}
			}
		}()
	}
}

// notRunRecorder is implemented by the chat bridge: it writes the reason a
// saved message never ran into the transcript.
type notRunRecorder interface {
	RecordNotRun(ctx context.Context, chatID, triggerMessageID, reason string)
}

// recordNotRun saves why a queued, already-saved message did not run, so the
// reason is visible after a reload. Messages that were not saved at deferral
// (Ask forms, page context, documents) are skipped: they are saved on run.
func (h *ProvisioningHandler) recordNotRun(msg chatbridge.PendingChatMessage, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), notRunRecordTimeout)
	defer cancel()
	h.recordNotRunCtx(ctx, msg, reason)
}

// notRunRecordTimeout bounds the writes that explain unrun messages, so a
// shutdown is never held up by a slow store.
const notRunRecordTimeout = 5 * time.Second

func (h *ProvisioningHandler) recordNotRunCtx(ctx context.Context, msg chatbridge.PendingChatMessage, reason string) {
	if !msg.Opts.UserMessagePersisted {
		return
	}
	if rec, ok := h.chatResumer.(notRunRecorder); ok {
		rec.RecordNotRun(ctx, msg.ChatID, msg.Opts.OriginalTriggerMessageID, reason)
	}
}

// shuttingDown reports whether the server is stopping.
func (h *ProvisioningHandler) shuttingDown() bool {
	return h.bgCtx != nil && h.bgCtx.Err() != nil
}

const (
	notRunStoppedReason = "Your message was saved but did not run: the server was stopped before it could start. Send it again."
	notRunBusyReason    = "Your message was saved but did not run: this chat was busy for too long."
	notRunPanicReason   = "Your message was saved but did not run because of an internal error. Send it again."
)

// safeSetupError is a failed build as it is kept, logged and shown: the step and
// the kind of failure, with the cause for errors.Is and errors.As only.
func safeSetupError(err error) error {
	if err == nil || setupfail.IsFixed(err) {
		return err
	}
	return setupfail.From(err)
}

// safeBuildDetail is the build error as shown to people in a chat. A setup
// command, its output and a registry URL can carry secrets, and this text is
// stored in a shared transcript.
func safeBuildDetail(err error) string {
	if err == nil {
		return ""
	}
	return safeSetupError(err).Error()
}

// resumeOne runs one queued message and contains a panic in it, so one bad
// message cannot stop the ones queued behind it.
func (h *ProvisioningHandler) resumeOne(w waitingMessage, buildErr error) {
	msg := w.PendingChatMessage
	defer func() {
		if r := recover(); r != nil {
			h.logger.Error("queued chat message panicked", "chat_id", msg.ChatID, "panic", r)
			h.recordNotRun(msg, notRunPanicReason)
		}
	}()
	h.resumeWaiting(w, buildErr)
}

// Bounds for the re-deferral loop resumeMessage guards against (#2431). A
// completed build whose image is still unstartable makes HandleChatMessage
// defer the message to another build; each completion resumes it again. The
// provisioner now confirms a cache hit against the daemon, so a healthy
// system no longer loops — this is the floor under whatever the next stale
// answer turns out to be: wait 2 s, 4 s, then stop, instead of 83 provisions
// in one second bounded only by the rate limiter.
const (
	maxDeferredResumes       = 3
	deferredResumeBaseDelay  = 2 * time.Second
	deferredResumeMaxDelay   = 30 * time.Second
	deferredResumeLoopReason = "provisioning_loop"
)

// deferredResumeBackoff returns the wait before the (n+1)-th consecutive
// re-deferred resume: base·2^(n-1) plus jitter of up to one step, capped, so
// several chats deferred by the same pruned image do not re-enqueue in lock
// step.
func deferredResumeBackoff(n int) time.Duration {
	if n < 1 {
		return 0
	}
	step := deferredResumeBaseDelay << uint(n-1)
	if step > deferredResumeMaxDelay || step <= 0 {
		step = deferredResumeMaxDelay
	}
	return step + time.Duration(rand.Int64N(int64(step)))
}

// noteDeferredResume records one more resume of chatID's deferred message and
// returns the consecutive count including this one.
func (h *ProvisioningHandler) noteDeferredResume(chatID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.deferredResumes == nil {
		h.deferredResumes = make(map[string]int)
	}
	h.deferredResumes[chatID]++
	return h.deferredResumes[chatID]
}

// clearDeferredResume forgets chatID's consecutive re-deferral count.
func (h *ProvisioningHandler) clearDeferredResume(chatID string) {
	h.mu.Lock()
	delete(h.deferredResumes, chatID)
	h.mu.Unlock()
}

// deferredResumeCount reads chatID's consecutive re-deferral count.
func (h *ProvisioningHandler) deferredResumeCount(chatID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deferredResumes[chatID]
}

// sleepBeforeResume waits d (through the resumeSleep hook when installed) and
// reports false if ctx ended first.
func (h *ProvisioningHandler) sleepBeforeResume(ctx context.Context, d time.Duration) bool {
	if h.resumeSleep != nil {
		return h.resumeSleep(ctx, d)
	}
	var stopped <-chan struct{}
	if h.bgCtx != nil {
		stopped = h.bgCtx.Done()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-stopped:
		return false
	case <-t.C:
		return true
	}
}

// resumeMessage runs (buildErr == nil) or fails (buildErr != nil) exactly one
// deferred chat message, once. It is always called either from inside the
// h.mu critical section that just drained the message off ProvisionJob.Pending
// (runProvisioning's success path, markJobFailed, the panic-recovery defer),
// or from AttachPendingMessage's late-attach branches when the job was
// already terminal — either way, by construction, exactly one call is made
// per drained/late-attached message (see ProvisionJob.Pending's doc comment).
//
// Both paths stream on msg.ChatID's session channel via BeginSessionRun — the
// SAME channel a live send uses and the client is already reliably
// subscribed to for ordinary chat traffic. There is no dependency on the
// workspace realtime socket, on workspaceId having resolved client-side, or
// on the tab having stayed open since the message was sent.
func (h *ProvisioningHandler) resumeMessage(msg chatbridge.PendingChatMessage, buildErr error) {
	h.resumeWaiting(h.wait(msg)[0], buildErr)
}

func (h *ProvisioningHandler) resumeWaiting(w waitingMessage, buildErr error) {
	msg := w.PendingChatMessage
	defer h.endWait(w)
	if h.wsHub == nil {
		// No live channel to publish on (headless boot / most unit tests).
		// Nothing to resume into — logged so a real deployment missing this
		// wiring is visible rather than silently dropping every deferred send.
		h.logger.Warn("cannot resume deferred chat message: no WS hub wired",
			"chat_id", msg.ChatID, "user_id", msg.UserID)
		return
	}
	// The envelope identifies only the private reply. The bridge rechecks
	// current form data and human authority when the queued send resumes.
	submission, hasSubmission := askforms.EnvelopeFromMetadata(msg.Opts.Metadata)
	rejectPendingAsk := func(message string) bool {
		if !hasSubmission {
			return false
		}
		h.wsHub.NotifyAskSubmissionRejected(msg.UserID, msg.ChatID, &askforms.SubmissionError{SubmissionID: submission.SubmissionID, Message: message})
		return true
	}
	if buildErr != nil {
		h.clearDeferredResume(pendingMessageKey(msg))
		reason := "provisioning_failed"
		var detail string
		if errors.Is(buildErr, errBuildWaitExpired) {
			reason = "build_wait_expired"
			detail = "no build slot became available in time. Send your message again."
		} else {
			detail = fmt.Sprintf("the environment build failed (%s). %s", safeBuildDetail(buildErr), buildFailureAdvice(buildErr))
		}
		h.recordNotRun(msg, "Your message was saved but could not run: "+detail)
		message := "Your message could not run: " + detail
		if rejectPendingAsk(message) {
			return
		}
		run := h.wsHub.BeginSessionRun(msg.ChatID)
		defer run.End()
		run.Emit(ws.ChatEvent{Type: "error", Content: message, Metadata: map[string]any{"reason": reason}})
		run.Emit(ws.ChatEvent{Type: "done", Content: ""})
		return
	}

	ctx, cancel := context.WithTimeout(w.ctx, resumeMessageTimeout)
	defer cancel()

	// A build completed and the message it carried is about to run. If the
	// LAST completed build's resume ended right back here — HandleChatMessage
	// found the crew still unstartable and deferred it again — this is the
	// loop #2431 describes, and the two answers are a wait and, past the
	// bound, a verdict the user can act on. Both happen before the session
	// run is opened so no chat sits "streaming" through a back-off.
	attempt := h.noteDeferredResume(pendingMessageKey(msg))
	if attempt > maxDeferredResumes && !ws.StopRequested(ctx) {
		h.clearDeferredResume(pendingMessageKey(msg))
		h.logger.Error("deferred chat message gave up: every completed build left the crew unstartable",
			"chat_id", msg.ChatID, "rebuilds", maxDeferredResumes)
		if rejectPendingAsk("Your message could not run: the crew environment is still unavailable after repeated builds. Check the server logs and send your message again.") {
			return
		}
		run := h.wsHub.BeginSessionRun(msg.ChatID)
		defer run.End()
		run.Emit(ws.ChatEvent{
			Type: "error",
			Content: fmt.Sprintf(
				"Your message could not run: the crew's environment was rebuilt %d times, but after each build its container image was still missing from the Docker daemon (a stale image cache, or something removing crewship-cache images). Check the server logs and `docker images`, then send your message again.",
				maxDeferredResumes,
			),
			Metadata: map[string]any{"reason": deferredResumeLoopReason, "rebuilds": maxDeferredResumes},
		})
		run.Emit(ws.ChatEvent{Type: "done", Content: ""})
		return
	}
	if attempt > 1 {
		delay := deferredResumeBackoff(attempt - 1)
		h.logger.Warn("deferred chat message deferred again by a completed build; backing off before the next resume",
			"chat_id", msg.ChatID, "attempt", attempt, "delay", delay)
		if !h.sleepBeforeResume(ctx, delay) && !ws.StopRequested(ctx) {
			h.clearDeferredResume(pendingMessageKey(msg))
			return
		}
	}

	var run ws.SessionRun
	var streamStart sync.Once
	var askStateMu sync.Mutex
	askAccepted := false
	askError := ""
	emit := func(event ws.ChatEvent) {
		if hasSubmission {
			askStateMu.Lock()
			if event.Type == "user_message" {
				if metadata, ok := event.Metadata.(map[string]any); ok && metadata["ask_submission_id"] == submission.SubmissionID {
					askAccepted = true
				}
			}
			if event.Type == "error" && !askAccepted {
				askError = event.Content
				askStateMu.Unlock()
				return
			}
			askStateMu.Unlock()
		}
		streamStart.Do(func() { run = h.wsHub.BeginSessionRun(msg.ChatID) })
		run.Emit(event)
	}
	defer func() {
		if run != nil {
			run.End()
		}
	}()

	if h.chatResumer == nil {
		// Should not happen in production boot (cmd_start.go wires this
		// alongside SetProvisioningEnqueuer) but surface rather than silently
		// swallow the user's message if it ever does.
		h.logger.Error("cannot resume deferred chat message: no chat resumer wired", "chat_id", msg.ChatID)
		if rejectPendingAsk("Your message could not resume. Send your form again.") {
			return
		}
		emit(ws.ChatEvent{Type: "error", Content: "internal error: could not resume your message — please send it again"})
		emit(ws.ChatEvent{Type: "done", Content: ""})
		return
	}

	// Replays the ORIGINAL send through the exact path a live one takes:
	// same persistence, same cross-chat run exclusivity (tryMarkRunStart), same
	// error classification. devcontainerNeedsProvision now resolves false
	// (cached_image is set), so this runs the agent instead of deferring
	// again — except in the pathological case where the image was pruned
	// again in the seconds since this job finished, which re-enters the same
	// defer-and-attach path and is handled identically to the first time.
	msg.Opts.HumanResume = true
	err := h.resumeAttempt(ctx, w.stop, msg, emit)
	// The turn is already saved, so a busy chat must not leave it unanswered:
	// wait for the live run to end (bounded) and run it then. Nothing is saved
	// twice (UserMessagePersisted).
	// An agent, a crew or a server without a free place is a final answer: the
	// person was told to send the message again.
	for try := 0; errors.Is(err, ws.ErrAgentBusy) && !errors.Is(err, chatbridge.ErrAgentBusyElsewhere) &&
		!errors.Is(err, chatbridge.ErrChatCapacityUnavailable) && try < busyResumeRetries; try++ {
		if h.shuttingDown() || !h.sleepBeforeResume(ctx, busyResumeDelay<<try) && !ws.StopRequested(ctx) {
			break
		}
		err = h.resumeAttempt(ctx, w.stop, msg, emit)
	}
	if err == nil || ws.StreamAlreadyEnded(err) {
		h.clearDeferredResume(pendingMessageKey(msg))
		return
	}
	// Only a re-deferral keeps the consecutive count; every other outcome
	// ended this message's journey through the build queue.
	if !errors.Is(err, ws.ErrCrewProvisioning) {
		h.clearDeferredResume(pendingMessageKey(msg))
	}
	var refused *askforms.SubmissionError
	if errors.As(err, &refused) {
		h.wsHub.NotifyAskSubmissionRejected(msg.UserID, msg.ChatID, refused)
		return
	}
	askStateMu.Lock()
	persisted, privateError := askAccepted, askError
	askStateMu.Unlock()
	if hasSubmission && !persisted && !errors.Is(err, ws.ErrCrewProvisioning) {
		if privateError == "" {
			privateError = "The form could not be sent. Your answers have not been saved."
		}
		rejectPendingAsk(privateError)
		return
	}
	switch {
	case ws.EndedByStop(err) || ws.StopRequested(ctx) && !errors.Is(err, ws.ErrAgentBusy):
		// As for every other run: a stop ends the stream without an error.
		emit(ws.ChatEvent{Type: "done", Content: ""})
	case errors.Is(err, ws.ErrWaitsForPlace):
		// The crew or the server is full: the message starts on its own once it
		// has a place, and the bridge has said so.
		emit(ws.ChatEvent{Type: "done", Content: ""})
	case errors.Is(err, chatbridge.ErrAgentBusyElsewhere):
		// Since #2269 the run holding the agent's slot may be an assignment
		// on an issue or a turn in another chat — not the user's own resend
		// here — so silently dropping the deferred message is no longer
		// safe: nothing else will deliver it. Tell the sender, the same way
		// the build-failure branch above does, so they can resend once the
		// agent is free. The turn is already saved, so the reason is also
		// written to the transcript. The plain ErrAgentBusy case below (the
		// same chat's live run) waits and retries first.
		reason, notice, code := "Your message was saved but did not run: the agent is busy with another run. Send it again once the agent is free.",
			"Your message was not delivered: the agent is busy with another run. Send it again once the agent is free.", "agent_busy"
		if errors.Is(err, ws.ErrServerCapacity) {
			// The agent is free; its crew or the server has no place.
			reason = chatbridge.NotRunCapacityReason(err)
			notice, code = reason, ws.ServerCapacityCode
		}
		h.recordNotRun(msg, reason)
		emit(ws.ChatEvent{
			Type:     "error",
			Content:  notice,
			Metadata: map[string]any{"reason": code},
		})
		emit(ws.ChatEvent{Type: "done", Content: ""})
	case errors.Is(err, chatbridge.ErrChatCapacityUnavailable) && errors.Is(err, ws.ErrAgentBusy):
		// The place went to other work while the turn was starting. The bridge has
		// told the person; the reason is kept with the saved message as well.
		reason := "Your message was saved but did not run: the agent is busy with another run. Send it again once the agent is free."
		if errors.Is(err, ws.ErrServerCapacity) {
			reason = chatbridge.NotRunCapacityReason(err)
		}
		h.recordNotRun(msg, reason)
		emit(ws.ChatEvent{Type: "done", Content: ""})
	case errors.Is(err, ws.ErrAgentBusy):
		// The chat kept a live run through every retry. The turn is saved but
		// did not run; say so (no "done": that run owns the live turn).
		h.logger.Warn("deferred message not resumed: the chat stayed busy",
			"chat_id", msg.ChatID)
		reason, code := notRunBusyReason, "agent_busy_chat"
		if h.shuttingDown() {
			reason, code = notRunStoppedReason, "server_stopped"
		}
		h.recordNotRun(msg, reason)
		emit(ws.ChatEvent{
			Type:     "error",
			Content:  reason,
			Metadata: map[string]any{"reason": code},
		})
	case errors.Is(err, ws.ErrCrewProvisioning):
		// The crew needed re-provisioning again (e.g. its cached image was
		// pruned in the moments since this job completed). HandleChatMessage
		// already streamed its own crew_provisioning card and re-attached the
		// message to the new job — this call's job is done. The consecutive
		// count kept above is what bounds this if it never stops (#2431).
		h.logger.Info("deferred message deferred again: crew needs re-provisioning",
			"chat_id", msg.ChatID, "consecutive", attempt)
	default:
		// Everything else: HandleChatMessage already streams a classified
		// error event for every other failure mode before returning
		// non-nil, so there's nothing further to emit here — just log for
		// operator visibility, matching ws/client.go's handleSendMessage.
		h.logger.Warn("resuming deferred chat message returned an error", "chat_id", msg.ChatID, "error", err)
	}
}

// ProvisionTrigger starts an asynchronous provisioning job for the given crew.
// Returns 202 immediately; the caller polls ProvisionStatus for progress.
// Returns 503 if the Docker client is not configured, 409 if a job is already
// in progress for the same crew.

// provisionRebuildKey is internal request intent, set only by ProvisionRebuild.
// Keep the response branches in the registered handler so OpenAPI's source
// scanner continues to see the actual status codes and error envelopes.
type provisionRebuildKey struct{}

func (h *ProvisioningHandler) ProvisionTrigger(w http.ResponseWriter, r *http.Request) {
	forceRebuild, _ := r.Context().Value(provisionRebuildKey{}).(bool)
	workspaceID := WorkspaceIDFromContext(r.Context())
	if !requireRole(w, r, "create") {
		return
	}

	crewID := r.PathValue("crewId")
	res, err := h.enqueueForCrew(r.Context(), crewID, workspaceID, forceRebuild)
	if err != nil {
		var unavailable *SelectedEnvironmentUnavailableError
		// Match by typed sentinel — message strings drift; an HTTP contract
		// keyed off strings.Contains(err.Error(), "rate limited") would
		// silently degrade if the wrapping format ever changed.
		switch {
		case errors.Is(err, ErrProvisionerUnavailable):
			writeProblem(w, r, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, ErrCrewNotFound):
			writeProblem(w, r, http.StatusNotFound, err.Error())
		case errors.Is(err, ErrCrewNoDevcontainer):
			writeProblem(w, r, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrInvalidCrewID):
			writeProblem(w, r, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrRateLimited):
			writeProblem(w, r, http.StatusTooManyRequests, err.Error())
		case errors.As(err, &unavailable):
			writeProblem(w, r, http.StatusConflict, unavailable.Detail())
		default:
			h.logger.Error("provision trigger", "error", err)
			if forceRebuild {
				replyInternalError(w, h.logger, "enqueue rebuild", err)
				return
			}
			writeProblem(w, r, http.StatusInternalServerError, "Internal server error")
		}
		return
	}
	if res.AlreadyRunning {
		// 409 carries the existing job's status as an RFC 7807 extension
		// member so callers can decide whether to wait or surface the state
		// without re-fetching status separately.
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"type":       "about:blank",
			"title":      http.StatusText(http.StatusConflict),
			"status":     http.StatusConflict,
			"detail":     "provisioning already in progress",
			"instance":   r.URL.Path,
			"job_status": res.Status,
		})
		return
	}
	if res.Status == "pending" {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending", "message": "Rebuild queued. Waiting for workspace capacity."})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{
		"status":  "started",
		"message": "Provisioning started. Monitor with 'crewship crew provision status <slug>'.",
	})
}

// emitProvisionEvent routes one structured ProvisionEvent into BOTH the journal
// (persisted = auditable across thousands of runs) and the WS hub (live =
// visible in the Activity Bar), tied to a crew/workspace. It is the single
// routing point shared by the explicit provisioning-job runner (image BUILD,
// via runProvisioning) and the agent-run/ensure-container path (runtime
// container prep, via RuntimeProvisionSink) so every container preparation —
// whichever path triggered it — lands in the same queryable audit vocabulary.
// Cheap: a single indexed journal insert plus a WS broadcast.
func (h *ProvisioningHandler) emitProvisionEvent(ctx context.Context, crewID, workspaceID string, ev devcontainer.ProvisionEvent) {
	payload := map[string]any{
		"crew_id": crewID,
		"phase":   ev.Phase,
		"step":    ev.Step,
	}
	if ev.Feature != "" {
		payload["feature"] = ev.Feature
	}
	if ev.Status != "" {
		payload["status"] = ev.Status
	}
	// A failed build names no output, whoever sends the event.
	if ev.Detail != "" && ev.Step != devcontainer.ProvStepBuildFailed {
		payload["detail"] = ev.Detail
	}
	if ev.Reason != "" {
		payload["reason"] = ev.Reason
	}
	if ev.Error != "" {
		payload["error"] = setupfail.Text(ev.Error)
	}
	if ev.Tag != "" {
		payload["tag"] = ev.Tag
	}
	// Supply-chain provenance (#1825). The digest is the only field here that
	// answers "which image actually ran", so it rides the same durable row as
	// the rest of the step vocabulary — no new table, no migration, and the
	// tamper-evident chain (#1369, v152) hashes it along with everything else.
	//
	// `pinned` is written whenever a digest is, INCLUDING when it is false.
	// Every other optional field here is omitted when empty because "absent"
	// and "empty" mean the same thing for them. They do not for this one: a
	// missing `pinned` would be indistinguishable from `pinned: false`, and
	// the difference is exactly the security claim — did the daemon fetch the
	// manifest we verified, or did it re-resolve a mutable tag? A digest with
	// no qualifier would read as a guarantee we did not make.
	if ev.Digest != "" {
		payload["digest"] = ev.Digest
		payload["pinned"] = ev.Pinned
	}
	if ev.DurationMs != 0 {
		payload["duration_ms"] = ev.DurationMs
	}

	// Live: push to any open Activity Bar.
	h.wsHub.BroadcastWorkspace(workspaceID, "provision.event", payload)

	// Persisted: one auditable journal row per step. Failures surface at
	// warn so the Timeline highlights them without scrolling.
	severity := journal.SeverityInfo
	if ev.Status == devcontainer.ProvStatusFailed || ev.Step == devcontainer.ProvStepFailed {
		severity = journal.SeverityWarn
	}
	summary := fmt.Sprintf("provision %s", ev.Step)
	if ev.Feature != "" {
		summary += " " + ev.Feature
	}
	if ev.Status != "" {
		summary += " (" + ev.Status + ")"
	}
	// The feature-build failure has a dedicated, durable type so ProvisionStatus
	// can read it back post hoc (#829). Every other step stays a generic provisioning.step row.
	entryType := journal.EntryProvisioningStep
	emitCtx := ctx
	if ev.Step == devcontainer.ProvStepBuildFailed {
		entryType = journal.EntryProvisioningBuildFailed
		// This is the whole point of #829: the durable diagnostic row MUST
		// land even when the provisioning ctx was already cancelled (build
		// timeout / client disconnect). journal.Emit races the queue send
		// against ctx.Done(), so a cancelled ctx can non-deterministically
		// drop the entry. Detach from cancellation (values preserved) —
		// same durability intent as markJobFailed's context.Background().
		emitCtx = context.WithoutCancel(ctx)
	}
	_, _ = h.journal.Emit(emitCtx, journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      crewID,
		Type:        entryType,
		Severity:    severity,
		ActorType:   journal.ActorOrchestrator,
		Summary:     summary,
		Payload:     payload,
		Refs:        map[string]any{"crew_id": crewID},
	})
}

// RuntimeProvisionSink returns a ProvisionSink for the agent-run /
// ensure-container path: the runtime container-preparation events emitted by the
// container provider's EnsureCrewRuntime (start → image_resolved →
// container_create → ready, plus failed) are journaled + live-streamed with the
// SAME schema and routing as the explicit provisioning-job runner. Wiring this
// onto provider.CrewConfig closes the gap where agent-triggered container
// creation prepared a container with no audit trail. Returns nil on a nil
// handler (provisioning disabled) so the caller can assign it unconditionally —
// a nil sink is a no-op in the provider.
//
// runCtx is the DISPATCH context, taken for its values only: both call sites
// stamp journal.WithRunID before building the sink, so the emitted rows inherit
// trace_id == run.id and the image digest recorded here (#1825) is attributable
// to a specific run rather than merely to a crew and a timestamp.
//
// It is passed through context.WithoutCancel, not used directly. The original
// reason this function reached for context.Background() still holds — a run
// that completes or is cancelled the instant its container comes up must not
// drop the final ready/failed audit row, and journal.Emit races the queue send
// against ctx.Done(). WithoutCancel keeps that durability while stopping the
// values from being thrown away with the cancellation.
func (h *ProvisioningHandler) RuntimeProvisionSink(runCtx context.Context, crewID, workspaceID string) func(devcontainer.ProvisionEvent) {
	if h == nil {
		return nil
	}
	if runCtx == nil {
		runCtx = context.Background()
	}
	emitCtx := context.WithoutCancel(runCtx)
	return func(ev devcontainer.ProvisionEvent) {
		h.emitProvisionEvent(emitCtx, crewID, workspaceID, ev)
	}
}

// runProvisioning executes the full provisioning pipeline asynchronously.
// It updates the in-memory job state and persists the result to the DB.

func (h *ProvisioningHandler) runProvisioning(crewID, workspaceID, cfgJSON, miseJSON, runtimeImg string, job *ProvisionJob) {
	// Release the rate-limit slot regardless of success/failure.
	defer h.rateLimiter.release(workspaceID)
	defer h.prepareLatestCrew(crewID, workspaceID, cfgJSON, miseJSON, runtimeImg, job)
	defer resourcelifecycle.Images(h.db).Provisioning()()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	// Panic recovery — mark job as failed and log, don't crash the server.
	// Registered AFTER rate-limit release so LIFO order runs this first:
	// job state is updated, then the slot is freed.
	defer func() {
		if r := recover(); r != nil {
			failure := error(&setupfail.Error{Kind: setupfail.Internal})
			panicErr := failure.Error()
			var pending []chatbridge.PendingChatMessage
			h.mu.Lock()
			if job.Status == "running" || job.Status == "pending" {
				job.finishLocked("failed")
				job.Error, job.failure = panicErr, failure
				now := time.Now()
				job.CompletedAt = &now
				pending, job.Pending = job.Pending, nil
			}
			h.mu.Unlock()
			h.logger.Error("provisioning panicked",
				"crew_id", crewID,
				"workspace_id", workspaceID,
				"panic", r,
				"stack", string(debug.Stack()),
			)
			h.wsHub.BroadcastWorkspace(workspaceID, "provision.failed", map[string]any{
				"crew_id": crewID,
				"error":   panicErr,
			})
			h.failPending(pending, failure)
		}
	}()

	// Close the window between the limiter check and starting work.
	h.mu.Lock()
	waited := job.waitingForSlot
	job.waitingForSlot = false
	h.mu.Unlock()
	if h.shuttingDown() {
		h.markJobFailed(job, workspaceID, h.bgCtx.Err())
		return
	}

	// Keep the same admitted job, pending messages and rate-limit slot while
	// converging on edits coalesced during a build. Never publish a stale image
	// or turn its supersession into a terminal chat failure. Both the original
	// wall-clock budget and an attempt bound apply to continual configuration churn.
	for attempt := 0; attempt < 8; attempt++ {
		if err := ctx.Err(); err != nil {
			h.markJobFailed(job, workspaceID, err)
			return
		}
		// Edits coalesced during the wait must take effect even if the
		// original definition would fail before the publication check.
		if waited || attempt > 0 {
			// The reload covers every request already admitted. Preserve requests
			// arriving during or after the read for the next failure check.
			h.mu.Lock()
			job.requestGeneration = 0
			h.mu.Unlock()
			var cfg, mise, image sql.NullString
			if err := h.db.QueryRowContext(ctx, `SELECT devcontainer_config,mise_config,runtime_image FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, crewID, workspaceID).Scan(&cfg, &mise, &image); err != nil {
				h.markJobFailed(job, workspaceID, fmt.Errorf("reload changed environment definition: %w", err))
				return
			}
			h.mu.Lock()
			job.implicitConfig = database.CrewDevcontainerIsDefaulted(cfg.String, cfg.Valid)
			h.mu.Unlock()
			cfgJSON = database.EffectiveCrewDevcontainerConfig(cfg.String, cfg.Valid)
			miseJSON, runtimeImg = mise.String, image.String
		}
		if !h.runProvisioningAttempt(ctx, crewID, workspaceID, cfgJSON, miseJSON, runtimeImg, job, attempt < stoppableAttempts) {
			return
		}
		h.logger.Info("environment changed during build; preparing current definition", "crew_id", crewID)
	}
	h.markJobFailed(job, workspaceID, errors.New(setupfail.KeptChanging))
}

// runProvisioningAttempt returns true when an edit superseded the attempt.
// The job retains its pending messages and its original retry budget.
func (h *ProvisioningHandler) runProvisioningAttempt(ctx context.Context, crewID, workspaceID, cfgJSON, miseJSON, runtimeImg string, job *ProvisionJob, stoppable bool) (superseded bool) {

	h.mu.Lock()
	job.Status = "running"
	h.mu.Unlock()

	// Emit provisioning.queued so the Timeline gets a marker before
	// the (potentially multi-minute) image pull begins. Without this,
	// the Crow's Nest viewer sees a long silence between the trigger
	// and the first exec.command in the new container.
	_, _ = h.journal.Emit(ctx, journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      crewID,
		Type:        journal.EntryProvisioningQueued,
		Severity:    journal.SeverityNotice,
		ActorType:   journal.ActorOrchestrator,
		Summary:     fmt.Sprintf("provisioning queued for crew %s", crewID),
		Payload: map[string]any{
			"crew_id":      crewID,
			"workspace_id": workspaceID,
		},
		Refs: map[string]any{"crew_id": crewID},
	})

	expectedDefinition := provisionDefinition{Config: cfgJSON, Mise: miseJSON, Runtime: runtimeImg}
	cfg, err := devcontainer.ParseBytes([]byte(cfgJSON))
	if err != nil {
		return h.finishFailedAttempt(ctx, job, workspaceID, setupfail.AtStep("devcontainer_config", err), &expectedDefinition)
	}

	// Resolve base image: runtime_image takes precedence (user override) over cfg.Image.
	baseImage := cfg.Image
	if runtimeImg != "" {
		baseImage = runtimeImg
	}
	if baseImage == "" {
		return h.finishFailedAttempt(ctx, job, workspaceID, setupfail.AtStep("base_image", errors.New("no base image in devcontainer config or runtime_image")), &expectedDefinition)
	}
	// Ensure the config hash reflects the resolved base image.
	cfg.Image = baseImage

	// The image must run every agent in the crew. Fold the adapter CLIs the
	// crew's agents need into the build (a mise tool or an installer for
	// each one no feature provides) and have the build verify they resolve
	// before the image is called ready. See devcontainer/adapter_clis.go.
	adapters, err := crewAgentAdapters(ctx, h.db, crewID)
	if err != nil {
		return h.finishFailedAttempt(ctx, job, workspaceID, setupfail.AtStep("crew_agents", err), &expectedDefinition)
	}
	expectedDefinition.Adapters = append([]string(nil), adapters...)
	h.mu.Lock()
	job.adapters = append([]string(nil), adapters...)
	h.mu.Unlock()
	cliPlan, err := devcontainer.PlanCrewCLIs(cfg, miseJSON, adapters, job.implicitConfig)
	if err != nil {
		return h.finishFailedAttempt(ctx, job, workspaceID, err, &expectedDefinition)
	}
	miseJSON = cliPlan.MiseConfig

	if len(cliPlan.AddedTools) > 0 || len(cliPlan.AddedCommands) > 0 {
		h.logger.Info("adapter CLIs added to the build",
			"crew_id", crewID, "adapters", adapters,
			"mise_tools", cliPlan.AddedTools, "install_commands", len(cliPlan.AddedCommands))
	}

	h.logger.Info("starting provisioning",
		"crew_id", crewID,
		"base_image", baseImage,
		"features", len(cfg.Features),
		"adapter_binaries", cliPlan.Binaries,
	)

	// A refresh may give way and leave no result, so it is not shown until
	// somebody waits for it.
	announced := false
	plan := func(steps []string) {
		h.mu.Lock()
		// Defensive copy: caller already cloned, but better safe than
		// have a slice header race with the GET handler reading concurrently.
		dup := make([]string, len(steps))
		copy(dup, steps)
		job.Steps = dup
		h.mu.Unlock()

		h.logger.Info("provision plan emitted", "crew_id", crewID, "steps", len(steps), "ws_hub", h.wsHub != nil)
		if h.isRefresh(job) {
			return
		}
		announced = true
		h.wsHub.BroadcastWorkspace(workspaceID, "provision.started", map[string]any{
			"crew_id": crewID,
			"steps":   steps,
		})
	}

	progress := func(step, total int, message string) {
		now := time.Now()
		h.mu.Lock()
		job.Step = step
		job.Total = total
		job.Message = message
		job.StepStart = now
		job.LogTail = append(job.LogTail, message)
		if len(job.LogTail) > provisionLogTailCap {
			// Drop oldest entries when the ring buffer is full. Allocates a
			// fresh slice to release the head storage; otherwise long builds
			// would hold on to old strings via the underlying array.
			tail := make([]string, provisionLogTailCap)
			copy(tail, job.LogTail[len(job.LogTail)-provisionLogTailCap:])
			job.LogTail = tail
		}
		h.mu.Unlock()

		h.logger.Debug("provision progress", "crew_id", crewID, "step", step, "total", total, "message", message)
		if h.isRefresh(job) {
			return
		}
		if !announced {
			announced = true
			h.mu.RLock()
			steps := append([]string(nil), job.Steps...)
			h.mu.RUnlock()
			h.wsHub.BroadcastWorkspace(workspaceID, "provision.started", map[string]any{"crew_id": crewID, "steps": steps})
		}
		h.wsHub.BroadcastWorkspace(workspaceID, "provision.progress", map[string]any{
			"crew_id": crewID,
			"step":    step,
			"total":   total,
			"message": message,
		})
	}

	// provisionEventSink routes every structured ProvisionEvent from the
	// container-preparation pipeline into BOTH the journal (persisted =
	// auditable across thousands of runs) and the WS hub (live = visible in the
	// Activity Bar), tied to the triggering crew/workspace. This is the channel
	// that guarantees no provisioning step fails silently: each step — resolve,
	// build, per-feature install, container create, env apply, ready, cache_hit,
	// and any failure — lands here with structured fields. Runs synchronously on
	// the provisioning goroutine (same as the progress callback above), so it
	// must stay cheap; journal.Emit is a single indexed insert.
	aheadCtx, stopAhead := h.aheadContext(ctx, job)
	defer stopAhead()
	buildCtx, stopWatching := aheadCtx, func() {}
	if stoppable {
		buildCtx, stopWatching = h.stopWhenSuperseded(aheadCtx, crewID, workspaceID, expectedDefinition, job)
	}
	defer stopWatching()
	provisionEventSink := func(ev devcontainer.ProvisionEvent) {
		if ev.Status == devcontainer.ProvStatusFailed && (supersededBuild(buildCtx) || yieldedBuild(buildCtx) || ev.Detail == devcontainer.ProvStepStoragePreflight && h.isAhead(job)) {
			return // stopped on purpose; it is built again later
		}
		h.emitProvisionEvent(ctx, crewID, workspaceID, ev)
	}

	// Emit provisioning.building once the plan is set and the actual
	// image build is about to start. Distinct from queued so a viewer
	// can tell pre-flight-config-parse from honest-build progress.
	_, _ = h.journal.Emit(ctx, journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      crewID,
		Type:        journal.EntryProvisioningBuilding,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorOrchestrator,
		Summary:     fmt.Sprintf("provisioning crew %s (base=%s)", crewID, baseImage),
		Payload: map[string]any{
			"crew_id":    crewID,
			"base_image": baseImage,
			"features":   len(cfg.Features),
		},
		Refs: map[string]any{"crew_id": crewID},
	})

	acquireImage, releaseImages := h.buildImageAcquirer(baseImage)
	defer releaseImages()
	input := crewBuildInput{base: baseImage, cfg: cfg, mise: miseJSON, plan: cliPlan}
	h.yieldDefaultPreparation(input)
	result, err := h.provisionCrewImage(buildCtx, input,
		devcontainer.WithImageAcquisition(acquireImage),
		devcontainer.WithPlan(plan),
		devcontainer.WithProgress(progress),
		devcontainer.WithProvisionSink(provisionEventSink),
		devcontainer.WithForceRebuild(job.forceRebuild),
	)
	stopWatching()
	if err != nil {
		if supersededBuild(buildCtx) && ctx.Err() == nil {
			return true
		}
		if yieldedBuild(buildCtx) || errors.Is(err, errNoRoomAhead) {
			// Somebody may have asked for this very crew meanwhile. Then it
			// is built after all, as any other.
			return !h.withdrawAhead(job, err)
		}
		var rejected *devcontainer.CatalogVersionError
		if errors.As(err, &rejected) {
			recordErr := h.recordCatalogRejectionAfterBuild(ctx, crewID, workspaceID, expectedDefinition)
			if errors.Is(recordErr, errBuildDefinitionChanged) {
				return true
			}
			err = errors.Join(err, recordErr)
		}
		return h.finishFailedAttempt(ctx, job, workspaceID, fmt.Errorf("provision: %w", err), &expectedDefinition)
	}

	if inventory := result.Requirements.Toolchain; inventory != nil {
		qualification := toolchain.Qualify(ctx, h.sandboxRuntime, inventory, result.Requirements.LoginPath)
		inventory.Qualification = &qualification
	}

	// #1032 (visibility mitigation): a privileged crew runs its container with
	// --privileged, which collapses the UID 1001 (agent) / 1002 (sidecar)
	// boundary that keeps a compromised agent from reading /proc/<sidecar>/mem
	// — i.e. the sidecar's crew-bound IPC token and any injected credentials.
	// The full fix (a non-privileged path for DinD etc.) is out of scope; the
	// WARN at least surfaces the trust downgrade in ops the moment such a crew
	// is provisioned, rather than leaving it silent.
	if result.Requirements.Privileged {
		h.logger.Warn("provisioned a PRIVILEGED crew — the UID 1001/1002 sidecar boundary is collapsed; a compromised agent can read the sidecar's IPC token and injected credentials (#1032)",
			"crew_id", crewID, "workspace_id", workspaceID, "base_image", baseImage)
	}

	if _, err := h.publishProvisionResult(crewID, workspaceID, expectedDefinition, result); err != nil {
		if errors.Is(err, errBuildDefinitionChanged) {
			return true
		}
		return h.finishFailedAttempt(ctx, job, workspaceID, setupfail.AtStep("save_environment", err), &expectedDefinition)
	}

	now := time.Now()
	h.mu.Lock()
	job.finishLocked("completed")
	job.CompletedAt = &now
	job.CachedImage = result.CachedImage
	job.ConfigHash = result.ConfigHash
	job.builtDefinition = &expectedDefinition
	pending := h.waitLocked(job.Pending...)
	job.Pending = nil
	h.mu.Unlock()
	h.spawnPendingPerChat(pending, nil)

	h.logger.Info("provisioning completed",
		"crew_id", crewID,
		"cached_image", result.CachedImage,
		"config_hash", result.ConfigHash,
	)
	h.wsHub.BroadcastWorkspace(workspaceID, "provision.completed", map[string]any{
		"crew_id":      crewID,
		"cached_image": result.CachedImage,
		"config_hash":  result.ConfigHash,
	})
	_, _ = h.journal.Emit(ctx, journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      crewID,
		Type:        journal.EntryProvisioningComplete,
		Severity:    journal.SeverityNotice,
		ActorType:   journal.ActorOrchestrator,
		Summary:     fmt.Sprintf("provisioning complete for crew %s", crewID),
		Payload: map[string]any{
			"crew_id":      crewID,
			"cached_image": result.CachedImage,
			"config_hash":  result.ConfigHash,
		},
		Refs: map[string]any{"crew_id": crewID},
	})
	return false
}

// markJobFailed records a failure on the job, logs it, and broadcasts a
// `provision.failed` event so any open browser updates without polling.
func (h *ProvisioningHandler) markJobFailed(job *ProvisionJob, workspaceID string, err error) {
	h.finishFailedAttempt(context.Background(), job, workspaceID, err, nil)
}

// A request can finish its SELECT before a newer save but join the job
// afterwards. Read the database outside mu and validate the generation
// under the same lock as the terminal transition. A nil attempt is terminal.
func (h *ProvisioningHandler) finishFailedAttempt(ctx context.Context, job *ProvisionJob, workspaceID string, err error, attempt *provisionDefinition) bool {
	h.mu.Lock()
	for attempt != nil && job.requestGeneration != 0 && ctx.Err() == nil {
		generation := job.requestGeneration
		h.mu.Unlock()
		var cfg, mise, image sql.NullString
		readErr := h.db.QueryRowContext(ctx, `SELECT devcontainer_config,mise_config,runtime_image FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, job.CrewID, workspaceID).Scan(&cfg, &mise, &image)
		h.mu.Lock()
		if generation != job.requestGeneration {
			continue
		}
		if readErr != nil {
			err = errors.Join(err, fmt.Errorf("check updated environment after failure: %w", readErr))
			break
		}
		if database.EffectiveCrewDevcontainerConfig(cfg.String, cfg.Valid) != attempt.Config || mise.String != attempt.Mise || image.String != attempt.Runtime {
			h.mu.Unlock()
			return true
		}
		break
	}
	err = safeSetupError(err)
	now := time.Now()
	job.finishLocked("failed")
	job.CompletedAt = &now
	job.Error, job.failure = err.Error(), err
	pending := job.Pending
	job.Pending = nil
	step, total := job.Step, job.Total
	h.mu.Unlock()
	h.logger.Error("provisioning failed", "crew_id", job.CrewID, "step", step, "total", total, "error", err)
	h.failPending(pending, err)

	h.wsHub.BroadcastWorkspace(workspaceID, "provision.failed", map[string]any{
		"crew_id": job.CrewID,
		"error":   err.Error(),
	})
	// Mirror the failure to the journal at warn so the Timeline
	// surfaces it without the viewer having to scroll. context.Background
	// because the caller's ctx may already be cancelled by the time
	// markJobFailed runs (e.g. provisioning timeout).
	_, _ = h.journal.Emit(context.Background(), journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      job.CrewID,
		Type:        journal.EntryProvisioningFailed,
		Severity:    journal.SeverityWarn,
		ActorType:   journal.ActorOrchestrator,
		Summary:     journal.SetupFailedSummary + job.CrewID,
		Payload: map[string]any{
			"crew_id": job.CrewID,
			"error":   err.Error(),
		},
		Refs: map[string]any{"crew_id": job.CrewID},
	})
	return false
}

// ProvisionRebuild invalidates the cached image and triggers re-provisioning.
// Cache invalidation and the force flag are applied only after job admission.

func (h *ProvisioningHandler) ProvisionRebuild(w http.ResponseWriter, r *http.Request) {
	if !canRole(RoleFromContext(r.Context()), "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if r.PathValue("crewId") == "" {
		replyError(w, http.StatusBadRequest, "crew ID is required")
		return
	}
	h.ProvisionTrigger(w, r.WithContext(context.WithValue(r.Context(), provisionRebuildKey{}, true)))
}

// cacheImagePrefix is the Docker repository name used for all provisioned
// devcontainer caches. CacheList and CacheDelete refuse to touch anything
// outside this namespace.

func isEmptyRequirements(r devcontainer.AggregatedRequirements) bool {
	return !r.Privileged && !r.Init &&
		len(r.ContainerEnv) == 0 &&
		len(r.Mounts) == 0 &&
		len(r.CapAdd) == 0 &&
		len(r.SecurityOpt) == 0 &&
		len(r.PostStartCommands) == 0 &&
		len(r.AdapterBinaries) == 0 &&
		r.Toolchain == nil &&
		r.LoginPath == ""
}

// crewContainerName mirrors docker.Provider.CrewContainerName for the cases
// where we don't hold a provider reference. Hardcoded to the default Docker
// prefix because the provider is the only consumer that customizes it, and
// the restart endpoint always targets that exact runtime. If we ever support
// multiple container providers per workspace, this needs to round-trip
// through the orchestrator.

// prepareLatestCrew closes the window where an agent or environment changes
// while a build is running. EnqueueForCrew coalesces those requests, so after
// success check the live configuration and adapter coverage before stopping.
// Run before releasing the slot so a queued successor can reserve it.
// Each completing job can pass on at most one place, at any concurrency.
func (h *ProvisioningHandler) prepareLatestCrew(crewID, workspaceID, builtConfig, builtMise, builtImage string, job *ProvisionJob) {
	h.mu.RLock()
	completed := job.Status == "completed"
	builtAdapters := append([]string(nil), job.adapters...)
	var ahead *aheadBuild
	if job.ahead != nil { // still nobody waits
		ahead = &aheadBuild{yields: job.ahead.yields}
	}
	if job.builtDefinition != nil {
		builtConfig, builtMise, builtImage = job.builtDefinition.Config, job.builtDefinition.Mise, job.builtDefinition.Runtime
	}
	h.mu.RUnlock()
	if !completed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	changed, err := crewPreparationChanged(ctx, h.db, crewID, workspaceID, builtConfig, builtMise, builtImage, builtAdapters)
	if err != nil {
		h.logger.Warn("check latest crew preparation", "crew_id", crewID, "error", err)
		return
	}
	if !changed {
		return
	}
	if _, err := h.enqueueBuild(ctx, crewID, workspaceID, provisionBuildRequest{previous: job, ahead: ahead}); err != nil {
		h.logger.Warn("prepare updated crew after build", "crew_id", crewID, "error", err)
	}
}

func crewPreparationChanged(ctx context.Context, db *sql.DB, crewID, workspaceID, builtConfig, builtMise, builtImage string, builtAdapters []string) (bool, error) {
	var cfg, mise, image sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT devcontainer_config, mise_config, runtime_image FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`, crewID, workspaceID).Scan(&cfg, &mise, &image); err != nil {
		return false, err
	}
	if database.EffectiveCrewDevcontainerConfig(cfg.String, cfg.Valid) != builtConfig || mise.String != builtMise || image.String != builtImage {
		return true, nil
	}
	adapters, err := crewAgentAdapters(ctx, db, crewID)
	if err != nil {
		return false, err
	}
	return strings.Join(adapters, ",") != strings.Join(builtAdapters, ","), nil
}

// provisionSummaryCrew is one row of GET /api/v1/crews/provisioning-summary.
type provisionSummaryCrew struct {
	ID    string `json:"id"`
	Slug  string `json:"slug"`
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
}

// provisionSummaryResponse is the body of GET /api/v1/crews/provisioning-summary.
type provisionSummaryResponse struct {
	Failed         []provisionSummaryCrew `json:"failed"`
	NeedsProvision []provisionSummaryCrew `json:"needs_provision"`
	Total          int                    `json:"total"`
}

// ProvisionSummary reports, for the caller's workspace, the crews whose
// latest build failed and the crews that have no built image yet. It applies
// the same rules as ProvisionStatus for each crew, but answers for the whole
// workspace in one request so the Dashboard does not fan out one call per
// crew. Readable by every member, like the crew list it mirrors (same
// workspace, not deleted, not the onboarding setup crew).
// GET /api/v1/crews/provisioning-summary
func (h *ProvisioningHandler) ProvisionSummary(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	if workspaceID == "" {
		replyError(w, http.StatusBadRequest, "workspace_id is required")
		return
	}
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT id, slug, name, COALESCE(cached_image, '')
		 FROM crews
		 WHERE workspace_id = ? AND deleted_at IS NULL AND kind != 'setup'
		 ORDER BY name COLLATE NOCASE ASC, id ASC
		 LIMIT 500`, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "query crew provisioning summary", err)
		return
	}
	type crewRow struct{ id, slug, name, cached string }
	var crews []crewRow
	for rows.Next() {
		var c crewRow
		if err := rows.Scan(&c.id, &c.slug, &c.name, &c.cached); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "scan crew provisioning summary", err)
			return
		}
		crews = append(crews, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		replyInternalError(w, h.logger, "rows iteration (provision summary)", err)
		return
	}
	rows.Close()

	failed := []provisionSummaryCrew{}
	needs := []provisionSummaryCrew{}
	for _, c := range crews {
		entry := provisionSummaryCrew{ID: c.id, Slug: c.slug, Name: c.name}
		h.mu.RLock()
		job, hasJob := h.jobs[c.id]
		var jobStatus, jobErr string
		if hasJob {
			jobStatus, jobErr = job.Status, job.Error
		}
		h.mu.RUnlock()
		switch {
		case hasJob:
			if jobStatus == "failed" {
				entry.Error = jobErr
				failed = append(failed, entry)
			} else if jobStatus != "running" && jobStatus != "pending" && c.cached == "" {
				needs = append(needs, entry)
			}
		default:
			if fail, ok := h.latestBuildFailure(r.Context(), workspaceID, c.id); ok {
				entry.Error = fail.errMsg
				failed = append(failed, entry)
			} else if c.cached == "" {
				needs = append(needs, entry)
			}
		}
	}
	writeJSON(w, http.StatusOK, provisionSummaryResponse{Failed: failed, NeedsProvision: needs, Total: len(failed) + len(needs)})
}
