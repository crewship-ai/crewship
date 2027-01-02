package api

import (
	"context"
	"errors"
	"time"
)

var (
	errAheadYielded = errors.New("background build gave way to other work")
	errNoRoomAhead  = errors.New("not enough spare disk space to build ahead")
	errRefreshBusy  = errors.New("crews are being started or built for someone")
)

// aheadBuild marks a job nobody waits for. It is dropped from the job as soon
// as somebody asks for the crew, and the build then goes on like any other.
// Guarded by ProvisioningHandler.mu.
type aheadBuild struct {
	yields  bool // stops when another crew is started or built
	yielded bool
	stop    context.CancelCauseFunc // nil until the image build runs
}

func yieldedBuild(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errAheadYielded)
}

func (h *ProvisioningHandler) isAhead(job *ProvisionJob) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return job.ahead != nil
}

func (h *ProvisioningHandler) isRefresh(job *ProvisionJob) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return job.ahead != nil && job.ahead.yields
}

// aheadKey carries a func() bool that reports whether a build still has nobody
// waiting for it. The provisioner passes its context to the last space check.
type aheadKey struct{}

func withAheadBuild(ctx context.Context, ahead func() bool) context.Context {
	return context.WithValue(ctx, aheadKey{}, ahead)
}

func buildingAhead(ctx context.Context) bool {
	ahead, _ := ctx.Value(aheadKey{}).(func() bool)
	return ahead != nil && ahead()
}

// yieldRefresh stops the background refresh of every other crew. A refresh of
// crewID itself goes on: it is what the caller needs, and joining it is faster.
func (h *ProvisioningHandler) yieldRefresh(crewID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastBuildDemand = time.Now()
	for id, job := range h.jobs {
		if id == crewID || job.ahead == nil || !job.ahead.yields || (job.Status != "pending" && job.Status != "running") {
			continue
		}
		job.ahead.yielded = true
		if job.ahead.stop != nil {
			job.ahead.stop(errAheadYielded)
		}
	}
}

// refreshMayStartLocked requires h.mu. A refresh is queued under the same lock
// that a person's request takes to stop refreshes, so one of the two always
// sees the other. Any other build may start.
func (h *ProvisioningHandler) refreshMayStartLocked(ahead *aheadBuild) error {
	if ahead != nil && ahead.yields && h.busyLocked() {
		return errRefreshBusy
	}
	return nil
}

// aheadContext returns the context of a build made ahead: it tells the space
// check so, and a refresh also ends with it when the refresh gives way or the
// server stops. Any other build keeps ctx.
func (h *ProvisioningHandler) aheadContext(ctx context.Context, job *ProvisionJob) (context.Context, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ahead := job.ahead
	if ahead == nil {
		return ctx, func() {}
	}
	buildCtx := withAheadBuild(ctx, func() bool { return h.isAhead(job) })
	if !ahead.yields {
		return buildCtx, func() {}
	}
	buildCtx, cancel := context.WithCancelCause(buildCtx)
	ahead.stop = cancel
	if ahead.yielded {
		cancel(errAheadYielded)
	}
	unhook := context.AfterFunc(h.backgroundContext(), func() {
		if h.isAhead(job) {
			cancel(errAheadYielded)
		}
	})
	return buildCtx, func() {
		unhook()
		cancel(nil)
	}
}

// withdrawAhead forgets a build made ahead that gave way or found no room, as
// if it had never begun: nothing failed for anyone. It reports false when
// somebody asked for the crew before that; the job then has to build after all.
func (h *ProvisioningHandler) withdrawAhead(job *ProvisionJob, reason error) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if job.ahead == nil {
		return false
	}
	job.Status = "withdrawn"
	if h.jobs[job.CrewID] == job {
		delete(h.jobs, job.CrewID)
	}
	h.logger.Info("crew was not built ahead; its next message will build it", "crew_id", job.CrewID, "reason", reason)
	return true
}
