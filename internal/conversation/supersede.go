package conversation

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// RecordSupersede names the JSONL control row that marks earlier messages as
// older versions ("Answer again" on the last turn, or an edit of the person's
// last message). The transcript stays append-only: nothing is rewritten, a
// later row says which earlier rows were replaced.
const RecordSupersede = "supersede"

// Supersede reasons.
const (
	SupersedeAnswerAgain = "answer_again"
	SupersedeEdit        = "edit"
)

// SupersedeRecord is the body of a supersede control row.
type SupersedeRecord struct {
	MessageIDs []string `json:"message_ids"`
	Reason     string   `json:"reason"`
	// ByRunID is the run that produces the replacement answer.
	ByRunID string `json:"by_run_id,omitempty"`
	// ByMessageID is the human message the replacement turn answers: the same
	// message for "Answer again", the edited copy for an edit.
	ByMessageID string `json:"by_message_id,omitempty"`
	// ActorUserID is the person who asked for the new version.
	ActorUserID string `json:"actor_user_id,omitempty"`
}

// Supersession is the read-side projection put on a replaced message when a
// caller asks for versions. It is never written to the transcript itself.
type Supersession struct {
	At          time.Time `json:"at"`
	Reason      string    `json:"reason"`
	RecordID    string    `json:"record_id"`
	ByRunID     string    `json:"by_run_id,omitempty"`
	ByMessageID string    `json:"by_message_id,omitempty"`
}

// supersedeMarker is the byte sequence every supersede row contains. Readers
// use it to skip JSON decoding of ordinary rows in their first pass.
var supersedeMarker = []byte(`"record":"supersede"`)

// ErrSupersedeInvalid rejects a supersede request with nothing to replace.
var ErrSupersedeInvalid = errors.New("supersede record names no messages")

func newRecordID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "sup_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return "sup_" + strconv.FormatInt(time.Now().UnixNano(), 10) + "_" + hex.EncodeToString(b)
}

// Supersede appends a control row marking rec.MessageIDs as older versions,
// makes it durable, then marks the searchable mirror. The JSONL row is the
// authority: a failed mirror update is logged and the transcript still hides
// the messages from every reader, search included once the mirror is
// rebuilt. It returns the appended row.
func (s *Store) Supersede(ctx context.Context, sessionID string, rec SupersedeRecord) (Message, error) {
	if err := ctx.Err(); err != nil {
		return Message{}, err
	}
	if err := validateID(sessionID); err != nil {
		return Message{}, fmt.Errorf("invalid session ID: %w", err)
	}
	if len(rec.MessageIDs) == 0 {
		return Message{}, ErrSupersedeInvalid
	}
	for _, id := range rec.MessageIDs {
		if id == "" {
			return Message{}, ErrSupersedeInvalid
		}
	}
	row := Message{
		ID:        newRecordID(),
		ChatID:    sessionID,
		Record:    RecordSupersede,
		Supersede: &rec,
		Timestamp: time.Now().UTC(),
	}
	data, err := json.Marshal(row)
	if err != nil {
		return Message{}, fmt.Errorf("marshal supersede record: %w", err)
	}
	if err := s.appendJSONL(sessionID, append(data, '\n')); err != nil {
		return Message{}, err
	}
	if err := s.SyncSession(ctx, sessionID); err != nil {
		return Message{}, err
	}
	if s.db != nil {
		if err := s.markMirrorSuperseded(ctx, sessionID, row); err != nil {
			s.logger.Warn("conversation search mirror supersede failed",
				"error", err, "session_id", sessionID, "record_id", row.ID)
		}
	}
	return row, nil
}

func (s *Store) markMirrorSuperseded(ctx context.Context, sessionID string, row Message) error {
	at := row.Timestamp.UTC().Format("2006-01-02T15:04:05.000Z")
	by := row.Supersede.ByRunID
	if by == "" {
		by = row.ID
	}
	for _, id := range row.Supersede.MessageIDs {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE conversation_messages SET superseded_at = ?, superseded_by = ? WHERE id = ? AND session_id = ? AND superseded_at IS NULL`,
			at, by, id, sessionID); err != nil {
			return fmt.Errorf("mark mirror row superseded: %w", err)
		}
	}
	return nil
}

// supersessionsIn reads every supersede row of an open transcript and returns
// the replaced message IDs. It leaves the reader at EOF; callers seek back.
// Only rows carrying the marker are decoded.
func supersessionsIn(ctx context.Context, r io.Reader, maxToken int) (map[string]Supersession, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxToken)
	var out map[string]Supersession
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line := scanner.Bytes()
		if !bytes.Contains(line, supersedeMarker) {
			continue
		}
		var row Message
		if err := json.Unmarshal(line, &row); err != nil || row.Record != RecordSupersede || row.Supersede == nil {
			continue
		}
		if out == nil {
			out = map[string]Supersession{}
		}
		for _, id := range row.Supersede.MessageIDs {
			if _, seen := out[id]; seen {
				continue // the first replacement wins
			}
			out[id] = Supersession{
				At:          row.Timestamp,
				Reason:      row.Supersede.Reason,
				RecordID:    row.ID,
				ByRunID:     row.Supersede.ByRunID,
				ByMessageID: row.Supersede.ByMessageID,
			}
		}
	}
	return out, scanner.Err()
}

// openSupersessions opens a transcript, collects its supersede rows and
// rewinds the file for the caller's own pass. A missing transcript returns
// (nil, nil, nil).
func (s *Store) openSupersessions(ctx context.Context, sessionID string) (*os.File, map[string]Supersession, error) {
	path := filepath.Join(s.basePath, "conversations", sessionID+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	sup, err := supersessionsIn(ctx, f, maxMessageBytes+2)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, sup, nil
}

// Revision identifies the transcript's current state: the number of rows and
// the id of the last row. Any append (a message from another tab, a supersede
// record) changes it. Callers treat it as opaque.
func formatRevision(rows int, lastID string) string {
	return strconv.Itoa(rows) + ":" + lastID
}

// TranscriptView is a whole transcript prepared for a reader that already
// applied the chat audience.
type TranscriptView struct {
	Messages []Message
	// Revision is the transcript's current revision (see Revision).
	Revision string
}

// ReadTranscriptView returns the whole transcript, native Craft instructions
// included, together with its revision. Replaced messages are left out unless
// versions is true; then they are returned in place with Superseded set.
func (s *Store) ReadTranscriptView(ctx context.Context, sessionID string, versions bool) (TranscriptView, error) {
	if err := ctx.Err(); err != nil {
		return TranscriptView{}, err
	}
	if err := validateID(sessionID); err != nil {
		return TranscriptView{}, fmt.Errorf("invalid session ID: %w", err)
	}
	f, sup, err := s.openSupersessions(ctx, sessionID)
	if err != nil || f == nil {
		return TranscriptView{Revision: formatRevision(0, "")}, err
	}
	defer f.Close()
	view := TranscriptView{}
	rows, lastID := 0, ""
	scanner := newMessageScanner(f)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		rows++
		var msg Message
		if err := json.Unmarshal(line, &msg); err != nil {
			lastID = rowID(line)
			continue
		}
		lastID = msg.ID
		if msg.Record != "" {
			continue
		}
		if mark, replaced := sup[msg.ID]; replaced {
			if !versions {
				continue
			}
			m := mark
			msg.Superseded = &m
		}
		view.Messages = append(view.Messages, msg)
	}
	if err := scanner.Err(); err != nil {
		return TranscriptView{}, err
	}
	view.Revision = formatRevision(rows, lastID)
	return view, nil
}

// Revision returns the transcript's current revision without materialising
// its messages.
func (s *Store) Revision(ctx context.Context, sessionID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateID(sessionID); err != nil {
		return "", fmt.Errorf("invalid session ID: %w", err)
	}
	f, err := os.Open(filepath.Join(s.basePath, "conversations", sessionID+".jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return formatRevision(0, ""), nil
		}
		return "", err
	}
	defer f.Close()
	rows, lastID := 0, ""
	scanner := newMessageScanner(f)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		rows++
		lastID = rowID(line)
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return formatRevision(rows, lastID), nil
}

// rowID reads only the id of a transcript row ("" when the row has none).
func rowID(line []byte) string {
	var head struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(line, &head) != nil {
		return ""
	}
	return head.ID
}
