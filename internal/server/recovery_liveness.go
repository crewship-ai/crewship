package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"sync"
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
	absent := s.recoveredRuntimeAbsent(ctx, run)
	// An agent that ends with its server may still be there at this moment. Only
	// a later look says that it works on.
	s.forgetSurvivor(run.ID)
	if !absent {
		return run
	}
	changed, err := s.orchestrator.RecordRecoveredAbsence(ctx, key, run)
	if err != nil {
		s.logger.Warn("persist recovered runtime absence", "run_id", run.ID, "error", err)
	}
	if !changed {
		return run
	}
	return orchestrator.RecoveredEnd(run)
}

// reopenUnsettledCancel returns a cancelled run whose own attempt is still open
// to boot recovery: the earlier server died before it had closed the turn or the
// work, and those would wait for good. Without an open attempt nothing changes.
func (s *Server) reopenUnsettledCancel(ctx context.Context, key string, run orchestrator.RunState) orchestrator.RunState {
	if run.Status != "cancelled" || run.StopRequest == nil || run.StopJournalPending || run.Output != nil || run.ID != key || s.orchestrator == nil {
		return run
	}
	var open bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts a JOIN work_items w ON w.id=a.work_id AND w.generation=a.generation
 WHERE a.run_id=? AND w.agent_id=? AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL AND w.state IN ('starting','running','needs_reconciliation'))`,
		run.ID, run.AgentID).Scan(&open)
	if err == nil && open {
		run, err = s.orchestrator.ReopenCancelledRun(ctx, run)
	}
	if err != nil {
		s.logger.Error("could not finish a cancelled run of the earlier server", "run_id", run.ID, "error", err)
	}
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

// A controller error can precede inspection. Match only the open attempt of this
// chat that nobody finishes any more, never a background run or a newer
// generation. A turn that its expired lease parked has no exit evidence at all,
// and one of an earlier server may not even be parked yet.
func (s *Server) parkedDirectChat(ctx context.Context, key string, run orchestrator.RunState) (bool, error) {
	if !run.DirectChatError() || key != run.ID {
		return false, nil
	}
	var ended bool
	err := s.db.QueryRowContext(ctx, `SELECT a.ended_at IS NOT NULL FROM work_attempts a
 JOIN work_items w ON w.id=a.work_id AND w.generation=a.generation
 WHERE a.run_id=? AND a.runtime_locator='agent-run:'||a.run_id AND a.runtime_phase<>'planned'
 AND a.exit_evidence IN ('execution_outcome_unknown','')
 AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL
 AND w.source='chat' AND w.domain_kind=? AND w.state IN ('starting','running','needs_reconciliation')
 AND w.workspace_id=? AND w.agent_id=? AND w.session_id=? AND COALESCE(w.crew_id,'')=?`,
		run.ID, work.DomainHostChatTurn, run.WorkspaceID, run.AgentID, run.ChatID, run.CrewID).Scan(&ended)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && s.nobodyFinishes(run.ID, run.ChatID, ended), err
}

// trackParkedChats adds the direct chat turns that this server parked itself.
// The ledger names them, so no run that is still being worked on is picked up.
// The caller holds recoveredRuntimesMu.
func (s *Server) trackParkedChats(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT a.run_id FROM work_items w
 JOIN work_attempts a ON a.work_id=w.id AND a.generation=w.generation
 WHERE w.state='needs_reconciliation' AND w.source='chat' AND w.domain_kind=?
 AND a.exit_evidence IN ('execution_outcome_unknown','') AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL`, work.DomainHostChatTurn)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if _, tracked := s.recoveredRuntimes[id]; !tracked {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		run, err := s.parkedChatRun(ctx, id)
		if errors.Is(err, orchestrator.ErrRunNotRecovered) || (err == nil && s.orchestrator.RunLocallyOwned(id)) {
			continue
		}
		if err != nil {
			return err
		}
		if s.recoveredRuntimes == nil {
			s.recoveredRuntimes = make(map[string]orchestrator.RunState)
		}
		s.recoveredRuntimes[id] = run
	}
	return nil
}

// announceParkedChats tells everybody who has a chat open that its turn has
// been parked since the last pass. The dispatcher parks it when its lease
// expires, and no stream ends at that moment: an open page would keep what it
// knew before. One caller at a time.
func (s *Server) announceParkedChats(ctx context.Context) error {
	if s.db == nil || s.wsHub == nil {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, session_id FROM work_items
 WHERE state=? AND source=? AND domain_kind=? AND COALESCE(session_id,'')<>''`,
		string(work.StateNeedsReconciliation), string(work.SourceChat), work.DomainHostChatTurn)
	if err != nil {
		return err
	}
	defer rows.Close()
	parked, chats := map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var id, chatID string
		if err := rows.Scan(&id, &chatID); err != nil {
			return err
		}
		parked[id] = true
		if !s.announcedParked[id] {
			chats[chatID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.announcedParked = parked
	for chatID := range chats {
		s.wsHub.PublishRunState(chatID)
	}
	return nil
}

// parkedChatRun reads the record of a parked direct chat turn, or returns
// ErrRunNotRecovered when runID is anything else.
func (s *Server) parkedChatRun(ctx context.Context, runID string) (orchestrator.RunState, error) {
	var run orchestrator.RunState
	raw, err := s.state.Get(ctx, "agent_runs", runID)
	if err != nil {
		return run, err
	}
	if len(raw) == 0 {
		return run, orchestrator.ErrRunNotRecovered
	}
	if err := json.Unmarshal(raw, &run); err != nil {
		return run, err
	}
	parked, err := s.parkedDirectChat(ctx, runID, run)
	if err == nil && !parked {
		err = orchestrator.ErrRunNotRecovered
	}
	return run, err
}

// closedAttemptSQL finds an attempt with an outcome, for example one a person
// marked as failed, that left no result. The dispatcher publishes only results,
// so such an outcome never ends the run in the history.
const closedAttemptSQL = `EXISTS (SELECT 1 FROM work_attempts WHERE run_id=? AND run_status<>'' AND run_result_json IS NULL)`

func (s *Server) recoveredRuntimeAbsent(ctx context.Context, run orchestrator.RunState) bool {
	if run.Output != nil {
		// Capture may have completed while the controller was absent. Its
		// retained terminal result must be replayed before any absence-based
		// fallback. Unknown versions/locations also stay unresolved.
		return false
	}
	if run.DirectChatError() && ctx.Err() == nil && s.container != nil && s.orchestrator != nil {
		parked, err := s.parkedDirectChat(ctx, run.ID, run)
		if err != nil || !parked {
			return false
		}
		// A missing leader says nothing about helpers left in a live container.
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		absent, err := orchestrator.ContainerRuntimeAbsent(probe, s.container, run.ContainerID)
		return err == nil && absent
	}
	if run.Status != "running" || run.ID == "" || run.ID == run.AgentID || run.ContainerID == "" || run.AgentSlug == "" || s.container == nil || s.orchestrator == nil || ctx.Err() != nil {
		return false
	}
	working := false
	defer func() { s.noteSurvivor(run, working) }()
	// Durable background work owns its own reconciliation. A host chat turn
	// is the exception: only the server process that started it can deliver
	// its answer, so once that process is gone the turn can only be closed.
	// Its settlement still waits for the exact absence probe below (#4820).
	// So does the end of a run that a person had stopped, and that of an attempt
	// which is closed already: nobody else is going to end that run.
	// Work closed once the end of its run was proven leaves the record to us too.
	var workOwned, hostChat, closed, proven bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts WHERE run_id=?),
 EXISTS (SELECT 1 FROM work_attempts a JOIN work_items w ON w.id=a.work_id WHERE a.run_id=? AND w.source=? AND w.domain_kind=?),
 `+closedAttemptSQL+`,
 EXISTS (SELECT 1 FROM work_attempts WHERE run_id=? AND run_status<>'' AND runtime_end_confirmed_at IS NOT NULL)`,
		run.ID, run.ID, string(work.SourceChat), work.DomainHostChatTurn, run.ID, run.ID).Scan(&workOwned, &hostChat, &closed, &proven); err != nil || workOwned && !hostChat && !closed && !proven && !run.StopUnderWay() {
		return false
	}
	if run.StartReleased {
		return true // proven and stored before; the container may run again since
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
		working = alive && err == nil
		// A run with a proven end need not be found again. A new start of its
		// container takes away what names it, and then only the look decides. A
		// start that may still come holds on, and a chat has its own settlement.
		unfound := err != nil
		if alive || unfound && (!proven || hostChat || run.StartingExecID != "" && !run.StartRuledOut) {
			return false
		}
		// The CLI may end with the server while a command it had started works
		// on in a session of its own. A stop, and work that a person has closed,
		// need only the end of the agent.
		if (unfound || !closed && !run.StopUnderWay()) && !s.orchestrator.RunLeftNothing(ctx, run) {
			return false
		}
	default:
		return false
	}

	return true
}

// overdueRunInterval is how often a run that has to end is asked to.
const overdueRunInterval = 30 * time.Second

// endOverdueRuns asks for the end of each protected run an earlier server left
// at work although it has to end, until it does. What the run had finished by
// then is kept: the recovery of its output settles it either way.
func (s *Server) endOverdueRuns(ctx context.Context) {
	s.recoveredRuntimesMu.Lock()
	var ids []string
	for id, run := range s.recoveredRuntimes {
		if run.Output != nil {
			ids = append(ids, id)
		}
	}
	s.recoveredRuntimesMu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		one, cancel := context.WithTimeout(ctx, 10*time.Second)
		asked, err := s.orchestrator.EndOverdueProtectedRun(one, id)
		cancel()
		if err != nil {
			s.logger.Warn("an agent that has to end is still at work", "run_id", id, "error", err)
		} else if asked {
			s.logger.Info("ended an agent that an earlier server could not stop", "run_id", id)
		}
	}
}

// resumeRequestedStops finishes the stops a restart cut off, each on its own:
// the person who asked must not have to ask again. The result waits for them.
func (s *Server) resumeRequestedStops(ctx context.Context) *sync.WaitGroup {
	resumed := &sync.WaitGroup{}
	s.recoveredRuntimesMu.Lock()
	var runs []orchestrator.RunState
	for _, run := range s.recoveredRuntimes {
		if run.StopUnderWay() && run.Output == nil && run.ContainerID != "" && run.AgentSlug != "" {
			runs = append(runs, run)
		}
	}
	s.recoveredRuntimesMu.Unlock()
	for _, run := range runs {
		s.bgWg.Add(1)
		resumed.Add(1)
		go func() {
			defer s.bgWg.Done()
			defer resumed.Done()
			ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			err := s.orchestrator.ResumeStop(ctx, run, func(ctx context.Context) bool { return s.recoveredRuntimeAbsent(ctx, run) })
			if err != nil && !errors.Is(err, orchestrator.ErrRunEndedUnstopped) {
				s.logger.Warn("a stop interrupted by the restart is not confirmed", "run_id", run.ID, "error", err)
			}
			if err := s.flushRecoveredStops(ctx); err != nil {
				s.logger.Warn("project resumed stop", "run_id", run.ID, "error", err)
			}
		}()
	}
	return resumed
}

// Only the boot snapshot and turns the ledger holds as parked are eligible.
// Never rediscover new runs by scanning all journal entries after the server
// has begun admitting work.
func (s *Server) reconcileRecoveredRuntimes(ctx context.Context) {
	if s.orchestrator != nil && s.state != nil {
		heldCtx, heldCancel := context.WithTimeout(ctx, 5*time.Second)
		s.orchestrator.ReleaseRecoveredStarts(heldCtx)
		heldCancel()
	}
	if !s.recoveredRuntimesMu.TryLock() {
		return
	}
	defer s.recoveredRuntimesMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if s.orchestrator != nil && s.state != nil && s.db != nil {
		if err := s.trackParkedChats(ctx); err != nil {
			s.logger.Warn("find parked chat turns", "error", err)
		}
	}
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
		if !orchestrator.SameRecoveryCandidate(current, expected) {
			delete(s.recoveredRuntimes, key)
			s.noteSurvivor(expected, false)
			continue
		}
		if current.Output != nil {
			current = s.captureRecoveredRunResult(ctx, key, current)
			s.lookForProtectedSurvivor(ctx, current)
			s.extendUnlimitedSurvivor(ctx, current)
			continue
		}
		if !s.recoveredRuntimeAbsent(ctx, current) {
			if current.StopUnderWay() && current.StartingExecID != "" {
				// The agent may have appeared only after its stop gave up.
				stopCtx, stopCancel := context.WithTimeout(ctx, 2*time.Second)
				_, _ = s.orchestrator.StopRunAt(stopCtx, orchestrator.RunLocation{ContainerID: current.ContainerID, AgentSlug: current.AgentSlug, RunID: current.ID, Managed: current.ManagedLaunch != nil})
				stopCancel()
			}
			s.extendUnlimitedSurvivor(ctx, current)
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
