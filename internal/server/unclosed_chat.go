package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
)

// A chat turn is closed in the work ledger only after its run has ended and its
// reply is saved. When the server dies in between, or that last write fails,
// the chat refuses every message although nothing works for it any more. This
// file closes such turns.

// unclosedTurn is a host chat turn the ledger still holds open.
type unclosedTurn struct {
	runID, chatID, workspaceID, agentID, agentSlug, crewID, crewSlug string
	startedAt                                                        time.Time
	ended                                                            bool // the attempt is over, only its outcome is missing
}

const unclosedTurnSQL = `SELECT a.run_id, COALESCE(w.session_id,''), w.workspace_id, w.agent_id, COALESCE(ag.slug,''), COALESCE(w.crew_id,''), COALESCE(c.slug,''), a.started_at, a.ended_at IS NOT NULL
 FROM work_attempts a JOIN work_items w ON w.id=a.work_id AND w.generation=a.generation
 LEFT JOIN agents ag ON ag.id=w.agent_id LEFT JOIN crews c ON c.id=w.crew_id
 WHERE w.source='chat' AND w.domain_kind='` + work.DomainHostChatTurn + `' AND w.state IN ('starting','running','needs_reconciliation')
 AND a.runtime_phase<>'planned' AND a.run_status='' AND a.runtime_end_confirmed_at IS NULL`

// unclosedTurns lists the open turns, or only that of runID when it is given.
func (s *Server) unclosedTurns(ctx context.Context, runID string) ([]unclosedTurn, error) {
	rows, err := s.db.QueryContext(ctx, unclosedTurnSQL+` AND (?='' OR a.run_id=?) ORDER BY a.started_at, a.run_id`, runID, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var turns []unclosedTurn
	for rows.Next() {
		var t unclosedTurn
		var started string
		if err := rows.Scan(&t.runID, &t.chatID, &t.workspaceID, &t.agentID, &t.agentSlug, &t.crewID, &t.crewSlug, &started, &t.ended); err != nil {
			return nil, err
		}
		t.startedAt, _ = time.Parse(time.RFC3339Nano, started)
		turns = append(turns, t)
	}
	return turns, rows.Err()
}

// inheritOpenChats remembers the turns an earlier server process left open. The
// caller holds the writer lease and has not admitted any work yet, so nobody is
// left who could still finish them.
func (s *Server) inheritOpenChats(ctx context.Context) error {
	if s.db == nil {
		return nil
	}
	turns, err := s.unclosedTurns(ctx, "")
	for _, t := range turns {
		s.inheritedChats.Store(t.runID, true)
	}
	return err
}

// nobodyFinishes reports whether no process is left that could still close the
// turn. That the run has ended does not say so: its reply is saved and its
// outcome written afterwards, without a lease, and only the chat's run slot is
// held until then.
func (s *Server) nobodyFinishes(runID, chatID string, ended bool) bool {
	if s.orchestrator == nil || s.orchestrator.RunInHand(runID) || s.wsHub != nil && s.wsHub.ChatTurnActive(chatID) {
		return false
	}
	_, inherited := s.inheritedChats.Load(runID)
	return ended || inherited
}

// turnEnd says how closeUnclosedTurn left a turn.
type turnEnd int

const (
	turnStillOpen turnEnd = iota
	turnEnded             // the run had ended by itself
	turnStopped           // the run had been stopped
	turnStoppedCommandMayFinish
)

// closeUnclosedTurns closes what nobody else is going to close. The caller
// projects the recorded ends (flushRecoveredStops).
func (s *Server) closeUnclosedTurns(ctx context.Context) error {
	if s.db == nil || s.state == nil || s.orchestrator == nil {
		return nil
	}
	turns, err := s.unclosedTurns(ctx, "")
	failures := []error{err}
	for _, t := range turns {
		if ctx.Err() != nil {
			break
		}
		if _, err := s.closeUnclosedTurn(ctx, t); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// closeUnclosedTurn closes the turn of a run whose record proves that its agent
// has ended. Any other record is only made fit for recovery and for a Stop,
// which both have to prove that end first.
func (s *Server) closeUnclosedTurn(ctx context.Context, t unclosedTurn) (turnEnd, error) {
	if !s.nobodyFinishes(t.runID, t.chatID, t.ended) {
		return turnStillOpen, nil
	}
	run, err := s.unclosedRecord(ctx, t)
	if err != nil {
		return turnStillOpen, err
	}
	if run.Output != nil {
		return turnStillOpen, nil // its capture settles it, with its own time and result
	}
	end := turnEnded
	switch run.Status {
	case "completed":
		if _, finished := s.savedReply(ctx, t.chatID, t.runID); finished {
			settled, err := work.NewStore(s.db).SettleFinishedHostChat(ctx, t.runID)
			if err != nil || !settled {
				return turnStillOpen, err
			}
			s.publishTurnEnd(t.chatID)
			return turnEnded, nil
		}
	case "cancelled":
		end = turnStopped
	case "running":
		if _, inherited := s.inheritedChats.Load(t.runID); !inherited {
			// This process lost the run. Nothing looks for it as long as its
			// record says that somebody works on it.
			return turnStillOpen, s.orchestrator.RecordLostRun(ctx, run)
		}
		return turnStillOpen, nil
	default:
		return turnStillOpen, nil
	}
	if run.StopJournalPending {
		return turnStillOpen, nil // its recorded stop settles it
	}
	recorded, changed, err := s.orchestrator.RecordUnclosedEnd(ctx, run)
	if err != nil || !changed {
		return turnStillOpen, err
	}
	// The projection settles the turn as well, but only of a run whose start
	// the history knows.
	if _, err := work.NewStore(s.db).SettleInterruptedHostChat(ctx, t.runID); err != nil {
		return turnStillOpen, err
	}
	s.publishTurnEnd(t.chatID)
	if end == turnStopped && recorded.CommandMayFinish {
		end = turnStoppedCommandMayFinish
	}
	return end, nil
}

func (s *Server) publishTurnEnd(chatID string) {
	if s.wsHub != nil {
		s.wsHub.PublishRunState(chatID)
	}
}

// savedReply looks for what the chat already shows of runID: any word about it,
// and whether that is the whole reply. A word that recovery itself saved does not
// count as shown: whoever saved it also tells the open pages about it.
func (s *Server) savedReply(ctx context.Context, chatID, runID string) (shown, finished bool) {
	if s.convStore == nil {
		return false, false
	}
	tail, err := s.convStore.ReadTail(ctx, chatID, 200)
	if err != nil {
		return false, false
	}
	for _, m := range tail {
		if m.RunID != runID || m.Role == conversation.RoleUser || m.Metadata != nil && isInterrupted(m.Metadata) {
			continue
		}
		failed := len(m.Parts) > 0 && m.Parts[len(m.Parts)-1].Type == "error"
		shown = shown || m.ID != "msg_recovery_"+runID
		finished = finished || m.Role == conversation.RoleAssistant && !failed
	}
	return shown, finished
}

// unclosedRecord reads the runtime record of t. One that is missing, cannot be
// read or does not say where the agent ran is completed from the ledger and the
// crew's container: without a place nobody could ever prove the agent gone.
func (s *Server) unclosedRecord(ctx context.Context, t unclosedTurn) (orchestrator.RunState, error) {
	raw, err := s.state.Get(ctx, "agent_runs", t.runID)
	if err != nil {
		return orchestrator.RunState{}, err
	}
	var run orchestrator.RunState
	if len(raw) == 0 || json.Unmarshal(raw, &run) != nil || run.ID != t.runID {
		run = orchestrator.RunState{ID: t.runID, Status: "error"}
	} else if run.ContainerID != "" && run.AgentSlug != "" && run.ChatID != "" && run.AgentID != "" && !run.StartedAt.IsZero() ||
		run.Status != "running" && run.Status != "error" || run.StopJournalPending || run.StopOrigin != "" {
		return run, nil
	}
	fill := func(field *string, value string) {
		if *field == "" {
			*field = value
		}
	}
	fill(&run.WorkspaceID, t.workspaceID)
	fill(&run.AgentID, t.agentID)
	fill(&run.AgentSlug, t.agentSlug)
	fill(&run.CrewID, t.crewID)
	fill(&run.ChatID, t.chatID)
	if run.StartedAt.IsZero() {
		run.StartedAt = t.startedAt
	}
	if run.ContainerID == "" {
		if run.ContainerID, err = s.crewContainer(ctx, t); err != nil {
			return run, err
		}
	}
	data, err := json.Marshal(run)
	if err != nil {
		return run, err
	}
	atomic, ok := s.state.(provider.AtomicStateProvider)
	if !ok {
		return run, errors.New("state provider cannot atomically complete a runtime record")
	}
	changed := false
	err = atomic.Update(ctx, "agent_runs", t.runID, func(current []byte) ([]byte, error) {
		if changed = bytes.Equal(current, raw); !changed {
			return current, nil
		}
		return data, nil
	})
	if err == nil && !changed {
		err = errors.New("the runtime record changed while it was completed")
	}
	if err == nil && s.logger != nil {
		s.logger.Warn("completed the runtime record of an open chat turn", "run_id", t.runID, "chat_id", t.chatID, "had_record", len(raw) > 0)
	}
	return run, err
}

// crewContainer names the container the turn ran in. A crew has one at a time,
// so an agent that is not in it is gone with the earlier one.
func (s *Server) crewContainer(ctx context.Context, t unclosedTurn) (string, error) {
	lookup, ok := s.container.(provider.CrewContainerLookup)
	if !ok || t.crewID == "" || t.crewSlug == "" {
		return "", errors.New("the container of an open chat turn is not known")
	}
	id, _, err := lookup.FindCrewContainer(ctx, t.crewID, t.crewSlug)
	if err == nil && id == "" {
		id = s.container.CrewContainerName(t.crewID, t.crewSlug) // gone; an inspection by name confirms it
	}
	return id, err
}

// endUnclosedTurn is closeUnclosedTurn for a Stop of runID.
func (s *Server) endUnclosedTurn(ctx context.Context, runID string) turnEnd {
	if s.state == nil {
		return turnStillOpen
	}
	turns, err := s.unclosedTurns(ctx, runID)
	end := turnStillOpen
	if err == nil && len(turns) == 1 {
		end, err = s.closeUnclosedTurn(ctx, turns[0])
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) && s.logger != nil {
		s.logger.Warn("close an open chat turn", "run_id", runID, "error", err)
	}
	return end
}
