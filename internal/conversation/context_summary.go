package conversation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ContextSummary is the latest summary of older messages that a chat run
// composed into its context instead of the messages themselves.
type ContextSummary struct {
	ChatID             string    `json:"chat_id"`
	RunID              string    `json:"run_id"`
	SummarizedMessages int       `json:"summarized_messages"`
	Summary            string    `json:"summary"`
	CreatedAt          time.Time `json:"created_at"`
}

// maxContextSummaryBytes matches the table's CHECK.
const maxContextSummaryBytes = 1 << 20

// ErrNoContextSummary means the chat's latest run composed no summary.
var ErrNoContextSummary = errors.New("no context summary")

// RecordContextSummary keeps the summary the run composed, or removes the
// previous one when the run composed none (summary == ""). It needs the DB
// mirror; without one it is a no-op.
func (s *Store) RecordContextSummary(ctx context.Context, chatID, runID string, summarized int, summary string) error {
	if s.db == nil {
		return nil
	}
	if summary == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM chat_context_summaries WHERE chat_id = ?`, chatID)
		return err
	}
	if len(summary) > maxContextSummaryBytes {
		summary = summary[:maxContextSummaryBytes]
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO chat_context_summaries (chat_id, run_id, summarized_messages, summary, created_at)
		VALUES (?, ?, ?, ?, strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		ON CONFLICT(chat_id) DO UPDATE SET run_id = excluded.run_id, summarized_messages = excluded.summarized_messages,
			summary = excluded.summary, created_at = excluded.created_at`,
		chatID, runID, summarized, summary)
	if err != nil {
		return fmt.Errorf("record context summary: %w", err)
	}
	return nil
}

// ReadContextSummary returns the chat's latest context summary. The caller
// applies the chat audience first.
func ReadContextSummary(ctx context.Context, db *sql.DB, chatID string) (ContextSummary, error) {
	out := ContextSummary{ChatID: chatID}
	var created string
	err := db.QueryRowContext(ctx, `SELECT run_id, summarized_messages, summary, created_at FROM chat_context_summaries WHERE chat_id = ?`, chatID).
		Scan(&out.RunID, &out.SummarizedMessages, &out.Summary, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return ContextSummary{}, ErrNoContextSummary
	}
	if err != nil {
		return ContextSummary{}, err
	}
	if t, perr := time.Parse("2006-01-02T15:04:05.000Z", created); perr == nil {
		out.CreatedAt = t
	}
	return out, nil
}

// LatestContextReport returns the context report ("context" metadata) of the
// newest live message that carries one, for the history response (chat v5,
// B5). Replaced messages are skipped.
func LatestContextReport(messages []Message) map[string]any {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Superseded != nil {
			continue
		}
		meta, ok := m.Metadata.(map[string]any)
		if !ok {
			continue
		}
		if report, ok := meta["context"].(map[string]any); ok {
			return report
		}
	}
	return nil
}
