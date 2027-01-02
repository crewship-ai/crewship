package logcollector

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"unicode/utf8"
)

const (
	// maxLogLine is the longest stored line that is returned whole.
	maxLogLine = 1 << 20
	// shortenedLogLine is how much of a longer line is read. It bounds the
	// memory one line can take, however long it is on disk.
	shortenedLogLine = 64 << 10
	// tailBlock is how much of the file is read at once while looking for
	// line breaks from the end.
	tailBlock = 64 << 10
)

// ReadAgentLogsTail returns the newest limit entries for the given crew and
// agent, oldest of them first. It reads the file from its end, so the cost
// follows the entries returned and not the size of the log. A limit of 0
// means every entry.
func (r *Reader) ReadAgentLogsTail(crewID, agentID string, limit int) ([]LogEntry, error) {
	if limit <= 0 {
		return r.ReadAgentLogs(crewID, agentID, 0, 0)
	}
	path, err := r.logPath(crewID, agentID)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	return tailJSONL(f, info.Size(), limit)
}

// tailJSONL collects entries from the end of the first size bytes of f. Lines
// that are not entries do not count towards limit, as in readJSONL.
func tailJSONL(f io.ReaderAt, size int64, limit int) ([]LogEntry, error) {
	var entries []LogEntry
	block := make([]byte, tailBlock)
	lineEnd := size
	for pos := size; pos > 0 && len(entries) < limit; {
		n := min(int64(len(block)), pos)
		pos -= n
		if err := readFullAt(f, block[:n], pos); err != nil {
			return nil, err
		}
		for rest := block[:n]; len(entries) < limit; {
			i := bytes.LastIndexByte(rest, '\n')
			if i < 0 {
				break
			}
			lineStart := pos + int64(i) + 1
			entry, ok, err := entryAt(f, lineStart, lineEnd)
			if err != nil {
				return nil, err
			}
			if ok {
				entries = append(entries, entry)
			}
			lineEnd = lineStart - 1
			rest = rest[:i]
		}
	}
	if len(entries) < limit {
		// The first line of the file has no line break before it.
		entry, ok, err := entryAt(f, 0, lineEnd)
		if err != nil {
			return nil, err
		}
		if ok {
			entries = append(entries, entry)
		}
	}
	slices.Reverse(entries)
	return entries, nil
}

func entryAt(f io.ReaderAt, start, end int64) (LogEntry, bool, error) {
	size := end - start
	if size <= 0 {
		return LogEntry{}, false, nil
	}
	kept := size
	if size > maxLogLine {
		kept = shortenedLogLine
	}
	line := make([]byte, kept)
	if err := readFullAt(f, line, start); err != nil {
		return LogEntry{}, false, err
	}
	entry, ok := parseLogLine(line, size)
	return entry, ok, nil
}

func readFullAt(f io.ReaderAt, p []byte, off int64) error {
	n, err := f.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("read agent log: %w", err)
}

// readLogLine reads the next line without its line break. size is the length
// of the whole line; a line longer than maxLogLine comes back shortened. The
// error is io.EOF once there is no further line.
func readLogLine(r *bufio.Reader) (line []byte, size int64, err error) {
	for {
		part, err := r.ReadSlice('\n')
		size += int64(len(part))
		if size <= maxLogLine+1 {
			line = append(line, part...)
		} else if len(line) > shortenedLogLine {
			line = line[:shortenedLogLine]
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err != nil && (!errors.Is(err, io.EOF) || size == 0):
			return nil, 0, err
		}
		if err == nil {
			size--
			line = bytes.TrimSuffix(line, []byte{'\n'})
		}
		if size > maxLogLine && len(line) > shortenedLogLine {
			line = line[:shortenedLogLine]
		}
		return line, size, nil
	}
}

// parseLogLine decodes one stored line. size is its length on disk: when line
// holds less than that, what can be read from its beginning is returned with
// a note that the rest is missing.
func parseLogLine(line []byte, size int64) (LogEntry, bool) {
	if len(line) == 0 {
		return LogEntry{}, false
	}
	if int64(len(line)) >= size {
		var entry LogEntry
		return entry, json.Unmarshal(line, &entry) == nil
	}
	entry, ok := shortenedEntry(line)
	if !ok {
		return LogEntry{}, false
	}
	entry.Content += fmt.Sprintf("… [log line shortened: %d KB in total]", size>>10)
	return entry, true
}

// shortenedEntry reads the fields a cut JSON object still has, in the order
// they were written. Content may be cut itself; any other incomplete field,
// and everything after it, is left out.
func shortenedEntry(line []byte) (LogEntry, bool) {
	dec := json.NewDecoder(bytes.NewReader(line))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return LogEntry{}, false
	}
	var entry LogEntry
	for {
		t, err := dec.Token()
		if err != nil {
			return entry, true
		}
		key, ok := t.(string)
		if !ok {
			return entry, true
		}
		valueAt := dec.InputOffset()
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if key == "content" {
				entry.Content = cutJSONString(line[valueAt:])
			}
			return entry, true
		}
		field, err := json.Marshal(map[string]json.RawMessage{key: raw})
		if err != nil || json.Unmarshal(field, &entry) != nil {
			return entry, true
		}
	}
}

// cutJSONString decodes the beginning of a JSON string whose end is missing.
func cutJSONString(b []byte) string {
	i := bytes.IndexByte(b, '"')
	if i < 0 {
		return ""
	}
	b = b[i+1:]
	// Drop a character that the cut split in two.
	for n := 1; n <= utf8.UTFMax && n <= len(b); n++ {
		if c := b[len(b)-n]; utf8.RuneStart(c) {
			if c >= utf8.RuneSelf && !utf8.FullRune(b[len(b)-n:]) {
				b = b[:len(b)-n]
			}
			break
		}
	}
	// An escape is at most 6 bytes, so the cut leaves at most 5 of one.
	for n := 0; n <= 5 && n <= len(b); n++ {
		quoted := append(append([]byte{'"'}, b[:len(b)-n]...), '"')
		var s string
		if json.Unmarshal(quoted, &s) == nil {
			return s
		}
	}
	return ""
}
