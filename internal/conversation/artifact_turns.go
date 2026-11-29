package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"
)

var ErrArtifactTurnConflict = errors.New("artifact submission ID already belongs to different input")
var ErrArtifactTurnAccepted = errors.New("artifact submission is already accepted")

type artifactTurnReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// HasArtifactTurn reports whether the saved turn has local artifact admission.
func (s *Store) HasArtifactTurn(ctx context.Context, sessionID, messageID string) (bool, error) {
	if !s.artifactTurns {
		return false, nil
	}
	var present bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM conversation_artifact_turns WHERE session_id=? AND message_id=?
	)`, sessionID, messageID).Scan(&present)
	return present, err
}

// ArtifactTurnAccepted returns the result of an exact submission retry.
func (s *Store) ArtifactTurnAccepted(ctx context.Context, sessionID, messageID, fingerprint string) (bool, error) {
	if !s.artifactTurns {
		return false, nil
	}
	return artifactTurnAccepted(ctx, s.db, sessionID, messageID, fingerprint)
}

func artifactTurnAccepted(ctx context.Context, q artifactTurnReader, sessionID, messageID, fingerprint string) (bool, error) {
	var stored string
	err := q.QueryRowContext(ctx, `SELECT fingerprint FROM conversation_artifact_turns WHERE session_id=? AND message_id=?`, sessionID, messageID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if stored != fingerprint {
		return false, ErrArtifactTurnConflict
	}
	return true, nil
}

// AppendWithArtifactRefs commits the transcript payload, searchable row and
// consent in one SQLite transaction. The JSONL has no provisional user turn.
func (s *Store) AppendWithArtifactRefs(ctx context.Context, sessionID string, msg Message, fingerprint string, record func(context.Context, *sql.Tx) error) error {
	if !s.artifactTurns || record == nil || msg.ID == "" || msg.Role != RoleUser || len(fingerprint) != 64 {
		return errors.New("invalid artifact submission")
	}
	if err := validateID(sessionID); err != nil {
		return err
	}
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now().UTC()
	}
	msg.ChatID = sessionID
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(data) > maxMessageBytes {
		return ErrMessageTooLarge
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO conversation_artifact_turns(message_id,session_id,fingerprint,timestamp,payload)
		VALUES(?,?,?,?,?) ON CONFLICT(message_id) DO NOTHING`, msg.ID, sessionID, fingerprint, msg.Timestamp.UTC().Format("2006-01-02T15:04:05.000000000Z"), data)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		accepted, err := artifactTurnAccepted(ctx, tx, sessionID, msg.ID, fingerprint)
		if err != nil {
			return err
		}
		if !accepted {
			return ErrArtifactTurnConflict
		}
		return ErrArtifactTurnAccepted
	}
	if err := appendConversationMirror(ctx, tx, sessionID, msg); err != nil {
		return err
	}
	if err := record(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) acceptedArtifactTurns(ctx context.Context, sessionID string, limit int, newest bool) ([]Message, error) {
	if !s.artifactTurns {
		return nil, nil
	}
	if limit <= 0 {
		limit = -1
	}
	order := " ORDER BY timestamp, message_id"
	if newest {
		order = " ORDER BY timestamp DESC, message_id DESC"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT payload FROM conversation_artifact_turns WHERE session_id=?`+order+" LIMIT ?", sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var payload []byte
		var msg Message
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

func mergeArtifactTurns(history, accepted []Message) []Message {
	ids := make(map[string]struct{}, len(accepted))
	for _, msg := range accepted {
		ids[msg.ID] = struct{}{}
	}
	sort.SliceStable(accepted, func(i, j int) bool { return accepted[i].Timestamp.Before(accepted[j].Timestamp) })
	out := make([]Message, 0, len(history)+len(accepted))
	for _, msg := range history {
		for len(accepted) > 0 && !accepted[0].Timestamp.After(msg.Timestamp) {
			out = append(out, accepted[0])
			accepted = accepted[1:]
		}
		if _, durable := ids[msg.ID]; !durable {
			out = append(out, msg)
		}
	}
	out = append(out, accepted...)
	return out
}

func (s *Store) read(ctx context.Context, sessionID string, offset, limit int, instructions bool) ([]Message, error) {
	if err := validateID(sessionID); err != nil {
		return nil, err
	}
	prefix := 0
	if limit > 0 && offset >= 0 && offset <= int(^uint(0)>>1)-limit {
		prefix = offset + limit
	}
	accepted, err := s.acceptedArtifactTurns(ctx, sessionID, prefix, false)
	if err != nil {
		return nil, err
	}
	if len(accepted) == 0 {
		return s.readJSONL(ctx, sessionID, offset, limit, instructions)
	}
	history, err := s.readJSONL(ctx, sessionID, 0, prefix, instructions)
	if err != nil {
		return nil, err
	}
	history = mergeArtifactTurns(history, accepted)
	start, end := min(max(offset, 0), len(history)), len(history)
	if limit > 0 && limit < end-start {
		end = start + limit
	}
	return history[start:end], nil
}

func (s *Store) ReadTail(ctx context.Context, sessionID string, limit int) ([]Message, error) {
	if err := validateID(sessionID); err != nil {
		return nil, err
	}
	accepted, err := s.acceptedArtifactTurns(ctx, sessionID, limit, true)
	if err != nil {
		return nil, err
	}
	history, err := s.readJSONLTail(ctx, sessionID, limit)
	if err != nil || len(accepted) == 0 {
		return history, err
	}
	history = mergeArtifactTurns(history, accepted)
	if limit > 0 && len(history) > limit {
		history = history[len(history)-limit:]
	}
	return history, nil
}
