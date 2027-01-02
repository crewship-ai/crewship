// Package runoutput stores append-only execution output independently of a
// controller connection. It is a transport, not an authorization boundary:
// deployment must prevent the workload from rewriting the store if provenance
// is required. A captured exit code is not proof of application success.
package runoutput

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

const chunkBytes = 16 * 1024
const terminalReserve = 4096
const DefaultLimit = 64 * 1024 * 1024
const MaxLimit = 1024 * 1024 * 1024

var ErrClaimed = errors.New("run output directory already claimed")

type Record struct {
	Sequence    uint64 `json:"sequence"`
	Kind        string `json:"kind"`
	Stream      string `json:"stream,omitempty"`
	Data        []byte `json:"data,omitempty"`
	ExitCode    int    `json:"exit_code"`
	Reason      string `json:"reason,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	// Of a cut only: the last whole line that was dropped.
	LineSequence uint64 `json:"line_sequence,omitempty"`
	LineIndex    uint32 `json:"line_index,omitempty"`
}
type checkpoint struct {
	Version  int    `json:"version"`
	Bytes    int64  `json:"bytes"`
	Sequence uint64 `json:"sequence"`
	Terminal bool   `json:"terminal"`
	File     int    `json:"file,omitempty"`
}

type Store struct {
	mu         sync.Mutex
	dir        string
	file       *os.File
	limit      int64
	checkpoint checkpoint
	failed     error
	switched   func() // for tests: the new log counts, the old one is still there
}

// Create claims an execution identity exactly once. Existing directories are
// never reused for launching a command, including an incomplete earlier claim.
func Create(dir string, limit int64) (*Store, error) {
	if limit < terminalReserve+chunkBytes*2 || limit > MaxLimit {
		return nil, fmt.Errorf("output limit outside supported range")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, ErrClaimed
		}
		return nil, err
	}
	// Persist the claim before allowing a caller to spawn work.
	if err := syncDir(filepath.Dir(dir)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, file: f, limit: limit, checkpoint: checkpoint{Version: 1}}
	if err = s.appendLocked(Record{Kind: "accepted"}, false); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func (s *Store) appendLocked(record Record, terminal bool) error {
	if s.checkpoint.Terminal {
		return errors.New("run output is already terminal")
	}
	record.Sequence = s.checkpoint.Sequence + 1
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	// A cut keeps at most a third of the limit, so that both files together never
	// take more than the run has reserved.
	ceiling := s.limit / 3 * 2
	if terminal {
		ceiling = s.limit
	}
	if s.checkpoint.Bytes+int64(len(data)) > ceiling {
		// The agent is not ended for what it writes: its oldest output goes.
		if err = s.trimLocked(int64(len(data))); err != nil {
			return err
		}
	}
	if _, err = s.file.Write(data); err != nil {
		return err
	}
	if err = s.file.Sync(); err != nil {
		return err
	}
	next := s.checkpoint
	next.Bytes, next.Sequence, next.Terminal = next.Bytes+int64(len(data)), record.Sequence, terminal
	return s.writeCheckpoint(next)
}

func (s *Store) writeCheckpoint(next checkpoint) error {
	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	temp := filepath.Join(s.dir, "checkpoint.tmp")
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(encoded)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(temp, filepath.Join(s.dir, "checkpoint.json")); err != nil {
		return err
	}
	if err = syncDir(s.dir); err != nil {
		return err
	}
	s.checkpoint = next
	return nil
}
func (s *Store) Write(stream string, data []byte) (int, error) {
	if stream != "stdout" && stream != "stderr" {
		return 0, errors.New("invalid output stream")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failed != nil {
		return 0, s.failed
	}
	n := 0
	for len(data) > 0 {
		size := min(len(data), chunkBytes)
		if err := s.appendLocked(Record{Kind: "output", Stream: stream, Data: data[:size]}, false); err != nil {
			s.failed = err
			return n, err
		}
		data = data[size:]
		n += size
	}
	return n, nil
}
func (s *Store) Finish(code int, reason string) error {
	return s.FinishAt(code, reason, time.Now())
}

// FinishAt captures the terminal observation once; readers never replace it
// with replay time. The caller owns the protected execution observation.
func (s *Store) FinishAt(code int, reason string, completedAt time.Time) error {
	if completedAt.IsZero() {
		return errors.New("missing captured completion time")
	}
	if code < -1 || code > 255 || reason == "" || len(reason) > 512 {
		return errors.New("invalid terminal result")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// An I/O/commit failure has uncertain durability and must
	// not be repaired by inventing a terminal record over an ambiguous tail.
	if s.failed != nil {
		return s.failed
	}
	err := s.appendLocked(Record{Kind: "exit", ExitCode: code, Reason: reason, CompletedAt: tsformat.Format(completedAt)}, true)
	if err != nil {
		s.failed = err
	}
	return err
}
func (s *Store) Close() error { return s.file.Close() }

// ReadCommitted visits only records covered by the durable checkpoint. The
// callback may receive a record again after a reader crash; consumers persist
// their own cursor and must make their downstream projection idempotent.
type readCursor struct {
	file     int
	sequence uint64
	offset   int64
	terminal bool
}

func ReadCommitted(dir string, after uint64, visit func(Record) error) (uint64, bool, error) {
	cursor := readCursor{}
	last, done, err := readCommitted(dir, after, &cursor, visit)
	return last, done, err
}

// readCommitted tries again when the writer replaced the log between the two
// opens. An open log stays readable.
func readCommitted(dir string, after uint64, cursor *readCursor, visit func(Record) error) (uint64, bool, error) {
	for attempt := 0; ; attempt++ {
		cp, events, err := openCommitted(dir)
		if errors.Is(err, errLogReplaced) && attempt < 10 {
			continue
		}
		if err != nil {
			return after, false, err
		}
		defer events.Close()
		return readLog(cp, events, after, cursor, visit)
	}
}

var errLogReplaced = errors.New("run output was trimmed meanwhile")

func openCommitted(dir string) (checkpoint, *os.File, error) {
	cp, err := readCheckpoint(dir)
	if err != nil {
		return cp, nil, err
	}
	if cp.File < 0 || cp.Version != 1+min(cp.File, 1) {
		return cp, nil, errors.New("invalid run output checkpoint")
	}
	events, err := os.Open(filepath.Join(dir, eventsFile(cp.File)))
	if errors.Is(err, os.ErrNotExist) {
		if again, readErr := readCheckpoint(dir); readErr == nil && again.File != cp.File {
			return cp, nil, errLogReplaced
		}
	}
	return cp, events, err
}

func readCheckpoint(dir string) (checkpoint, error) {
	var cp checkpoint
	f, err := os.Open(filepath.Join(dir, "checkpoint.json"))
	if err != nil {
		return cp, err
	}
	defer f.Close()
	err = json.NewDecoder(io.LimitReader(f, 4096)).Decode(&cp)
	return cp, err
}

func readLog(cp checkpoint, events *os.File, after uint64, cursor *readCursor, visit func(Record) error) (uint64, bool, error) {
	if cp.File != cursor.file {
		if cp.File < cursor.file || cp.Sequence < cursor.sequence {
			return after, false, errors.New("invalid run output checkpoint")
		}
		*cursor = readCursor{file: cp.File}
	}
	if cp.Sequence == 0 || cp.Bytes <= 0 || cp.Bytes > MaxLimit || cp.Sequence < after || cp.Sequence < cursor.sequence || cp.Bytes < cursor.offset {
		return after, false, errors.New("invalid run output checkpoint")
	}
	info, err := events.Stat()
	if err != nil {
		return after, false, err
	}
	if info.Size() < cp.Bytes {
		return after, false, errors.New("run output shorter than committed checkpoint")
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(events, cursor.offset, cp.Bytes-cursor.offset), 64*1024)
	seq := cursor.sequence
	last := after
	terminal := cursor.terminal
	var pendingTerminal *Record
	for {
		line, err := reader.ReadSlice('\n')
		if err == io.EOF && len(line) == 0 {
			break
		}
		if err != nil {
			return last, false, fmt.Errorf("read committed run output: %w", err)
		}
		var record Record
		if err = json.Unmarshal(line, &record); err != nil {
			return last, false, err
		}
		seq++
		if record.Kind == droppedKind && cursor.file > 0 && seq == 1 {
			if !validDropped(record) {
				return last, false, errors.New("invalid run output cut")
			}
			seq = record.Sequence
		} else if cursor.file > 0 && seq == 1 {
			return last, false, errors.New("trimmed run output lacks its cut")
		}
		if record.Sequence != seq || terminal || (seq == 1 && record.Kind != "accepted" && record.Kind != droppedKind) {
			return last, false, errors.New("invalid run output sequence")
		}
		switch record.Kind {
		case droppedKind:
			if cursor.offset != 0 {
				return last, false, errors.New("cut inside run output")
			}
		case "accepted":
			if seq != 1 {
				return last, false, errors.New("accepted record is not first")
			}
		case "output":
			if (record.Stream != "stdout" && record.Stream != "stderr") || len(record.Data) == 0 || len(record.Data) > chunkBytes {
				return last, false, errors.New("invalid run output payload")
			}
		case "exit":
			if record.ExitCode < -1 || record.ExitCode > 255 || record.Reason == "" {
				return last, false, errors.New("invalid terminal record")
			}
			terminal = true
		default:
			return last, false, errors.New("unknown run output record")
		}
		if seq > after {
			if record.Kind == "exit" {
				pendingTerminal = &record
			} else {
				if err = visit(record); err != nil {
					return last, false, err
				}
				last = seq
			}
		}
		cursor.sequence, cursor.terminal = seq, terminal
		cursor.offset += int64(len(line))
	}
	if seq != cp.Sequence || terminal != cp.Terminal {
		return last, false, errors.New("run output checkpoint mismatch")
	}
	// A terminal result is meaningful only after the entire committed prefix
	// agrees with its checkpoint. Do not expose completion before validation.
	if pendingTerminal != nil {
		if err = visit(*pendingTerminal); err != nil {
			return last, false, err
		}
		last = pendingTerminal.Sequence
	}
	return last, terminal, nil
}

// Follow cancellation affects only this reader; it never signals the producer.
func Follow(ctx context.Context, dir string, after uint64, visit func(Record) error) error {
	cursor := readCursor{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		next, done, err := readCommitted(dir, after, &cursor, visit)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		after = next
		if done {
			return nil
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
