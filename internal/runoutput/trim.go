package runoutput

import (
	"bufio"
	"crypto/sha256"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// droppedKind is the first record of a log whose oldest records were dropped to
// keep it within its limit. Its sequence is that of the last dropped record.
// Data is the fingerprint state of everything dropped, so that a prefix a reader
// acknowledged earlier still verifies. Reason names the streams whose first kept
// bytes belong to a line that began before the cut.
const droppedKind = "dropped"

// droppedNote stands in the history of a run where its oldest output is missing.
const droppedNote = "[Crewship dropped the oldest output of this run here. A run keeps only its newest output once it has written more than its limit.]"

// eventsFile names the log of a checkpoint. Trimming starts a new file, so that
// a crash in between leaves the old pair intact.
func eventsFile(n int) string {
	if n == 0 {
		return "events.jsonl"
	}
	return fmt.Sprintf("events-%d.jsonl", n)
}

func isEventsFile(name string) bool {
	var n int
	if name == eventsFile(0) {
		return true
	}
	_, err := fmt.Sscanf(name, "events-%d.jsonl", &n)
	return err == nil && n > 0 && name == eventsFile(n)
}

// trimLocked drops the oldest records, so that the log with need more bytes
// takes at most half of its limit. The agent never notices.
func (s *Store) trimLocked(need int64) error {
	old, err := os.Open(filepath.Join(s.dir, eventsFile(s.checkpoint.File)))
	if err != nil {
		return err
	}
	defer old.Close()
	sum := sha256.New()
	torn := map[string]bool{}
	var cut int64
	var last uint64
	reader := bufio.NewReaderSize(io.NewSectionReader(old, 0, s.checkpoint.Bytes), 64*1024)
	for s.checkpoint.Bytes-cut > max(0, s.limit/2-need) {
		line, err := reader.ReadSlice('\n')
		if err != nil {
			return fmt.Errorf("trim run output: %w", err)
		}
		var record Record
		if err = json.Unmarshal(line, &record); err != nil {
			return err
		}
		switch record.Kind {
		case droppedKind:
			if err = restoreFingerprint(sum, record); err != nil {
				return err
			}
			for _, stream := range tornStreams(record) {
				torn[stream] = true
			}
		case "output":
			torn[record.Stream] = record.Data[len(record.Data)-1] != '\n'
			fallthrough
		default:
			_, _ = sum.Write(line)
		}
		cut += int64(len(line))
		last = record.Sequence
	}
	state, err := sum.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return err
	}
	var streams []string
	for _, stream := range []string{"stdout", "stderr"} {
		if torn[stream] {
			streams = append(streams, stream)
		}
	}
	head, err := json.Marshal(Record{Sequence: last, Kind: droppedKind, Data: state, Reason: strings.Join(streams, ",")})
	if err != nil {
		return err
	}
	head = append(head, '\n')
	next := s.checkpoint
	next.Version, next.File, next.Bytes = 2, s.checkpoint.File+1, int64(len(head))+s.checkpoint.Bytes-cut
	f, err := os.OpenFile(filepath.Join(s.dir, eventsFile(next.File)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(head)
	if err == nil {
		_, err = io.Copy(f, io.NewSectionReader(old, cut, s.checkpoint.Bytes-cut))
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = s.writeCheckpoint(next)
	}
	if err != nil {
		f.Close()
		return err
	}
	previous := s.file
	s.file = f
	_ = previous.Close()
	// Whoever still reads the old file has it open.
	return os.Remove(old.Name())
}

func restoreFingerprint(sum hash.Hash, record Record) error {
	state, ok := sum.(encoding.BinaryUnmarshaler)
	if !ok {
		return errors.New("fingerprint cannot be restored")
	}
	return state.UnmarshalBinary(record.Data)
}

func tornStreams(record Record) []string {
	if record.Reason == "" {
		return nil
	}
	return strings.Split(record.Reason, ",")
}

func validDropped(record Record) bool {
	for _, stream := range tornStreams(record) {
		if stream != "stdout" && stream != "stderr" {
			return false
		}
	}
	return record.Sequence > 0 && record.Stream == "" && record.ExitCode == 0 && record.CompletedAt == "" && restoreFingerprint(sha256.New(), record) == nil
}
