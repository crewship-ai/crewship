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
	// An empty transcript has no message to bound the journal search by, and
	// Derive answers idle or running for it without the journal.
	if s.db != nil && len(tail) > 0 {
		in.RunOutcome = func(runID string) chatrunstate.Outcome { return journalRunOutcome(ctx, s.db, runID) }
		since := tail[len(tail)-1].Timestamp
		in.LatestRun = func() (string, chatrunstate.Outcome) { return latestChatRun(ctx, s.db, chatID, since) }
		if active {
			if runID, out := latestChatRun(ctx, s.db, chatID, since); out.Known && out.Kind == "" {
				in.ActiveRunID = runID
			}
		}
	}
	return chatrunstate.Derive(in)
}

// journalRunOutcome reads a run's terminal journal entry (indexed by trace).
func journalRunOutcome(ctx context.Context, db *sql.DB, runID string) chatrunstate.Outcome {
	if runID == "" {
		return chatrunstate.Outcome{}
	}
	var kind, reason string
	err := db.QueryRowContext(ctx, `SELECT entry_type, COALESCE(json_extract(payload, '$.reason'), '')
		FROM journal_entries
		WHERE trace_id = ? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout')
		ORDER BY ts DESC LIMIT 1`, runID).Scan(&kind, &reason)
	switch {
	case err == nil:
		return chatrunstate.Outcome{Kind: kind, Reason: reason, Known: true}
	case errors.Is(err, sql.ErrNoRows):
		return chatrunstate.Outcome{Known: true}
	default:
		return chatrunstate.Outcome{}
	}
}

// latestChatRun finds the newest run started for chatID since the newest
// transcript message (minus a small clock allowance) and its outcome. The
// window keeps the scan on the (entry_type, ts) index short; without a
// message to bound it there is no search.
func latestChatRun(ctx context.Context, db *sql.DB, chatID string, since time.Time) (string, chatrunstate.Outcome) {
	if since.IsZero() {
		// No bound: the search would read every run.started row.
		return "", chatrunstate.Outcome{}
	}
	floor := since.Add(-time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
	var runID string
	err := db.QueryRowContext(ctx, `SELECT trace_id FROM journal_entries
		WHERE entry_type = 'run.started' AND ts >= ? AND trace_id IS NOT NULL
		  AND json_extract(payload, '$.chat_id') = ?
		ORDER BY ts DESC LIMIT 1`, floor, chatID).Scan(&runID)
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
