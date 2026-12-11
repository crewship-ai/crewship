package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
)

func NetworkContinuationMessageID(queueID string) string { return "msg_network_" + queueID }

// AppendNetworkContinuation serializes transcript admission with changes to
// queue, chat authority and network policy. A crash between the JSONL sync
// and the SQLite commit leaves the queue claim recoverable. Its stable message
// ID lets that claim reuse the already-saved transcript turn on retry.
func (s *Store) AppendNetworkContinuation(ctx context.Context, session, queueID string, msg Message, receipt *chataudience.Receipt) error {
	if s.db == nil || receipt == nil || msg.AgentID != receipt.AgentID || queueID == "" ||
		msg.ID != NetworkContinuationMessageID(queueID) || msg.Role != RoleUser || msg.Record != "" || msg.Supersede != nil {
		return chatqueue.ErrNetworkContinuationUnavailable
	}
	if err := validateID(session); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := chatqueue.ConsumeNetworkContinuation(ctx, tx, queueID, session, msg.AuthorUserID, msg.Content, receipt); err != nil {
		return err
	}
	previous, found, err := s.savedNetworkContinuation(ctx, session, msg.ID)
	if err != nil {
		return err
	}
	if found {
		if previous.Role != msg.Role || previous.AuthorUserID != msg.AuthorUserID || previous.AgentID != msg.AgentID || previous.Content != msg.Content {
			return chatqueue.ErrNetworkContinuationUnavailable
		}
		msg = previous
	} else {
		msg.ChatID = session
		msg.Superseded = nil
		if msg.Timestamp.IsZero() {
			msg.Timestamp = time.Now().UTC()
		}
		data, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		if len(data) > maxMessageBytes {
			return ErrMessageTooLarge
		}
		if err := s.appendJSONL(session, append(data, '\n')); err != nil {
			return err
		}
	}
	if err := s.SyncSession(ctx, session); err != nil {
		return err
	}
	var mirrored bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_messages WHERE id=? AND session_id=?)`, msg.ID, session).Scan(&mirrored); err != nil {
		return err
	}
	if !mirrored {
		if err := appendMirror(ctx, tx, session, msg); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) savedNetworkContinuation(ctx context.Context, session, id string) (Message, bool, error) {
	root, err := os.OpenRoot(s.basePath)
	if errors.Is(err, os.ErrNotExist) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	defer root.Close()
	f, err := root.Open("conversations/" + session + ".jsonl")
	if errors.Is(err, os.ErrNotExist) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	defer f.Close()
	// A parseable final object without its newline is still a partial write.
	// Accept the stable ID only from a complete snapshot of this descriptor.
	size, err := completeJSONLSize(f)
	if err != nil {
		return Message{}, false, err
	}
	key, _ := json.Marshal(id)
	scanner := newMessageScanner(io.NewSectionReader(f, 0, size))
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return Message{}, false, err
		}
		if !bytes.Contains(scanner.Bytes(), key) {
			continue
		}
		var row Message
		if json.Unmarshal(scanner.Bytes(), &row) == nil && row.Record == "" && row.ID == id {
			return row, true, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return Message{}, false, fmt.Errorf("read saved network continuation: %w", err)
	}
	return Message{}, false, nil
}
