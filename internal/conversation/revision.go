package conversation

import (
	"context"
	"encoding/json"
	"fmt"
)

// Transcript revisions (chat recovery, PRD 6.0 O2).
//
// A transcript's revision is the number of non-empty lines in its append-only
// JSONL file. It only ever grows while the chat exists, so a reader can compare
// two revisions of the same chat and know which one is newer without trusting
// message timestamps or positions. Every line counts, including a line no
// reader can decode and a native Craft instruction, so two readers that project
// the transcript differently still agree on the revision.
//
// The history GET and the WebSocket run_state frame both report it. A client
// that rendered revision N and later hears about revision N+k reloads history;
// a history response whose revision is older than one already rendered is
// stale and must not replace newer state.

// ReadTranscriptRevision is ReadTranscript plus the transcript revision the
// messages were read at. A missing file is an existing chat with nothing
// written yet: no messages, revision 0, no error. A read that fails part way
// returns the error and no messages, never the prefix it managed to read.
func (s *Store) ReadTranscriptRevision(ctx context.Context, sessionID string) ([]Message, int64, error) {
	var messages []Message
	revision, err := s.scanTranscript(ctx, sessionID, false, func(msg Message) {
		messages = append(messages, msg)
	})
	if err != nil {
		return nil, 0, err
	}
	return messages, revision, nil
}

// TranscriptTail returns the newest maxMessages messages (oldest first, native
// Craft instructions included) and the transcript revision. It holds at most
// maxMessages decoded messages at a time. maxMessages <= 0 means none: only the
// revision is computed.
func (s *Store) TranscriptTail(ctx context.Context, sessionID string, maxMessages int) ([]Message, int64, error) {
	var ring []Message
	head := 0
	revision, err := s.scanTranscript(ctx, sessionID, false, func(msg Message) {
		if maxMessages <= 0 {
			return
		}
		if len(ring) < maxMessages {
			ring = append(ring, msg)
			return
		}
		ring[head] = msg
		head = (head + 1) % maxMessages
	})
	if err != nil {
		return nil, 0, err
	}
	if head == 0 {
		return ring, revision, nil
	}
	out := make([]Message, 0, len(ring))
	for i := range ring {
		out = append(out, ring[(head+i)%len(ring)])
	}
	return out, revision, nil
}

// scanTranscript streams every decodable message of a session to fn and
// returns the revision (count of non-empty lines). Supersede records (chat
// v5) count toward the revision but are never messages; a message an "Answer
// again" or an edit replaced is skipped, or passed with Superseded set when
// versions is true. Merging by id therefore never sees a control row.
func (s *Store) scanTranscript(ctx context.Context, sessionID string, versions bool, fn func(Message)) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := validateID(sessionID); err != nil {
		return 0, fmt.Errorf("invalid session ID: %w", err)
	}
	f, superseded, err := s.openSupersessions(ctx, sessionID)
	if err != nil || f == nil {
		return 0, err
	}
	defer f.Close()

	scanner := newMessageScanner(f)
	var revision int64
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		revision++
		var msg Message
		if json.Unmarshal(line, &msg) != nil || msg.Record != "" {
			continue
		}
		if mark, replaced := superseded[msg.ID]; replaced {
			if !versions {
				continue
			}
			m := mark
			msg.Superseded = &m
		}
		fn(msg)
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("read %s: %w", sessionID, err)
	}
	return revision, nil
}
