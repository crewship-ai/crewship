package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/work"
)

// Chat recovery (PRD 6.0, B0): the server-side half of O1, O2 and O5.
//
// The history read and the WebSocket run_state frame describe a chat with the
// same three facts: the transcript revision, the newest message id and the
// run state. Both are computed here so they cannot drift apart.

// HistoryUnavailableCode is the stable error code of a history read that
// failed. A client branches on it to show "Couldn't load this conversation"
// instead of an empty chat.
const HistoryUnavailableCode = "chat_history_unavailable"

// runStateTailMessages bounds how much of the transcript the run_state frame
// decodes. The status only depends on the last few turns.
const runStateTailMessages = 8

// chatRunStateFrame is the payload of a run_state frame.
type chatRunStateFrame struct {
	SessionID string `json:"session_id"`
	chatrunstate.State
}

// ChatRunState implements ws.RunStateProvider.
func (s *Server) ChatRunState(ctx context.Context, chatID string, active bool) (any, error) {
	if s.convStore == nil {
		status := chatrunstate.Idle
		if active {
			status = chatrunstate.Running
		}
		return chatRunStateFrame{SessionID: chatID, State: chatrunstate.State{Status: status}}, nil
	}
	tail, revision, err := s.convStore.TranscriptTail(ctx, chatID, runStateTailMessages)
	if err != nil {
		return nil, err
	}
	return chatRunStateFrame{SessionID: chatID, State: s.deriveChatRunState(ctx, chatID, active, tail, revision)}, nil
}

// deriveChatRunState combines the transcript with this server's live stream
// and the run journal.
func (s *Server) deriveChatRunState(ctx context.Context, chatID string, active bool, tail []conversation.Message, revision int64) chatrunstate.State {
	in := chatrunstate.Inputs{Active: active, Tail: tail, Revision: revision}
	if s.db != nil && !active {
		in.HeldTurn = func() chatrunstate.Held {
			hold, err := work.NewStore(s.db).SessionReconciliationHold(ctx, chatID)
			if err != nil {
				return chatrunstate.Held{}
			}
			if hold == nil {
				// A dead server leaves its turn open until the lease expires.
				// It refuses the next message all that time, so the chat may
				// not read as finished.
				workID, runID, err := work.NewStore(s.db).OpenChatTurn(ctx, chatID)
				if err != nil {
					return chatrunstate.Held{}
				}
				return chatrunstate.Held{WorkID: workID, RunID: runID}
			}
			held := chatrunstate.Held{WorkID: hold.WorkID, RunID: hold.RunID, Reason: chatrunstate.HeldNeedsReconciliation}
			if s.orchestrator != nil {
				held.StopState = s.orchestrator.RunStopState(hold.RunID)
			}
			return held
		}
	}
	// An empty transcript has no message to bound the journal search by, and
	// Derive answers idle or running for it without the journal.
	if s.db != nil && len(tail) > 0 {
		in.RunOutcome = func(runID string) chatrunstate.Outcome { return journalRunOutcome(ctx, s.db, runID) }
		since := tail[len(tail)-1].Timestamp
		// One journal lookup per request: Derive may ask for the latest run
		// and an active stream needs its id too.
		var latestID string
		var latestOut chatrunstate.Outcome
		looked := false
		latest := func() (string, chatrunstate.Outcome) {
			if !looked {
				latestID, latestOut = latestChatRun(ctx, s.db, chatID, since)
				looked = true
			}
			return latestID, latestOut
		}
		in.LatestRun = latest
		if active {
			// The ledger opens and closes a turn at once, the journal a
			// moment later: a run that has just ended must not lend its id
			// to the one that begins.
			if _, runID, err := work.NewStore(s.db).OpenChatTurn(ctx, chatID); err == nil && runID != "" {
				in.ActiveRunID = runID
			} else if runID, out := latest(); out.Known && out.Kind == "" && !s.attemptClosed(ctx, runID) {
				in.ActiveRunID = runID
			}
		}
	}
	st := chatrunstate.Derive(in)
	if s.orchestrator != nil && !active && st.Status == chatrunstate.Running && st.StopState == "" && st.RunID != "" {
		// A run left by a restart keeps the stop its person had asked for.
		st.StopState = s.orchestrator.RunStopState(st.RunID)
	}
	if !active && st.Status == chatrunstate.Running && st.StopState == "" {
		st.SurvivedRestart = s.survivedRestart(st.RunID)
	}
	return st
}

// attemptClosed reports whether the ledger knows the outcome of runID.
func (s *Server) attemptClosed(ctx context.Context, runID string) bool {
	var closed bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_attempts WHERE run_id=? AND run_status<>'')`, runID).Scan(&closed)
	return err == nil && closed
}

// journalRunOutcome reads a run's terminal journal entry (indexed by trace).
func journalRunOutcome(ctx context.Context, db *sql.DB, runID string) chatrunstate.Outcome {
	if runID == "" {
		return chatrunstate.Outcome{}
	}
	var kind, reason, origin, ts string
	var mayFinish bool
	err := db.QueryRowContext(ctx, `SELECT entry_type, COALESCE(json_extract(payload, '$.reason'), ''),
		CASE WHEN json_valid(payload) THEN COALESCE(json_extract(payload, '$.metadata.stop_origin'), '') ELSE '' END, COALESCE(ts, ''),
		CASE WHEN json_valid(payload) THEN COALESCE(json_extract(payload, '$.metadata.command_may_finish') = 1, 0) ELSE 0 END
		FROM journal_entries
		WHERE trace_id = ? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout')
		ORDER BY ts DESC LIMIT 1`, runID).Scan(&kind, &reason, &origin, &ts, &mayFinish)
	switch {
	case err == nil:
		return chatrunstate.Outcome{Kind: kind, Reason: reason, StopOrigin: origin, CommandMayFinish: mayFinish, At: parseRunStateTS(ts), Known: true}
	case errors.Is(err, sql.ErrNoRows):
		return chatrunstate.Outcome{Known: true}
	default:
		return chatrunstate.Outcome{}
	}
}

// parseRunStateTS reads a journal ts; zero when it does not parse.
func parseRunStateTS(s string) time.Time {
	for _, layout := range []string{"2006-01-02T15:04:05.000Z", time.RFC3339Nano, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// latestChatRun finds the newest run started for chatID since the newest
// transcript message (minus a small clock allowance) and its outcome. The
// query matches idx_journal_run_started_chat (the chat id expression and the
// run.started predicate, verbatim), so it reads only this chat's rows;
// without a message to bound it there is no search.
const latestChatRunQuery = `SELECT trace_id FROM journal_entries
		WHERE entry_type = 'run.started' AND json_valid(payload) AND json_extract(payload, '$.chat_id') = ? AND ts >= ?
		  AND trace_id IS NOT NULL
		ORDER BY ts DESC LIMIT 1`

func latestChatRun(ctx context.Context, db *sql.DB, chatID string, since time.Time) (string, chatrunstate.Outcome) {
	if since.IsZero() {
		// No bound: the search would read every run.started row.
		return "", chatrunstate.Outcome{}
	}
	floor := since.Add(-time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
	var runID string
	err := db.QueryRowContext(ctx, latestChatRunQuery, chatID, floor).Scan(&runID)
	if err != nil {
		return "", chatrunstate.Outcome{}
	}
	return runID, journalRunOutcome(ctx, db, runID)
}

// newRequestID returns an opaque id a person can quote when a read fails. It
// is logged next to the cause and carries no chat or user information.
func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req_" + time.Now().UTC().Format("20060102T150405.000000000")
	}
	return "req_" + hex.EncodeToString(b[:])
}
