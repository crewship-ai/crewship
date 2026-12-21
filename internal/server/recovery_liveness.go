package server

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// reconcileRecoveredRuntimeAtBoot is called before this server admits work.
// A persisted running flag is not liveness evidence. Only a positively
// inspected container or exact run probe can establish absence; unavailable
// providers, legacy locations and work-owned outcomes remain untouched.
func (s *Server) reconcileRecoveredRuntimeAtBoot(ctx context.Context, key string, run orchestrator.RunState) orchestrator.RunState {
	if run.Output != nil {
		return s.captureRecoveredRunResult(ctx, key, run)
	}
	if run.Status == "running" && run.ContainerID == "" {
		s.logger.Warn("recovered runtime has no recorded container identity; absence requires operator verification", "run_id", run.ID)
		return run
	}
	if !s.recoveredRuntimeAbsent(ctx, run) {
		return run
	}
	changed, err := s.orchestrator.RecordRecoveredAbsence(ctx, key, run)
	if err != nil {
		s.logger.Warn("persist recovered runtime absence", "run_id", run.ID, "error", err)
	}
	if !changed {
		return run
	}
	run.Status, run.StopJournalPending, run.StopOrigin = "cancelled", true, "recovered_absence"
	return run
}

func (s *Server) captureRecoveredRunResult(ctx context.Context, key string, run orchestrator.RunState) orchestrator.RunState {
	if run.Status != "running" || run.Output == nil || run.Output.RetainedResult != nil || s.orchestrator == nil {
		return run
	}
	snapshot, err := s.orchestrator.ReadRetainedRunResult(ctx, run)
	if err != nil || !snapshot.Complete {
		return run
	}
	updated, err := s.orchestrator.RecordRetainedRunResult(ctx, key, run, snapshot)
	if err != nil {
		s.logger.Warn("preserve recovered run result", "run_id", run.ID, "error", err)
		return run
	}
	return updated
}

func (s *Server) recoveredRuntimeAbsent(ctx context.Context, run orchestrator.RunState) bool {
	if run.Output != nil {
		// Capture may have completed while the controller was absent. Its
		// retained terminal result must be replayed before any absence-based
		// fallback. Unknown versions/locations also stay unresolved.
		return false
	}
	if run.Status != "running" || run.ID == "" || run.ID == run.AgentID || run.ContainerID == "" || run.AgentSlug == "" || s.container == nil || s.orchestrator == nil || ctx.Err() != nil {
		return false
	}
	// Durable background work owns its own reconciliation. A host chat turn
	// is the exception: only the server process that started it can deliver
	// its answer, so once that process is gone the turn can only be closed.
	// Its settlement still waits for the exact absence probe below (#4820).
	var workOwned, hostChat bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts WHERE run_id=?),
 EXISTS (SELECT 1 FROM work_attempts a JOIN work_items w ON w.id=a.work_id WHERE a.run_id=? AND w.source=? AND w.domain_kind=?)`,
		run.ID, run.ID, string(work.SourceChat), work.DomainHostChatTurn).Scan(&workOwned, &hostChat); err != nil || workOwned && !hostChat {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	status, err := s.container.ContainerStatus(probeCtx, run.ContainerID)
	if errors.Is(err, provider.ErrContainerNotFound) {
		return true
	}
	if err != nil || status == nil || status.ID != run.ContainerID {
		return false
	}
	switch status.State {
	case "stopped", "error":
		// No process can survive inside a positively inspected stopped container.
	case "running", "idle":
		alive, err := s.orchestrator.RunIsAliveAt(probeCtx, orchestrator.RunLocation{ContainerID: run.ContainerID, AgentSlug: run.AgentSlug, RunID: run.ID, Managed: run.ManagedLaunch != nil})
		if err != nil || alive {
			return false
		}
	default:
		return false
	}

	return true
}

// Only the boot snapshot is eligible. Never rediscover new runs by scanning
// all journal entries after the server has begun admitting work.
func (s *Server) reconcileRecoveredRuntimes(ctx context.Context) {
	if !s.recoveredRuntimesMu.TryLock() {
		return
	}
	defer s.recoveredRuntimesMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	keys := make([]string, 0, len(s.recoveredRuntimes))
	for key := range s.recoveredRuntimes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	start := sort.Search(len(keys), func(i int) bool { return keys[i] > s.recoveredRuntimesCursor })
	for offset := 0; offset < len(keys) && offset < 100 && ctx.Err() == nil; offset++ {
		key := keys[(start+offset)%len(keys)]
		s.recoveredRuntimesCursor = key
		expected := s.recoveredRuntimes[key]
		raw, err := s.state.Get(ctx, "agent_runs", key)
		if err != nil {
			continue
		}
		var current orchestrator.RunState
		if err = json.Unmarshal(raw, &current); err != nil {
			continue
		}
		if current.Status != "running" || !orchestrator.SameRecoveredIdentity(current, expected) {
			delete(s.recoveredRuntimes, key)
			continue
		}
		if current.Output != nil {
			s.captureRecoveredRunResult(ctx, key, current)
			continue
		}
		if !s.recoveredRuntimeAbsent(ctx, current) {
			continue
		}
		changed, err := s.orchestrator.RecordRecoveredAbsence(ctx, key, current)
		if err != nil {
			s.logger.Warn("record recovered runtime absence", "run_id", current.ID, "error", err)
			continue
		}
		if changed {
			delete(s.recoveredRuntimes, key)
		}
	}
}
