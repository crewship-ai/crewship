package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"
)

// transcriptIndex is what the readers need to know about a transcript before
// reading it: its revision (non-empty rows) and its supersede rows. A
// transcript is append-only, so the index is kept per chat and extended by
// reading only the bytes appended since; a transcript that shrank, or was
// replaced (a restore), is read again from the start.
type transcriptIndex struct {
	file    os.FileInfo
	size    int64 // bytes indexed: always the end of a complete row
	modTime time.Time
	rows    int64
	sup     map[string]Supersession
	// last holds the indexed bytes just before size. A file rewritten in
	// place (same inode, now longer) no longer has them there and is read
	// again from the start.
	last []byte
}

const indexFingerprint = 64

// indexStats counts the bytes the index read, for tests.
type indexStats struct{ bytesRead int64 }

// transcriptIndexFor returns the index of an open transcript, current to its
// end. A partial last row (an append in progress) counts toward the returned
// revision but is not cached.
func (s *Store) transcriptIndexFor(ctx context.Context, sessionID string, f *os.File) (rows int64, sup map[string]Supersession, err error) {
	info, err := f.Stat()
	if err != nil {
		return 0, nil, err
	}
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if s.indexes == nil {
		s.indexes = map[string]*transcriptIndex{}
	}
	idx := s.indexes[sessionID]
	if idx == nil || !os.SameFile(idx.file, info) || info.Size() < idx.size ||
		(info.Size() == idx.size && !info.ModTime().Equal(idx.modTime)) {
		idx = &transcriptIndex{file: info}
	}
	if info.Size() == idx.size {
		return idx.rows, idx.sup, nil
	}
	if len(idx.last) > 0 {
		seen := make([]byte, len(idx.last))
		if _, err := f.ReadAt(seen, idx.size-int64(len(idx.last))); err != nil || !bytes.Equal(seen, idx.last) {
			idx = &transcriptIndex{file: info}
		}
	}

	tail := make([]byte, info.Size()-idx.size)
	n, err := f.ReadAt(tail, idx.size)
	if err != nil && err != io.EOF {
		return 0, nil, fmt.Errorf("read %s: %w", sessionID, err)
	}
	tail = tail[:n]
	s.indexStats.bytesRead += int64(n)

	complete := bytes.LastIndexByte(tail, '\n') + 1
	next := &transcriptIndex{file: info, size: idx.size + int64(complete), modTime: info.ModTime(), rows: idx.rows, sup: idx.sup, last: idx.last}
	if err := next.add(ctx, tail[:complete]); err != nil {
		return 0, nil, err
	}
	if complete > 0 {
		next.last = append(append([]byte(nil), idx.last...), tail[:complete]...)
		if len(next.last) > indexFingerprint {
			next.last = next.last[len(next.last)-indexFingerprint:]
		}
	}
	s.indexes[sessionID] = next
	rows, sup = next.rows, next.sup
	if partial := bytes.TrimRight(tail[complete:], "\r"); len(partial) > 0 {
		rows++
		if row, ok := supersedeRow(partial); ok {
			sup = withSupersession(cloneSupersessions(sup), row)
		}
	}
	return rows, sup, nil
}

// add indexes complete rows. The supersession map is copied on its first
// change, so maps handed out earlier never change under their readers.
func (idx *transcriptIndex) add(ctx context.Context, data []byte) error {
	copied := false
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := bytes.IndexByte(data, '\n')
		line := data
		if end >= 0 {
			line, data = data[:end], data[end+1:]
		} else {
			data = nil
		}
		line = bytes.TrimRight(line, "\r")
		if len(line) == 0 {
			continue
		}
		idx.rows++
		row, ok := supersedeRow(line)
		if !ok {
			continue
		}
		if !copied {
			idx.sup = cloneSupersessions(idx.sup)
			copied = true
		}
		idx.sup = withSupersession(idx.sup, row)
	}
	return nil
}

func supersedeRow(line []byte) (Message, bool) {
	if !bytes.Contains(line, supersedeMarker) {
		return Message{}, false
	}
	var row Message
	if json.Unmarshal(line, &row) != nil || row.Record != RecordSupersede || row.Supersede == nil {
		return Message{}, false
	}
	return row, true
}

func cloneSupersessions(in map[string]Supersession) map[string]Supersession {
	out := make(map[string]Supersession, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}

// withSupersession records a supersede row; the first replacement of a
// message wins, as in supersessionsIn.
func withSupersession(out map[string]Supersession, row Message) map[string]Supersession {
	for _, id := range row.Supersede.MessageIDs {
		if _, seen := out[id]; seen {
			continue
		}
		out[id] = Supersession{
			At:          row.Timestamp,
			Reason:      row.Supersede.Reason,
			RecordID:    row.ID,
			ByRunID:     row.Supersede.ByRunID,
			ByMessageID: row.Supersede.ByMessageID,
		}
	}
	return out
}
