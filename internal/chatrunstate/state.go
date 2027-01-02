// Package chatrunstate derives the server-confirmed state of a chat's latest
// agent run (chat recovery, PRD 6.0 O5).
//
// The chat UI must not guess whether an agent is still working, was stopped or
// was cut off by a restart: every sentence it shows about a run needs a server
// signal. This package turns the evidence the server already keeps (a live
// session stream, the transcript tail and the run journal) into one small,
// runtime-independent answer. Claude Code, Codex and OpenCode runs all end in
// the same transcript and journal shapes, so nothing here depends on the
// adapter that produced the run.
package chatrunstate

import (
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
)

// Status is the run state of a chat as the server confirms it.
type Status string

const (
	// Running: a run on this chat is in flight on this server.
	Running Status = "running"
	// Completed: the latest run reached a terminal outcome other than a stop
	// or an interruption (including a failure the transcript already explains).
	Completed Status = "completed"
	// Stopped: someone explicitly stopped the latest run.
	Stopped Status = "stopped"
	// Interrupted: the latest run ended without finishing because the server
	// restarted or the host recovered it.
	Interrupted Status = "interrupted"
	// Idle: no run has happened, or nothing tells which one did.
	Idle Status = "idle"
)

// State is the wire shape shared by the history response, the restricted
// history response and the WebSocket run_state frame.
type State struct {
	Status Status `json:"status"`
	// RunID is the run the status describes, when the server knows it.
	RunID string `json:"run_id,omitempty"`
	// Revision is the transcript revision the state was derived at
	// (conversation.Store.ReadTranscriptRevision).
	Revision int64 `json:"revision"`
	// LastMessageID is the id of the newest persisted message.
	LastMessageID string `json:"last_message_id,omitempty"`
	// PartialSaved is true only when the stopped or interrupted run's partial
	// assistant output is confirmed persisted in the transcript.
	PartialSaved bool `json:"partial_saved"`
	// InterruptCause says why a stopped or interrupted run ended (Chat v5
	// V11): server_restart, runtime_lost, timeout, container_stopped or
	// stopped_by_person. Empty when the status is neither or the server does
	// not know.
	InterruptCause Cause `json:"interrupt_cause,omitempty"`
	// InterruptedAt is when that happened (RFC3339, UTC), when known.
	InterruptedAt string `json:"interrupted_at,omitempty"`
	// StoppedBy is the user id of the person who stopped the run
	// (interrupt_cause stopped_by_person). Only the person who sent a run's
	// message can stop it (the hub keys cancels by user and chat), so this is
	// that message's author.
	StoppedBy string `json:"stopped_by,omitempty"`
	// HeldReason is set while the work ledger still holds the chat's turn
	// although no run streams on this server: "needs_reconciliation" when the
	// server lost track of the run (a restart while its runtime may still
	// exist). Status is then running, because the turn still occupies the
	// chat and its agent; it is never reported as finished.
	HeldReason string `json:"held_reason,omitempty"`
	// WorkID is the work item that holds a turn no run streams for, so a reader
	// can run `crewship work get <work_id>`.
	WorkID string `json:"work_id,omitempty"`
	// StopState is what became of a stop that did not simply end the run:
	// StopRefused, StopUnsupported or StopUnconfirmed while the turn is held, or
	// StopCommandMayFinish once the run is stopped. Empty for a held turn
	// means that this server knows of no stop.
	StopState string `json:"stop_state,omitempty"`
	// SurvivedRestart is set while the agent of a run that an earlier server
	// started is found at work, and says what becomes of its reply:
	// SurvivedReplyUnknown or SurvivedReplyLost. Empty means that nobody knows
	// whether it works, or that StopState says more.
	SurvivedRestart string `json:"survived_restart,omitempty"`
}

// SurvivedRestart values.
const (
	// SurvivedReplyUnknown: the run began with its output collected apart from
	// the server. Nobody knows whether the collector is still there.
	SurvivedReplyUnknown = "reply_unknown"
	SurvivedReplyLost    = "reply_lost" // only the earlier server could read it
)

// StopState values.
const (
	StopRefused          = "refused"
	StopUnsupported      = "unsupported"
	StopUnconfirmed      = "unconfirmed"
	StopCommandMayFinish = "command_may_finish"
)

// HeldNeedsReconciliation is the HeldReason of a turn whose work item waits
// for reconciliation.
const HeldNeedsReconciliation = "needs_reconciliation"

// Held is a chat turn the work ledger still holds.
type Held struct {
	// WorkID is the holding work item; empty means nothing holds the chat.
	WorkID string
	// RunID is the run of its current attempt, when known.
	RunID string
	// Reason is the HeldReason to report; empty for a turn not parked yet.
	Reason string
	// StopState is the outcome of the last stop of RunID, when known.
	StopState string
}

// Cause is why a run ended without finishing.
type Cause string

const (
	CauseServerRestart    Cause = "server_restart"
	CauseRuntimeLost      Cause = "runtime_lost"
	CauseTimeout          Cause = "timeout"
	CauseContainerStopped Cause = "container_stopped"
	CauseStoppedByPerson  Cause = "stopped_by_person"
)

// Outcome is a run's terminal journal entry, reduced to what Derive needs.
type Outcome struct {
	// Kind is the journal entry type ("run.completed", "run.cancelled",
	// "run.failed", "run.timeout") or "" when the run has no terminal entry.
	Kind string
	// Reason is the terminal entry's payload reason ("server_restart", ...).
	Reason string
	// StopOrigin is the terminal entry's metadata.stop_origin ("agent_stop",
	// "recovered_absence", "agent_deleted"), when it names one.
	StopOrigin string
	// CommandMayFinish is the terminal entry's metadata.command_may_finish.
	CommandMayFinish bool
	// At is when the terminal entry was written; zero when unknown.
	At time.Time
	// Known is false when the run could not be found at all.
	Known bool
}

// classify maps a run's terminal outcome to the status it gives the chat and,
// for a stop or interruption, its cause. ok is false for an outcome that is
// neither (completed, failed, or no terminal entry yet).
func classify(out Outcome) (status Status, cause Cause, ok bool) {
	switch {
	case out.Kind == "run.cancelled" && out.Reason == "server_restart":
		return Interrupted, CauseServerRestart, true
	case out.Kind == "run.cancelled" && (out.Reason == "recovered_runtime_absent" || out.StopOrigin == "recovered_absence"):
		// Recovery found the runtime gone: nobody stopped this run.
		return Interrupted, CauseRuntimeLost, true
	case out.Kind == "run.cancelled" && (out.StopOrigin == "agent_stop" || out.StopOrigin == "agent_deleted" || out.Reason == "agent_deleted" || out.Reason == "confirmed_runtime_stop"):
		return Stopped, CauseContainerStopped, true
	case out.Kind == "run.cancelled":
		return Stopped, CauseStoppedByPerson, true
	case out.Kind == "run.timeout":
		return Interrupted, CauseTimeout, true
	}
	return "", "", false
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// setCause records why and when the run ended. A person's stop names the
// author of the message that started the run.
func (st *State) setCause(cause Cause, at time.Time, tail []conversation.Message) {
	st.InterruptCause = cause
	st.InterruptedAt = stamp(at)
	if cause == CauseStoppedByPerson {
		st.StoppedBy = triggerAuthor(tail)
	}
}

func (st *State) setLeftover(out Outcome) {
	if st.Status == Stopped && out.CommandMayFinish {
		st.StopState = StopCommandMayFinish
	}
}

// Inputs is the evidence Derive works from.
type Inputs struct {
	// Active is true while the chat's session stream has a run in flight.
	Active bool
	// ActiveRunID is the in-flight run's id, when known.
	ActiveRunID string
	// Tail is the newest part of the transcript, oldest first.
	Tail []conversation.Message
	// Revision is the transcript revision Tail was read at.
	Revision int64
	// RunOutcome looks up a run's terminal journal entry. Optional.
	RunOutcome func(runID string) Outcome
	// LatestRun finds the newest run started for this chat after the last
	// user message and returns its id and outcome. Optional; used only when
	// the transcript ends with a user message that has no reply.
	LatestRun func() (string, Outcome)
	// HeldTurn reports a turn of this chat the work ledger still holds: one
	// that needs reconciliation, or, without a Reason, one that is open and not
	// parked yet. Optional. Asked only when no run streams here.
	HeldTurn func() Held
}

// RecoveryMessagePrefix is the id prefix of the system turn that boot
// recovery appends to a chat whose reply a server restart cut off
// (internal/server/server_lifecycle.go recoverOrphanedRuns).
const RecoveryMessagePrefix = "msg_recovery_"

// Derive computes the chat's run state.
func Derive(in Inputs) State {
	st := State{Status: Idle, Revision: in.Revision}
	if n := len(in.Tail); n > 0 {
		st.LastMessageID = in.Tail[n-1].ID
	}
	if in.Active {
		st.Status = Running
		st.RunID = in.ActiveRunID
		return st
	}
	if in.HeldTurn != nil {
		// The ledger is the truth about a turn the server lost track of:
		// the transcript may end with anything (an error turn, a stale
		// answer), and reading it would say "finished" while the agent
		// and the chat stay held.
		if held := in.HeldTurn(); held.WorkID != "" {
			st.Status = Running
			st.RunID = held.RunID
			st.WorkID = held.WorkID
			st.HeldReason = held.Reason
			st.StopState = held.StopState
			return st
		}
	}
	if len(in.Tail) == 0 {
		return st
	}
	last := in.Tail[len(in.Tail)-1]
	switch {
	case isRecoveryTurn(last):
		st.Status = Interrupted
		st.RunID = strings.TrimPrefix(last.ID, RecoveryMessagePrefix)
		if st.RunID == last.ID {
			st.RunID = last.RunID
		}
		st.PartialSaved = partialBefore(in.Tail, len(in.Tail)-1)
		cause, at := CauseServerRestart, last.Timestamp
		if in.RunOutcome != nil && st.RunID != "" {
			// The turn only says that host recovery closed the run. The
			// journal knows whether a person had stopped it.
			out := in.RunOutcome(st.RunID)
			if status, c, ok := classify(out); ok && status == Stopped {
				st.Status, cause = status, c
				if !out.At.IsZero() {
					at = out.At
				}
				st.setLeftover(out)
			}
		}
		st.setCause(cause, at, in.Tail)
		return st
	case last.Role == conversation.RoleAssistant:
		st.RunID = last.RunID
		saved := hasOutput(last)
		if metaBool(last.Metadata, "interrupted") {
			// The bridge saves this partial when the run was stopped: by
			// its own person, or by stopping the agent (which the journal
			// names).
			st.Status = Stopped
			st.PartialSaved = saved
			cause, at := CauseStoppedByPerson, last.Timestamp
			if last.RunID != "" && in.RunOutcome != nil {
				if out := in.RunOutcome(last.RunID); out.Kind == "run.cancelled" {
					if _, c, ok := classify(out); ok && c == CauseContainerStopped {
						cause = c
					}
					if !out.At.IsZero() {
						at = out.At
					}
					st.setLeftover(out)
				}
			}
			st.setCause(cause, at, in.Tail)
			return st
		}
		var out Outcome
		if last.RunID != "" && in.RunOutcome != nil {
			out = in.RunOutcome(last.RunID)
		}
		if status, cause, ok := classify(out); ok {
			st.Status = status
			st.PartialSaved = saved
			st.setCause(cause, out.At, in.Tail)
			st.setLeftover(out)
			return st
		}
		st.Status = Completed
		return st
	case last.Role == conversation.RoleUser:
		if last.NativeCraftInstruction || in.LatestRun == nil {
			return st
		}
		runID, out := in.LatestRun()
		if !out.Known {
			return st
		}
		st.RunID = runID
		if out.Kind == "" {
			// Started, not terminal and not streaming here: a runtime that
			// outlived a restart and is still owned by host recovery.
			st.Status = Running
			return st
		}
		if status, cause, ok := classify(out); ok {
			st.Status = status
			st.setCause(cause, out.At, in.Tail)
			st.setLeftover(out)
			return st
		}
		st.Status = Completed
		return st
	default:
		// A system or error turn closes the run it reports on.
		st.Status = Completed
		st.RunID = last.RunID
		return st
	}
}

// triggerAuthor is the author of the newest user message in the tail.
func triggerAuthor(tail []conversation.Message) string {
	for i := len(tail) - 1; i >= 0; i-- {
		if tail[i].Role == conversation.RoleUser {
			return tail[i].AuthorUserID
		}
	}
	return ""
}

func isRecoveryTurn(m conversation.Message) bool {
	if m.Role != conversation.RoleSystem {
		return false
	}
	return strings.HasPrefix(m.ID, RecoveryMessagePrefix) || metaString(m.Metadata, "reason") == "server_restart"
}

// partialBefore reports whether an assistant message with output sits between
// the last user message and index end.
func partialBefore(tail []conversation.Message, end int) bool {
	for i := end - 1; i >= 0; i-- {
		switch tail[i].Role {
		case conversation.RoleUser:
			return false
		case conversation.RoleAssistant:
			if hasOutput(tail[i]) {
				return true
			}
		}
	}
	return false
}

func hasOutput(m conversation.Message) bool {
	return strings.TrimSpace(m.Content) != "" || len(m.Parts) > 0
}

func metaBool(metadata any, key string) bool {
	m, ok := metadata.(map[string]any)
	if !ok {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

func metaString(metadata any, key string) string {
	m, ok := metadata.(map[string]any)
	if !ok {
		return ""
	}
	v, _ := m[key].(string)
	return v
}
