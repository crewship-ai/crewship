package api

import (
	"context"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
)

// Refreshing crews after an upgrade.
//
// A new server version may no longer accept the image a crew was built with.
// The crew's next message then builds a new one before it is answered. After a
// start the server builds those images itself, for the crews people used
// lately, so that most of them are ready before anyone writes.
//
// It is background work with no one waiting: it builds one crew at a time,
// stops as soon as a crew is started or built for any other reason, and only
// carries on after a quiet while.

const (
	// refreshRecentUse is how lately someone must have talked to a crew for it
	// to be worth rebuilding before they do so again.
	refreshRecentUse = 14 * 24 * time.Hour
	// refreshMaxCrews bounds what one server start rebuilds. The rest are
	// built by their next message, as they were before.
	refreshMaxCrews = 10
	// refreshMaxYields bounds how much unfinished work a busy server repeats.
	refreshMaxYields = 3
	// refreshQuiet is how long nothing may have been started or built.
	refreshQuiet = 30 * time.Second
	refreshPoll  = 2 * time.Second
)

type recentCrew struct{ id, workspaceID string }

// recentlyUsedCrews returns the crews people talked to lately, latest first.
// Agents that may not run, because their hiring awaits approval or their time
// is over, do not count.
func (h *ProvisioningHandler) recentlyUsedCrews(ctx context.Context) ([]recentCrew, error) {
	rows, err := h.db.QueryContext(ctx, `
		SELECT c.id, c.workspace_id
		FROM crews c
		JOIN workspaces w ON w.id = c.workspace_id AND w.deleted_at IS NULL
		JOIN agents a ON a.crew_id = c.id AND a.deleted_at IS NULL
			AND a.expired_at IS NULL AND a.status != 'PENDING_REVIEW'
		JOIN chats ch ON ch.agent_id = a.id
		WHERE c.deleted_at IS NULL
		GROUP BY c.id, c.workspace_id
		HAVING MAX(julianday(COALESCE(ch.last_activity_at, ch.started_at))) >= julianday(?)
		ORDER BY MAX(julianday(COALESCE(ch.last_activity_at, ch.started_at))) DESC, c.id`,
		time.Now().Add(-refreshRecentUse).UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var crews []recentCrew
	for rows.Next() {
		var c recentCrew
		if err := rows.Scan(&c.id, &c.workspaceID); err != nil {
			return nil, err
		}
		crews = append(crews, c)
	}
	return crews, rows.Err()
}

// quietTimes returns how long nothing may have been asked for, and how often to look.
func (h *ProvisioningHandler) quietTimes() (quiet, poll time.Duration) {
	if h.refreshQuiet > 0 {
		return h.refreshQuiet, h.refreshQuiet / 4
	}
	return refreshQuiet, refreshPoll
}

// busyLocked requires h.mu. It reports whether anything is being built, or
// anyone asked for a crew a moment ago.
func (h *ProvisioningHandler) busyLocked() bool {
	quiet, _ := h.quietTimes()
	if time.Since(h.lastBuildDemand) < quiet {
		return true
	}
	for _, job := range h.jobs {
		if job.Status == "pending" || job.Status == "running" {
			return true
		}
	}
	return false
}

// waitUntilQuiet returns once nothing is being built and nothing has asked for
// a crew for a while.
func (h *ProvisioningHandler) waitUntilQuiet(ctx context.Context) error {
	_, poll := h.quietTimes()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		h.mu.RLock()
		busy := h.busyLocked()
		h.mu.RUnlock()
		if !busy {
			return nil
		}
	}
}

// RefreshRecentCrews builds, one at a time, the images of recently used crews
// that their next message would otherwise have to build. A crew whose image is
// still good costs one look at the database.
func (h *ProvisioningHandler) RefreshRecentCrews() {
	if h == nil || h.provisioner == nil || !h.prepareAhead {
		return
	}
	h.mu.Lock()
	h.lastBuildDemand = time.Now() // let the start itself settle first
	h.mu.Unlock()
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		ctx := h.backgroundContext()
		crews, err := h.recentlyUsedCrews(ctx)
		if err != nil {
			h.logger.Warn("crews were not refreshed; their next message will build them", "error", err)
			return
		}
		built, yields := 0, 0
		for i := 0; i < len(crews) && built < refreshMaxCrews; {
			crew := crews[i]
			if h.waitUntilQuiet(ctx) != nil {
				return
			}
			needsBuild, ready, reason, err := crewImageReady(ctx, h.db, crew.id, crew.workspaceID, func(ref string) bool {
				return h.imagePresentLocally(ctx, ref)
			})
			if err != nil || !needsBuild || ready {
				i++ // good as it is, or deleted since
				continue
			}
			if err := h.roomToPrepareAhead(ctx); err != nil {
				h.logger.Warn("crews were not refreshed; their next message will build them", "error", err)
				return
			}
			_, err = h.enqueueBuild(ctx, crew.id, crew.workspaceID, provisionBuildRequest{automatic: true, ahead: &aheadBuild{yields: true}})
			if errors.Is(err, errRefreshBusy) {
				continue // someone came first since it was quiet; wait again
			}
			if errors.Is(err, chatbridge.ErrEnvironmentMissing) {
				// Nothing replaces a missing image by itself, the next message neither.
				h.logger.Warn("crew was not refreshed; its environment is missing from this server, rebuild it with: crewship crew rebuild <crew>", "crew_id", crew.id, "error", err)
				i++
				continue
			}
			if err != nil {
				h.logger.Warn("crew was not refreshed; its next message will build it", "crew_id", crew.id, "error", err)
				i++
				continue
			}
			h.logger.Info("refreshing crew before its next message", "crew_id", crew.id, "reason", reason)
			if h.waitUntilQuiet(ctx) != nil {
				return
			}
			h.mu.RLock()
			finished := h.jobs[crew.id] != nil
			h.mu.RUnlock()
			if finished {
				built++
				i++
			} else if yields++; yields == refreshMaxYields {
				h.logger.Info("crew refresh stopped; the server is busy")
				return
			}
		}
	}()
}
