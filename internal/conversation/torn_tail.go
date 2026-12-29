package conversation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
)

// incompleteSuffix names the file next to a transcript that keeps records cut
// short by a crash, one per line, so nothing is dropped without a trace.
const incompleteSuffix = ".incomplete"

// settleTail makes a transcript safe to append to when the process, the
// machine or the disk failed while its last record was being written. It runs
// under mu when a transcript is opened, before anything is appended, so no
// append of this process is under way.
//
// Only what follows the last line end is looked at. A whole record that only
// lacks its line end gets it. A fragment moves to the .incomplete file, which
// is durable before the transcript is shortened: a crash in between leaves the
// fragment in both files and the next open finishes the job. Everything before
// the last line end is left exactly as it is.
func (s *Store) settleTail(root *os.Root, sessionID string, f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat conversation transcript: %w", err)
	}
	size := info.Size()
	if !info.Mode().IsRegular() || size == 0 {
		return nil // completeJSONLSize answers for these.
	}
	start, unsaved := s.unsavedFrom[sessionID]
	if unsaved {
		// This process already reported the record as not saved and could not
		// take it back, so it must not count even if all of it was written.
		unsaved = start < size && endsLine(f, start)
	}
	if !unsaved {
		if endsLine(f, size) {
			delete(s.unsavedFrom, sessionID)
			return nil
		}
		if start, err = lastLineStart(f, size); err != nil {
			return err
		}
	}
	tail := make([]byte, size-start)
	if _, err := f.ReadAt(tail, start); err != nil {
		return fmt.Errorf("read incomplete conversation record: %w", err)
	}

	if !unsaved && wholeRecord(tail, sessionID) {
		if n, err := s.write(f, []byte{'\n'}); err != nil || n != 1 {
			return errors.Join(errors.New("complete conversation record"), err)
		}
		if err := f.Sync(); err != nil {
			return fmt.Errorf("sync completed conversation record: %w", err)
		}
		s.logger.Warn("conversation transcript: added the missing line end of its last record",
			"session_id", sessionID, "bytes", len(tail))
		return nil
	}

	aside := sessionID + ".jsonl" + incompleteSuffix
	if err := keepIncomplete(root, "conversations/"+aside, bytes.TrimSuffix(tail, []byte{'\n'})); err != nil {
		return fmt.Errorf("set aside incomplete conversation record: %w", err)
	}
	if err := f.Truncate(start); err != nil {
		return fmt.Errorf("remove incomplete conversation record: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync conversation transcript: %w", err)
	}
	delete(s.unsavedFrom, sessionID)
	s.logger.Warn("conversation transcript: set aside its incomplete last record",
		"session_id", sessionID, "bytes", len(tail), "file", aside)
	return nil
}

// settleClosedTail does the same for a transcript this process has not opened
// to append yet. A send interrupted by a crash is looked up in the transcript
// before anything is appended, so that lookup must not stay refused.
func (s *Store) settleClosedTail(sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files[sessionID] != nil {
		return nil
	}
	root, err := os.OpenRoot(s.basePath)
	if err != nil {
		return nil // The read that follows reports what is wrong.
	}
	defer root.Close()
	f, err := root.OpenFile("conversations/"+sessionID+".jsonl", os.O_APPEND|os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	return errors.Join(s.settleTail(root, sessionID, f), f.Close())
}

// endsLine reports whether offset is the start of the file or follows a line end.
func endsLine(f *os.File, offset int64) bool {
	if offset == 0 {
		return true
	}
	var b [1]byte
	_, err := f.ReadAt(b[:], offset-1)
	return err == nil && b[0] == '\n'
}

// lastLineStart returns where the text after the last line end begins. A
// longer one than any record can be was not written here and is left alone.
func lastLineStart(f *os.File, size int64) (int64, error) {
	buf := make([]byte, 64*1024)
	for end := size; end > 0 && size-end <= maxMessageBytes; {
		from := max(end-int64(len(buf)), 0)
		chunk := buf[:end-from]
		if _, err := f.ReadAt(chunk, from); err != nil && !errors.Is(err, io.EOF) {
			return 0, fmt.Errorf("read conversation transcript: %w", err)
		}
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return from + int64(i) + 1, nil
		}
		end = from
		if end == 0 {
			return 0, nil
		}
	}
	return 0, errors.New("conversation transcript ends with an oversized incomplete record")
}

// wholeRecord reports whether a last line without its end is all there.
func wholeRecord(line []byte, sessionID string) bool {
	var msg Message
	return json.Unmarshal(line, &msg) == nil && msg.ChatID == sessionID
}

func keepIncomplete(root *os.Root, name string, fragment []byte) (err error) {
	f, err := root.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	// What was said here must not be open to more accounts than the transcript.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o600); err != nil {
			return err
		}
	}
	size := info.Size()
	line := append(append([]byte(nil), fragment...), '\n')
	kept := false
	if from := size - int64(len(line)); from >= 0 && endsLine(f, from) {
		last := make([]byte, len(line))
		if _, err := f.ReadAt(last, from); err != nil {
			return err
		}
		kept = bytes.Equal(last, line) // A crash came before the transcript was shortened.
	}
	if !kept {
		if !endsLine(f, size) {
			line = append([]byte{'\n'}, line...)
		}
		if _, err := f.Write(line); err != nil {
			return err
		}
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil // Directories cannot be synced there.
	}
	dir, err := root.Open("conversations")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
