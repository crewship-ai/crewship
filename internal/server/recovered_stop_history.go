package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
)

// flushRecoveredStops drains the durable stop outbox. Runtime absence is
// already confirmed; this retries only history projection, never execution.
// Work-owned attempts retain their own fenced outcome authority.
func (s *Server) flushRecoveredStops(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return s.flushRecoveredStopsBatch(ctx, nil)
}

var errMissingStopOwner = fmt.Errorf("missing active agent: %w", sql.ErrNoRows)

type stopOwner struct{ run, agent, workspace string }

// Only the periodic worker keeps this state. Remember at most one batch
// (100 records). Rotating batches or a skipped drain can produce fresh
// details, but no count follows a resolved owner into another incident.
type stopRetryWarnings struct {
	last map[stopOwner]int
}

func (s *Server) retryRecoveredStops(ctx context.Context, w *stopRetryWarnings, tick int) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	previous := w.last
	w.last = make(map[stopOwner]int)
	err := s.flushRecoveredStopsBatch(ctx, func(run orchestrator.RunState, err error) bool {
		if !errors.Is(err, errMissingStopOwner) {
			return false
		}
		key := stopOwner{run.ID, run.AgentID, run.WorkspaceID}
		count, seen := previous[key]
		if seen {
			count++
		}
		w.last[key] = count
		return seen
	})
	// Report new failures immediately and summarize repeats every five minutes.
	if err == nil && (tick%10 != 0 || len(w.last) == 0) {
		return
	}
	repeated := 0
	for key, count := range w.last {
		repeated += count
		w.last[key] = 0
	}
	if err != nil {
		s.logger.Warn("confirmed stop history pending retry", "error", err, "repeated_missing_owner", repeated)
	} else {
		s.logger.Warn("confirmed stop history pending retry", "missing_owners", len(w.last), "repeated_missing_owner", repeated)
	}
}

// flushRecoveredStopsBatch bounds work by count and honors the caller's time
// budget. Keeping the policies separate lets the count/fairness test exercise
// all three batches without depending on shared-host throughput under -race.
func (s *Server) flushRecoveredStopsBatch(ctx context.Context, repeated func(orchestrator.RunState, error) bool) error {
	if s.state == nil || s.db == nil || s.journalWriter == nil {
		return nil
	}
	// Explicit stops and periodic recovery can overlap. One drain owns the
	// cursor; another caller can leave its durable marker for the next tick.
	if !s.recoveredStopsMu.TryLock() {
		return nil
	}
	defer s.recoveredStopsMu.Unlock()
	states, err := s.state.List(ctx, "agent_runs")
	if err != nil {
		return err
	}
	// Resume after the last visited key, wrapping at the end. Failed
	// projections retain their markers without starving the next batch.
	// Provider List returns a map, so its order is not a cursor.
	keys := make([]string, 0, len(states))
	for key, raw := range states {
		if err := ctx.Err(); err != nil {
			return err
		}
		keys = append(keys, key)
		var run orchestrator.RunState
		if err := json.Unmarshal(raw, &run); err != nil {
			// Corruption with a readable owner only protects that agent.
			if owner := orchestrator.RuntimeRecordAgent(raw); owner != "" {
				continue
			}
			// Without an owner, absence cannot safely be projected.
			return fmt.Errorf("inspect runtime ownership for stop projection: %w", err)
		}
	}
	sort.Strings(keys)
	start := sort.Search(len(keys), func(i int) bool { return keys[i] > s.recoveredStopsCursor })
	var failures []error
	processed := 0
	for offset := 0; offset < len(keys) && processed < 100; offset++ {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		key := keys[(start+offset)%len(keys)]
		s.recoveredStopsCursor = key
		raw := states[key]
		var run orchestrator.RunState
		if err := json.Unmarshal(raw, &run); err != nil {
			failures = append(failures, err)
			continue
		}
		if !pendingStopProjection(run) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		processed++
		if err := s.projectRecoveredStop(ctx, run); err != nil {
			// Only coalesce reports after the full projection attempt.
			if repeated != nil && repeated(run, err) {
				continue
			}
			if s.logger != nil {
				s.logger.Warn("recovered stop history not projected", "run_id", run.ID, "agent_id", run.AgentID, "error", err)
			}
			failures = append(failures, fmt.Errorf("project confirmed stop %s: %w", run.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Server) projectRecoveredStop(ctx context.Context, run orchestrator.RunState) error {
	if run.ID == "" || run.AgentID == "" {
		return fmt.Errorf("recovered stop lacks confirmed run or agent identity")
	}
	startRecorded := true
	var workspace string
	var terminal, workOwned, recoveredTerminal bool
	err := s.db.QueryRowContext(ctx, `SELECT je.workspace_id,
 EXISTS (SELECT 1 FROM journal_entries t WHERE t.workspace_id=je.workspace_id AND t.trace_id=je.trace_id
   AND t.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop') AND (t.entry_type<>'run.recovered_stop' OR t.agent_id=je.agent_id)),
 EXISTS (SELECT 1 FROM work_attempts a WHERE a.run_id=je.trace_id),
 EXISTS (SELECT 1 FROM journal_entries t WHERE t.id='recovered-stop:' || je.trace_id AND t.workspace_id=je.workspace_id)
 FROM journal_entries je WHERE je.trace_id=? AND je.agent_id=? AND je.entry_type='run.started' LIMIT 1`, run.ID, run.AgentID).
		Scan(&workspace, &terminal, &workOwned, &recoveredTerminal)
	if errors.Is(err, sql.ErrNoRows) {
		startRecorded = false
		// Manual IPC runs may never emit run.started. A confirmed stop can
		// still publish its own terminal event without fabricating a start.
		workspace, err = s.recoveredStopWorkspace(ctx, run)
		if err != nil {
			return err
		}
		var conflicting bool
		err = s.db.QueryRowContext(ctx, `SELECT
          EXISTS (SELECT 1 FROM journal_entries WHERE workspace_id=? AND trace_id=? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop')),
          EXISTS (SELECT 1 FROM work_attempts WHERE run_id=?),
          EXISTS (SELECT 1 FROM journal_entries WHERE id=? AND workspace_id=? AND agent_id=?),
          EXISTS (SELECT 1 FROM journal_entries WHERE trace_id=? AND entry_type IN ('run.started','run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop') AND (workspace_id<>? OR COALESCE(agent_id,'')<>?))`,
			workspace, run.ID, run.ID, "recovered-stop:"+run.ID, workspace, run.AgentID, run.ID, workspace, run.AgentID).Scan(&terminal, &workOwned, &recoveredTerminal, &conflicting)
		if err != nil {
			return err
		}
		if conflicting {
			return fmt.Errorf("recovered run %s has conflicting journal ownership", run.ID)
		}
	}
	if err != nil {
		return err
	}
	if run.WorkspaceID != "" && run.WorkspaceID != workspace {
		return fmt.Errorf("recovered run %s workspace disagrees with journal", run.ID)
	}
	origin, reason, summary, idleStatus := "agent_stop", "confirmed_runtime_stop", "run cancelled after confirmed runtime stop", "STOPPED"
	kind := journal.EntryRunCancelled
	switch run.StopOrigin {
	case "recovered_absence":
		origin, reason, summary, idleStatus = "recovered_absence", "recovered_runtime_absent", "recovered run ended without a verified outcome", "IDLE"
	case orchestrator.ChatStopOrigin:
		// The user stopped a chat turn, possibly before a restart. The agent
		// was never stopped, only that turn.
		origin, reason, summary, idleStatus = orchestrator.ChatStopOrigin, "chat_stop_after_restart", "chat reply stopped by request", "IDLE"
	case orchestrator.RoutineStopOrigin:
		origin, reason, summary, idleStatus = orchestrator.RoutineStopOrigin, "routine_cancelled", "agent of a routine step stopped with its cancelled routine", "IDLE"
	case orchestrator.RoutineRestartOrigin:
		origin, reason, summary, idleStatus = orchestrator.RoutineRestartOrigin, "routine_restarted", "agent of a routine step stopped after a server restart; its routine starts the step again", "IDLE"
	case orchestrator.WorkCancelOrigin:
		origin, reason, summary, idleStatus = orchestrator.WorkCancelOrigin, "work_cancelled", "run ended after its work was cancelled", "IDLE"
	case orchestrator.DetachedConfirmedGoneOrigin:
		// The exec outlived its monitoring budget and nobody holds its exit
		// result; the hold only confirmed the runtime gone (#5510, #5511).
		origin, reason, summary, idleStatus = orchestrator.DetachedConfirmedGoneOrigin, "detached_exec_confirmed_gone", "run failed: its detached exec ended without a verified result", "IDLE"
		kind = journal.EntryRunFailed
	case orchestrator.LoopDetectedOrigin:
		origin, reason, summary, idleStatus = orchestrator.LoopDetectedOrigin, "loop_detected", "run failed: the agent kept repeating the same tool call", "IDLE"
		kind = journal.EntryRunFailed
	}
	if run.StopRequest != nil && !run.CommandMayFinish {
		// A routine of this agent may have been cut off in the middle of a script.
		if run.CommandMayFinish, err = pipeline.SourceLeftStep(ctx, s.db, run.ID); err != nil {
			return err
		}
	}
	// A host chat turn has no other settlement owner once its server is gone:
	// the confirmed absence this marker carries is exactly what settles it.
	interruptedChat := false
	if workOwned && !startRecorded {
		// Without a recorded start the chat turn may be one that its server is
		// only just opening or closing. That one finishes it.
		turns, err := s.unclosedTurns(ctx, run.ID)
		if err != nil {
			return err
		}
		if len(turns) == 1 && !s.nobodyFinishes(run.ID, turns[0].chatID, turns[0].ended) {
			return nil // the marker stays for the next pass
		}
	}
	if workOwned {
		if interruptedChat, err = s.settleInterruptedChat(ctx, run.ID, run.StopOrigin); err != nil {
			return err
		}
	}
	if interruptedChat && run.StopOrigin == "recovered_absence" {
		reason, summary = "server_restart", "chat reply interrupted by a server restart"
	}
	if interruptedChat && !terminal && run.StopOrigin == orchestrator.DetachedConfirmedGoneOrigin && s.convStore != nil {
		// What the chat is told depends on what it shows, and it is told once.
		if chatID := s.recoveredChatID(ctx, run, workspace); chatID != "" {
			if _, _, err := s.savedReply(ctx, chatID, run.ID); err != nil && !s.staysUnreadable(run.ID, false) {
				return err
			}
		}
	}
	closed := false
	if !terminal && workOwned && startRecorded && !interruptedChat {
		if err = s.db.QueryRowContext(ctx, `SELECT `+closedAttemptSQL, run.ID).Scan(&closed); err != nil {
			return err
		}
	}
	errorMessage := ""
	if closed && run.StopOrigin == "recovered_absence" {
		// The work keeps the outcome it was given. Of the run only the end is
		// known, and nobody may take that for a confirmed cancellation.
		origin, reason, summary = orchestrator.DetachedConfirmedGoneOrigin, "runtime_gone_result_unknown", "run ended without a verified result; its work was already settled"
		kind = journal.EntryRunFailed
		errorMessage = "The agent's process is confirmed gone, but the result of this run is not known. Its work was already settled."
	}
	if !terminal {
		if workOwned && startRecorded && !interruptedChat && !closed {
			// Dispatcher owns the outcome; acknowledging our projection marker
			// does not settle or overwrite its fenced attempt. A person's stop
			// with a proven end is that outcome, and nobody else knows of it.
			if run.StopRequest != nil && run.StopOrigin == run.StopRequest.Origin && !run.CommandMayFinish {
				settle := work.NewStore(s.db).SettleStoppedRun
				if origin == orchestrator.WorkCancelOrigin {
					settle = work.NewStore(s.db).SettleCancelledRun
				}
				if _, err := settle(ctx, run.ID, origin); err != nil {
					return err
				}
			}
			return s.ackRecoveredStop(ctx, run.ID)
		}
		metadata := map[string]any{"stop_origin": origin}
		if run.CommandMayFinish {
			metadata["command_may_finish"] = true
		}
		payload := map[string]any{"reason": reason, "metadata": metadata}
		if errorMessage != "" {
			payload["error_message"] = errorMessage
		}
		if !startRecorded {
			kind = journal.EntryRunRecoveredStop
			summary = "Stopped during recovery. The start was not recorded."
			if run.StopOrigin == orchestrator.DetachedConfirmedGoneOrigin {
				summary = "Detached run ended without a verified result; its start was not recorded."
			}
			if run.StopOrigin == orchestrator.LoopDetectedOrigin {
				summary = "Run ended because the agent kept repeating the same tool call; its start was not recorded."
			}
			payload["start_recorded"] = false
		}
		if _, err := s.journalWriter.EmitSync(ctx, journal.Entry{
			ID: "recovered-stop:" + run.ID, WorkspaceID: workspace, AgentID: run.AgentID,
			TraceID: run.ID, Type: kind, Severity: journal.SeverityNotice,
			ActorType: journal.ActorSystem, Summary: summary,
			Payload: payload,
		}); err != nil {
			return err
		}
		recoveredTerminal = true
		if interruptedChat {
			s.announceInterruptedChatReply(ctx, s.recoveredChatID(ctx, run, workspace), run.AgentID, run.ID, run.StopOrigin, run.CommandMayFinish)
		}
	}
	if recoveredTerminal {
		apply := func(locallyActive bool) error {
			// Direct IPC runs may have no journal start. Their durable runtime
			// records must also keep the agent RUNNING. Admission registration
			// stays locked through the SQL projection when an orchestrator exists.
			states, err := s.state.List(ctx, "agent_runs")
			if err != nil {
				return err
			}
			for _, raw := range states {
				var other orchestrator.RunState
				if err = json.Unmarshal(raw, &other); err != nil {
					owner := orchestrator.RuntimeRecordAgent(raw)
					if owner == "" {
						return err
					}
					if owner == run.AgentID {
						locallyActive = true
					}
					continue
				}
				if other.AgentID == run.AgentID && other.Status == "running" {
					locallyActive = true
				}
			}
			_, err = s.db.ExecContext(ctx, `UPDATE agents SET status=CASE WHEN ? OR EXISTS (
 SELECT 1 FROM journal_entries started WHERE started.workspace_id=? AND started.agent_id=? AND started.entry_type='run.started'
 AND NOT EXISTS (SELECT 1 FROM journal_entries done WHERE done.workspace_id=started.workspace_id AND done.trace_id=started.trace_id
   AND done.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop') AND (done.entry_type<>'run.recovered_stop' OR done.agent_id=started.agent_id))
 ) THEN 'RUNNING' ELSE ? END, updated_at=? WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, locallyActive,
				workspace, run.AgentID, idleStatus, time.Now().UTC().Format(time.RFC3339), run.AgentID, workspace)
			return err
		}
		var err error
		if s.orchestrator != nil {
			err = s.orchestrator.ReconcileAgentActivity(run.AgentID, apply)
		} else {
			err = apply(false)
		}
		if err != nil {
			return err
		}
	}

	return s.ackRecoveredStop(ctx, run.ID)
}

func (s *Server) ackRecoveredStop(ctx context.Context, id string) error {
	atomic, ok := s.state.(provider.AtomicStateProvider)
	if !ok {
		return fmt.Errorf("state provider cannot atomically acknowledge recovered stop")
	}
	return atomic.Update(ctx, "agent_runs", id, func(raw []byte) ([]byte, error) {
		if raw == nil {
			return nil, nil
		}
		var current orchestrator.RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		current.StopJournalPending = false
		return json.Marshal(current)
	})
}

// Missing-start history requires BOTH the captured scope and its current
// non-deleted agent to agree. Neither can stand in for the other.
func (s *Server) recoveredStopWorkspace(ctx context.Context, run orchestrator.RunState) (string, error) {
	if run.WorkspaceID == "" || run.AgentID == "" {
		return "", fmt.Errorf("recovered run %s lacks captured ownership", run.ID)
	}
	var agentWorkspace string
	err := s.db.QueryRowContext(ctx, `SELECT a.workspace_id FROM agents a
 JOIN workspaces w ON w.id=a.workspace_id WHERE a.id=? AND a.deleted_at IS NULL`, run.AgentID).Scan(&agentWorkspace)
	if errors.Is(err, sql.ErrNoRows) {
		err = errMissingStopOwner
	}
	if err != nil {
		return "", fmt.Errorf("confirm recovered run %s agent ownership: %w", run.ID, err)
	}
	if agentWorkspace != run.WorkspaceID {
		return "", fmt.Errorf("recovered run %s workspace disagrees with agent", run.ID)
	}
	return run.WorkspaceID, nil
}

// pendingStopProjection reports a durable outbox entry this drain owns: a
// confirmed stop (cancelled), or a detached exec its hold confirmed gone, also
// after the loop guard ended it (error). Both have confirmed runtime absence; only the history is pending.
func pendingStopProjection(run orchestrator.RunState) bool {
	if !run.StopJournalPending {
		return false
	}
	return run.Status == "cancelled" || (run.Status == "error" &&
		(run.StopOrigin == orchestrator.DetachedConfirmedGoneOrigin || run.StopOrigin == orchestrator.LoopDetectedOrigin))
}
