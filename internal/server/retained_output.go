package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/work"
)

// flushRetainedOutput projects only capabilities recorded by this controller.
// It includes terminal rows: execution can finish before the journal catches up.
// The source acknowledgement follows synchronous projection, never precedes it.
func (s *Server) flushRetainedOutput(ctx context.Context) error {
	if s.state == nil || s.orchestrator == nil || s.journalWriter == nil || s.db == nil {
		return nil
	}
	if !s.retainedOutputMu.TryLock() {
		return nil
	}
	defer s.retainedOutputMu.Unlock()
	server := ctx // ends with the server, not with this pass
	ctx, cancel := context.WithTimeout(ctx, retainedSweepTimeout)
	defer cancel()
	states, err := s.state.List(ctx, "agent_runs")
	if err != nil {
		return err
	}
	parked, err := s.parkedChatRuns(ctx)
	if err != nil {
		return err
	}
	if s.lostCaptures == nil {
		s.lostCaptures = map[string]time.Time{}
	}
	keys := make([]string, 0, len(states))
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for key, raw := range states {
		var run orchestrator.RunState
		if json.Unmarshal(raw, &run) != nil || run.ID != key || run.Output == nil || run.Output.Version != 2 || run.Output.Collected || (run.Output.Unprojected != "" && !parked[key]) {
			continue
		}
		if run.Output.Acknowledged && (run.Status == "running" || !run.LastActivity.Before(cutoff)) {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	start := sort.Search(len(keys), func(i int) bool { return keys[i] > s.retainedOutputCursor })
	for id := range s.lostCaptures {
		if !parked[id] {
			delete(s.lostCaptures, id)
		}
	}
	s.heldChats = nil
	defer func() {
		if text := s.chatHeld.changed(errors.Join(s.heldChats...)); text != "" && s.logger != nil {
			s.logger.Warn("chats without a captured reply keep their agents", "reason", text)
		}
	}()
	var failures []error
	var unfinished []orchestrator.RunState
	for offset := 0; offset < len(keys) && offset < 100 && ctx.Err() == nil; offset++ {
		key := keys[(start+offset)%len(keys)]
		s.retainedOutputCursor = key
		var run orchestrator.RunState
		if json.Unmarshal(states[key], &run) != nil || run.ID != key || run.Output == nil || run.Output.Version != 2 {
			continue
		}
		if run.Output.Collected {
			continue
		}
		if run.Status != "running" && run.LastActivity.Before(time.Now().Add(-7*24*time.Hour)) {
			collected, err := s.orchestrator.CollectRetainedRun(ctx, run, time.Now().Add(-7*24*time.Hour))
			if err != nil {
				failures = append(failures, err)
				continue
			}
			if collected {
				continue
			}
		}
		if parked[key] {
			if _, err := s.settleLostCapture(ctx, run, false, false); err != nil {
				failures = append(failures, fmt.Errorf("retained run %s: %w", key, err))
				continue
			}
			if raw, err := s.state.Get(ctx, "agent_runs", key); err != nil || json.Unmarshal(raw, &run) != nil || run.Output == nil {
				continue
			}
		}
		if run.Output.Unprojected != "" {
			continue
		}
		more, err := s.projectRetainedRun(server, run, retainedRunSlice)
		if more {
			unfinished = append(unfinished, run)
		}
		var refusal *retainedOwnershipRefusal
		if errors.As(err, &refusal) {
			// Retrying cannot change unverifiable ownership. Settle the ended
			// run without its output instead of reporting it RUNNING forever.
			if settleErr := s.settleUnprojectableRetainedRun(ctx, run, refusal); settleErr != nil {
				err = fmt.Errorf("%s; settlement pending: %w", refusal.message, settleErr)
			} else {
				err = nil
				if s.logger != nil {
					s.logger.Warn("retained run settled without projecting output", "run_id", run.ID, "reason", refusal.reason)
				}
			}
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("retained run %s: %w", key, err))
		}
	}
	// Every run had its turn. What is left of the pass goes to the long ones.
	deadline, _ := ctx.Deadline()
	for i, run := range unfinished {
		left := time.Until(deadline) / time.Duration(len(unfinished)-i)
		if left < retainedRunSlice || ctx.Err() != nil {
			break
		}
		lines, cancel := context.WithTimeout(server, retainedRunTimeout)
		if err := s.projectRetainedLines(lines, run, time.Now().Add(left)); err != nil && !errors.Is(err, errRetainedSlice) {
			failures = append(failures, fmt.Errorf("retained run %s: %w", run.ID, err))
		}
		cancel()
	}
	return errors.Join(failures...)
}

// retainedOwnershipRefusal is a permanent fail-closed verdict: the recorded
// ownership of a retained run cannot be verified against the agent, the work
// ledger or the journal of its trace. No retry can make the output safe to
// project, so the flush settles the ended run instead.
type retainedOwnershipRefusal struct {
	reason  string
	message string
}

func (e *retainedOwnershipRefusal) Error() string { return e.message }

const retainedConflictReason = "conflicting_journal_ownership"

func refuseRetainedOwnership(reason, message string) error {
	return &retainedOwnershipRefusal{reason: reason, message: message}
}

// settleUnprojectableRetainedRun never writes output, a work row, or anything
// under an owner other than the one the run state, the agent row and the run's
// own journal start all agree on. Only a journal-ownership conflict can have
// such an agreed owner: the other refusals mean the run state itself is not
// trusted to name one, so they settle the run state alone.
func (s *Server) settleUnprojectableRetainedRun(ctx context.Context, run orchestrator.RunState, refusal *retainedOwnershipRefusal) error {
	var record func(runoutput.Snapshot) error
	if refusal.reason == retainedConflictReason {
		record = func(snapshot runoutput.Snapshot) error { return s.recordRetainedOwnershipConflict(ctx, run, snapshot) }
	}
	return s.orchestrator.SettleRetainedRunUnprojected(ctx, run, refusal.reason, record)
}

// recordRetainedOwnershipConflict ends the run row GET /agents/{id}/runs shows
// for the run's verified owner: a run.started under exactly that workspace and
// agent with no terminal. It carries a fixed reason and no exit code or
// output; the source's completion time only dates it, exactly as an ordinary
// retained terminal would be. Rows of other owners in the trace stay untouched, and a
// work-owned run keeps its outcome with the work ledger.
func (s *Server) recordRetainedOwnershipConflict(ctx context.Context, run orchestrator.RunState, snapshot runoutput.Snapshot) error {
	var workspace string
	if err := s.db.QueryRowContext(ctx, `SELECT workspace_id FROM agents WHERE id=?`, run.AgentID).Scan(&workspace); err != nil {
		return err
	}
	if run.WorkspaceID == "" || workspace != run.WorkspaceID {
		return errors.New("retained run ownership disagrees with agent")
	}
	if _, owned, err := work.NewStore(s.db).RunProjection(ctx, run.ID); err != nil || owned {
		return err
	}
	var ts string
	var settled bool
	err := s.db.QueryRowContext(ctx, `SELECT ts, EXISTS(SELECT 1 FROM journal_entries t WHERE t.workspace_id=? AND t.agent_id=? AND t.trace_id=?
 AND t.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop'))
 FROM journal_entries WHERE workspace_id=? AND agent_id=? AND trace_id=? AND entry_type='run.started' ORDER BY ts LIMIT 1`,
		run.WorkspaceID, run.AgentID, run.ID, run.WorkspaceID, run.AgentID, run.ID).Scan(&ts, &settled)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && settled) {
		// No visible run row of this owner, or it already ended.
		return nil
	}
	if err != nil {
		return err
	}
	started, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return err
	}
	eventTime, err := journal.RunTerminalEventTime(started, snapshot.Result.CompletedAt)
	if err != nil {
		return err
	}
	short := run.ID
	if len(short) > 8 {
		short = short[:8]
	}
	id := "retained-ownership-conflict:" + run.ID
	_, _, err = s.journalWriter.EmitReplaySync(ctx, journal.Entry{
		ID: id, WorkspaceID: run.WorkspaceID, AgentID: run.AgentID, TS: eventTime,
		Type: journal.EntryRunFailed, Severity: journal.SeverityError, ActorType: journal.ActorSystem,
		Summary: fmt.Sprintf("run %s failed", short), TraceID: run.ID, SpanID: id,
		Payload: map[string]any{
			"error_message": "retained run output withheld: its trace has conflicting journal ownership",
			"metadata":      map[string]any{"retained_settlement": retainedConflictReason},
		},
	})
	return err
}

// checkRetainedOwnership returns the verified workspace of run.
func (s *Server) checkRetainedOwnership(ctx context.Context, run orchestrator.RunState) (string, error) {
	if run.WorkspaceID == "" || run.AgentID == "" || run.StartedAt.IsZero() {
		return "", refuseRetainedOwnership("lacks_original_ownership", "retained run lacks original ownership")
	}
	var workspace string
	if err := s.db.QueryRowContext(ctx, `SELECT workspace_id FROM agents WHERE id=?`, run.AgentID).Scan(&workspace); err != nil && !errors.Is(err, sql.ErrNoRows) {
		// A failed lookup is not a verdict; only a missing or other agent is.
		return "", err
	} else if err != nil || workspace != run.WorkspaceID {
		return "", refuseRetainedOwnership("ownership_disagrees_with_agent", "retained run ownership disagrees with agent")
	}
	var conflict bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM journal_entries WHERE trace_id=? AND (workspace_id<>? OR COALESCE(agent_id,'')<>?) AND entry_type IN ('run.started','run.completed','run.failed','run.cancelled','run.timeout'))`, run.ID, workspace, run.AgentID).Scan(&conflict); err != nil {
		return "", err
	}
	if conflict {
		return "", refuseRetainedOwnership(retainedConflictReason, "retained run has conflicting journal ownership")
	}
	if projection, owned, err := work.NewStore(s.db).RunProjection(ctx, run.ID); err != nil {
		return "", err
	} else if owned && (projection.WorkspaceID != workspace || projection.AgentID != run.AgentID || (projection.CrewID != "" && projection.CrewID != run.CrewID)) {
		return "", refuseRetainedOwnership("work_scope_differs", "retained work scope differs")
	}
	return workspace, nil
}

func (s *Server) projectRetainedOutput(ctx context.Context, run orchestrator.RunState) error {
	return s.projectRetainedLines(ctx, run, time.Time{})
}

// errRetainedSlice says that the lines of a run need another pass.
var errRetainedSlice = errors.New("retained output needs another pass")

// projectRetainedRun gives the lines of one run a slice of the pass. When they
// need more, the end of the run is settled at once and the next passes go on
// with the lines: every batch is acknowledged, so none is written twice. more
// says that lines are left.
func (s *Server) projectRetainedRun(ctx context.Context, run orchestrator.RunState, slice time.Duration) (more bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, retainedRunTimeout)
	defer cancel()
	err = s.projectRetainedLines(ctx, run, time.Now().Add(slice))
	if !errors.Is(err, errRetainedSlice) {
		return false, err
	}
	if run.Status != "running" || s.orchestrator.RunLocallyOwned(run.ID) {
		return true, nil
	}
	snapshot, err := s.orchestrator.ReadRetainedRunResult(ctx, run)
	if err != nil || !snapshot.Complete {
		return true, err
	}
	if err := s.settleRetainedEnd(ctx, run, snapshot, true); err != nil {
		return true, err
	}
	if s.logger != nil {
		s.logger.Info("the end of a run with a long output is settled; its output is still being added to the history", "run_id", run.ID)
	}
	return true, nil
}

// projectRetainedLines stops with errRetainedSlice once until has passed. It
// records at least one batch.
func (s *Server) projectRetainedLines(ctx context.Context, run orchestrator.RunState, until time.Time) error {
	workspace, err := s.checkRetainedOwnership(ctx, run)
	if err != nil {
		return err
	}
	recorded := false
	snapshot, err := s.orchestrator.ReplayRetainedRunBatches(ctx, run, retainedBatch, func(lines []runoutput.Line) error {
		if recorded && !until.IsZero() && !time.Now().Before(until) {
			return errRetainedSlice
		}
		recorded = true
		entries := make([]journal.Entry, len(lines))
		for i, line := range lines {
			id := fmt.Sprintf("retained:%s:%d:%d", run.ID, line.Sequence, line.Index)
			entry := journal.Entry{
				ID: id, WorkspaceID: workspace, CrewID: run.CrewID, AgentID: run.AgentID, MissionID: run.MissionID,
				TS: run.StartedAt, Type: journal.EntryExecOutputChunk, Severity: journal.SeverityInfo,
				ActorType: journal.ActorSidecar, ActorID: run.AgentID, Summary: "retained execution output",
				TraceID: run.ID, SpanID: id,
				Payload: map[string]any{"output": string(line.Data), "stream": line.Stream, "sequence": line.Sequence, "index": line.Index, "retained": true},
				Refs:    map[string]any{"chat_id": run.ChatID},
			}
			entries[i] = entry
		}
		return s.journalWriter.EmitReplayBatchSync(ctx, entries)
	}, func(snapshot runoutput.Snapshot) error { return s.completeRetainedOutput(ctx, run, snapshot) })
	if err == nil && snapshot.Complete {
		return s.orchestrator.MarkRetainedOutputProjected(ctx, run)
	}
	return err
}

// A zero exit without the CLI's final event proves neither a successful
// reply nor the end of any helpers. Only a parked host chat may close as
// failed here, and only after the entire recorded container, or the start
// of it that the run belonged to, is gone.
func (s *Server) missingReplyRuntimeGone(ctx context.Context, run orchestrator.RunState, store *work.Store) (bool, error) {
	if s.container == nil || run.ContainerID == "" || run.ExecID == "" {
		return false, nil
	}
	attempt, host, err := store.HostChatAttempt(ctx, run.ID)
	if err != nil || !host || !attempt.Ended || attempt.State != work.StateNeedsReconciliation {
		return false, err
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return orchestrator.RunRuntimeEnded(probe, s.container, run)
}

// endedAtLimit reports whether the capture ended no sooner than the time limit
// of its run.
func endedAtLimit(run orchestrator.RunState, snapshot runoutput.Snapshot) bool {
	at, err := time.Parse(time.RFC3339Nano, snapshot.Result.CompletedAt)
	return err == nil && !run.StartedAt.IsZero() && !run.Output.Deadline.IsZero() && run.Output.Deadline.After(run.StartedAt) && !at.Before(run.Output.Deadline.Truncate(time.Millisecond))
}

func (s *Server) completeRetainedOutput(ctx context.Context, run orchestrator.RunState, snapshot runoutput.Snapshot) error {
	return s.settleRetainedEnd(ctx, run, snapshot, false)
}

// outputFollowsKey marks the recorded end of a run whose lines reached the
// journal only after it.
const outputFollowsKey = "output_recorded_after_end"

// settleRetainedEnd records the end of a run, its reply and its outcome, once.
// outputFollows says that its lines are not all in the journal yet.
func (s *Server) settleRetainedEnd(ctx context.Context, run orchestrator.RunState, snapshot runoutput.Snapshot, outputFollows bool) error {
	if err := snapshot.Validate(); err != nil || !snapshot.Complete {
		return errors.New("retained completion lacks terminal evidence")
	}
	if s.orchestrator.RunLocallyOwned(run.ID) {
		return orchestrator.ErrHostCaptureUnconfirmed
	}
	code := snapshot.Result.ExitCode
	chatID, err := s.retainedChatTurn(ctx, run.ID)
	if err != nil {
		return err
	}
	analysis, reply, err := s.readRetainedRun(ctx, run, chatID != "")
	if err != nil {
		return err
	}
	if chatID != "" && snapshot.Result.Reason == "exited" && code == 137 && !analysis.TerminalObserved && analysis.ErrorMessage == "" {
		// Killed together with its container. That is no result of the agent.
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		ended, err := orchestrator.RunRuntimeEnded(probe, s.container, run)
		cancel()
		if err != nil {
			return fmt.Errorf("%w: %w", orchestrator.ErrHostCaptureUnconfirmed, err)
		}
		if ended {
			analysis.ErrorMessage = unknownResultChatMessage
		}
	}
	if outputFollows {
		analysis.Metadata[outputFollowsKey] = true
	}
	success := snapshot.Result.Reason == "exited" && code == 0 && !analysis.Failed && !analysis.Unknown
	// An end during a stop is that stop's. A stop that failed ended nothing.
	stopped := chatID != "" && !success && run.StopUnderWay()
	// Likewise one of a run that was cancelled. Work tells its own outcome.
	forced := !success && (code == 143 || code == 137 || snapshot.Result.Reason == "execution_cancelled")
	cancelled := forced && run.Cancelled()
	if !success && !stopped && !cancelled {
		reply.limit = chatbridge.OutputEndMessage(snapshot.Result.Reason)
		if forced && snapshot.Result.Reason != orchestrator.RunOutputLimit && endedAtLimit(run, snapshot) {
			reply.limit = chatbridge.AgentLimitMessage(run.Output.Deadline.Sub(run.StartedAt).Round(time.Second))
		}
	}
	result := work.RunResult{CompletedAt: snapshot.Result.CompletedAt, ExitCode: &code, Metadata: analysis.Metadata}
	status := "FAILED"
	if success {
		status = "COMPLETED"
	} else {
		message := fmt.Sprintf("retained execution ended: %s (exit %d)", snapshot.Result.Reason, code)
		if analysis.ErrorMessage != "" {
			message = analysis.ErrorMessage
		}
		if reply.limit != "" {
			message = reply.limit
		}
		if stopped {
			message = work.ReasonAgentStopped
		}
		if cancelled {
			message = "The run was cancelled."
		}
		result.ErrorMessage = &message
	}
	store := work.NewStore(s.db)
	p, owned, err := store.RunProjection(ctx, run.ID)
	if err != nil {
		return err
	}
	if owned && (p.WorkspaceID != run.WorkspaceID || p.AgentID != run.AgentID || (p.CrewID != "" && p.CrewID != run.CrewID)) {
		return errors.New("retained work scope differs")
	}
	if cancelled && !owned {
		status = "CANCELLED"
	}
	if analysis.Unknown && !cancelled && (!owned || p.Ready && p.Status == "COMPLETED") {
		return errors.New("retained CLI output lacks a terminal envelope")
	}
	if owned && !p.Ready {
		// The host may refuse the stop that a restart asks for. The helper then
		// records a forced end without a receipt once the agent has ended. A
		// chat takes the proof that an interrupted assignment takes.
		endedLeavingNothing := sync.OnceValue(func() bool {
			if chatID == "" || snapshot.Result.Reason == "exited" {
				return false
			}
			ended, _, err := s.orchestrator.RunEndedLeavingNothing(ctx, run)
			return err == nil && ended
		})
		if analysis.Unknown {
			gone, err := s.missingReplyRuntimeGone(ctx, run, store)
			if err != nil {
				return err
			}
			gone = gone || endedLeavingNothing()
			switch {
			case stopped:
				// A stop needs only the end of the agent, which its exit proves.
				// What it left in a live container is said, not waited for.
				run.CommandMayFinish = run.CommandMayFinish || !gone
			case !gone:
				return fmt.Errorf("%w: retained CLI output lacks a terminal envelope", orchestrator.ErrHostCaptureUnconfirmed)
			default:
				message := unfinishedReplyChatMessage
				result.ErrorMessage = &message
			}
		}
		// The capture proves the main process ended, not that what it
		// started has. A forced end (cancel, output limit) settles work only
		// once the runtime is gone or a whole-tree stop receipt exists;
		// otherwise a settled chat turn would free its agent and slot while
		// its children still run (#4820 review). Retry on the next sweep.
		if !s.orchestrator.RetainedEndConfirmed(ctx, run, snapshot) {
			if !endedLeavingNothing() {
				return fmt.Errorf("%w: forced process end lacks whole-runtime absence or a stop receipt", orchestrator.ErrHostCaptureUnconfirmed)
			}
			if !stopped && !cancelled && reply.limit == "" {
				reply.limit = unknownResultChatMessage // the agent may have finished, unheard
				result.ErrorMessage = &reply.limit
			}
		}
		// The reply comes first: settling frees the chat, and a later pass
		// would no longer know that the reply is missing.
		if chatID != "" {
			if err := s.saveRetainedChatReply(ctx, chatID, run, retainedReplyMessage(run, snapshot, analysis, reply, success, stopped), analysis.Withheld); err != nil {
				return fmt.Errorf("save recovered chat reply: %w", err)
			}
		}
		var err error
		if stopped {
			_, err = store.RecoverStoppedChat(ctx, run.ID, result)
		} else {
			_, err = store.RecoverRetainedResult(ctx, run.ID, result, success)
		}
		if err != nil {
			return err
		}
		p, _, err = store.RunProjection(ctx, run.ID)
		if err != nil {
			return err
		}
		if !p.Ready {
			return errors.New("retained work outcome awaits its settlement owner")
		}
	}
	if owned {
		if p.WorkspaceID != run.WorkspaceID || p.AgentID != run.AgentID || (p.CrewID != "" && p.CrewID != run.CrewID) {
			return errors.New("retained work scope differs")
		}
		status, result = p.Status, p.Result
	}
	terminalID := "run-terminal:" + run.ID
	if owned {
		terminalID = "work-terminal:" + run.ID
	}
	if owned && p.Result.CompletedAt != snapshot.Result.CompletedAt {
		// A staged result that asserts a different time is a different
		// capture. One that asserts none (assignment staging before it carried
		// the captured time) is accepted only once the live projector has
		// already fixed the terminal identity from that same staged result:
		// then recovery only acknowledges, and the receipt below still checks
		// its kind and exit. Without a receipt the two writers would date the
		// terminal differently, so recovery keeps waiting.
		if p.Result.CompletedAt != "" || p.Result.ExitCode == nil || *p.Result.ExitCode != snapshot.Result.ExitCode {
			return errors.New("retained completion timestamp differs from staged result")
		}
		if _, exists, err := s.journalWriter.ReplayTerminal(ctx, terminalID, run.WorkspaceID, run.AgentID, run.ID, result.ExitCode); err != nil {
			return err
		} else if !exists {
			return errors.New("retained completion timestamp differs from staged result")
		}
	}
	kind := journal.EntryRunFailed
	if status == "COMPLETED" {
		kind = journal.EntryRunCompleted
	}
	if status == "CANCELLED" {
		kind = journal.EntryRunCancelled
	}
	if status == "TIMEOUT" {
		kind = journal.EntryRunTimeout
	}
	if prior, exists, err := s.journalWriter.ReplayTerminal(ctx, terminalID, run.WorkspaceID, run.AgentID, run.ID, result.ExitCode); err != nil {
		return err
	} else if exists {
		if prior != kind {
			return errors.New("retained result conflicts with durable terminal receipt")
		}
		if owned {
			if err := store.MarkRunProjected(ctx, run.ID, status); err != nil {
				return err
			}
		}
		return s.orchestrator.AcknowledgeRetainedRunResult(ctx, run, snapshot, status)
	}
	var existing, existingPayload string
	err = s.db.QueryRowContext(ctx, `SELECT entry_type,payload FROM journal_entries WHERE workspace_id=? AND trace_id=? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout') LIMIT 1`, run.WorkspaceID, run.ID).Scan(&existing, &existingPayload)
	if err == nil {
		var prior struct {
			ExitCode *int `json:"exit_code"`
		}
		if err := json.Unmarshal([]byte(existingPayload), &prior); err != nil {
			return err
		}
		if (prior.ExitCode == nil) != (result.ExitCode == nil) || (prior.ExitCode != nil && *prior.ExitCode != *result.ExitCode) {
			return errors.New("retained result conflicts with terminal journal exit")
		}
		if existing != string(kind) {
			return errors.New("retained result conflicts with terminal journal")
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		started := run.StartedAt
		var ts string
		if lookupErr := s.db.QueryRowContext(ctx, `SELECT ts FROM journal_entries WHERE workspace_id=? AND agent_id=? AND trace_id=? AND entry_type='run.started' LIMIT 1`, run.WorkspaceID, run.AgentID, run.ID).Scan(&ts); lookupErr == nil {
			started, err = time.Parse(time.RFC3339Nano, ts)
			if err != nil {
				return err
			}
		} else if !errors.Is(lookupErr, sql.ErrNoRows) {
			return lookupErr
		}
		eventTime, err := journal.RunTerminalEventTime(started, snapshot.Result.CompletedAt)
		if err != nil {
			return err
		}
		entry := journal.RunTerminalReplay(run.ID, run.WorkspaceID, run.AgentID, eventTime, kind, owned, result.ExitCode, result.ErrorMessage, result.Metadata)
		_, inserted, err := s.journalWriter.EmitReplaySync(ctx, entry)
		if err != nil {
			return err
		}
		if inserted && owned {
			s.announceRetainedChatReply(ctx, run.ID)
		}
	} else {
		return err
	}
	if owned {
		if err := store.MarkRunProjected(ctx, run.ID, status); err != nil {
			return err
		}
	}
	return s.orchestrator.AcknowledgeRetainedRunResult(ctx, run, snapshot, status)
}
