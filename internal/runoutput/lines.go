package runoutput

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Line is untrusted, unsanitized workload output. It must pass through the
// adapter and run-scoped scrubber before entering a journal or UI. Sequence
// and Index identify the line deterministically within an immutable record log.
type Line struct {
	Sequence uint64
	Index    uint32
	Stream   string
	Data     []byte
	cut      bool // the capture ended the workload before this line was whole
	// of a note about dropped output: the last whole line that is missing
	missing *lineKey
}

// lineKey orders the lines of a run. No record has as many lines as noteIndex,
// so a note never shares the key of a line: a history that holds the line already
// would refuse the note as changed content.
type lineKey struct {
	sequence uint64
	index    uint32
}

const noteIndex = 1 << 31

func (k lineKey) reaches(other lineKey) bool {
	return k.sequence > other.sequence || k.sequence == other.sequence && k.index >= other.index
}

func (l Line) key() lineKey { return lineKey{l.Sequence, l.Index} }

// needed reports whether a reader that has everything up to last lacks the line.
func (l Line) needed(last lineKey) bool {
	if l.missing != nil {
		return !last.reaches(*l.missing)
	}
	return !last.reaches(l.key())
}

// TornJSON reports the beginning of a structured message whose rest was never
// captured. A parser would take it for plain text and show it to a person.
func (l Line) TornJSON() bool {
	data := bytes.TrimSpace(l.Data)
	return l.cut && len(data) > 0 && data[0] == '{' && !json.Valid(data)
}

// LineDecoder reconstructs separate stdout/stderr lines from a log starting
// at sequence 1. After reconnect, replay the prefix to reconstruct pending
// bytes and parser state; do not resume at an arbitrary record boundary.
// It never flushes on reader EOF: only a validated exit record ends a stream.
// A callback failure poisons the decoder; start a fresh replay on retry.
type LineDecoder struct {
	max      int
	emit     func(Line) error
	pending  map[string][]byte
	skip     map[string]bool // streams whose next bytes end a line that was dropped
	sequence uint64
	last     lineKey // of the newest line that was emitted
	complete bool
	failure  error
}

func NewLineDecoder(maxLineBytes int, emit func(Line) error) (*LineDecoder, error) {
	if maxLineBytes < 1 || maxLineBytes > 16*1024*1024 || emit == nil {
		return nil, errors.New("invalid retained line decoder configuration")
	}
	return &LineDecoder{max: maxLineBytes, emit: emit, pending: map[string][]byte{"stdout": nil, "stderr": nil}}, nil
}

func (d *LineDecoder) Complete() bool { return d.complete }

func (d *LineDecoder) Push(record Record) (err error) {
	if d.failure != nil {
		return d.failure
	}
	defer func() {
		if err != nil {
			d.failure = err
		}
	}()
	if record.Kind == droppedKind && !d.complete && record.Sequence > d.sequence {
		return d.pushDropped(record)
	}
	if d.complete || record.Sequence != d.sequence+1 {
		return errors.New("retained record out of sequence")
	}
	if record.Sequence == 1 && record.Kind != "accepted" {
		return errors.New("retained log missing acceptance")
	}
	var index uint32
	emit := func(stream string, data []byte) error {
		line := Line{Sequence: record.Sequence, Index: index, Stream: stream, Data: bytes.Clone(data), cut: record.Kind == "exit" && record.Reason != "exited"}
		index++
		d.last = line.key()
		return d.emit(line)
	}
	// The line began in dropped output. It keeps its number, and the note stands
	// before the record, so that the lines after it keep theirs.
	torn := func(stream string) error {
		d.skip[stream] = false
		index++
		note := uint32(noteIndex + 1)
		if stream == "stderr" {
			note++
		}
		return d.emit(Line{Sequence: record.Sequence - 1, Index: note, Stream: "stderr", Data: []byte(tornNote)})
	}
	switch record.Kind {
	case "accepted":
		if record.Sequence != 1 || len(record.Data) != 0 || record.Stream != "" || record.Reason != "" || record.ExitCode != 0 || record.CompletedAt != "" {
			return errors.New("invalid retained acceptance")
		}
	case "output":
		if record.Sequence == 1 || (record.Stream != "stdout" && record.Stream != "stderr") || len(record.Data) == 0 || len(record.Data) > chunkBytes || record.ExitCode != 0 || record.Reason != "" || record.CompletedAt != "" {
			return errors.New("invalid retained output")
		}
		// Scan each bounded input fragment before copying; a long line cannot
		// allocate an unbounded buffer even when its newline is far away.
		remaining := record.Data
		if d.skip[record.Stream] {
			_, rest, ended := bytes.Cut(remaining, []byte{'\n'})
			remaining = rest
			if ended {
				if err = torn(record.Stream); err != nil {
					return err
				}
			}
		}
		for len(remaining) > 0 {
			n := bytes.IndexByte(remaining, '\n')
			end := len(remaining)
			if n >= 0 {
				end = n
			}
			if len(d.pending[record.Stream])+end > d.max {
				return errors.New("retained output line exceeds limit")
			}
			d.pending[record.Stream] = append(d.pending[record.Stream], remaining[:end]...)
			if n < 0 {
				break
			}
			if err = emit(record.Stream, d.pending[record.Stream]); err != nil {
				return err
			}
			d.pending[record.Stream] = nil
			remaining = remaining[n+1:]
		}
	case "exit":
		snapshot := Snapshot{Version: 1, Sequence: record.Sequence, Complete: true, Result: &Result{ExitCode: record.ExitCode, Reason: record.Reason, CompletedAt: record.CompletedAt}}
		if len(record.Data) != 0 || record.Stream != "" {
			return errors.New("invalid retained exit payload")
		}
		if err = snapshot.Validate(); err != nil {
			return err
		}
		// The notes stand before the record, so they go first. The lines are
		// numbered as if nothing was dropped: stdout, then stderr.
		first, lost := index, map[string]bool{}
		for _, stream := range []string{"stdout", "stderr"} {
			if lost[stream] = d.skip[stream]; lost[stream] {
				if err = torn(stream); err != nil {
					return err
				}
			}
		}
		index = first
		for _, stream := range []string{"stdout", "stderr"} {
			if lost[stream] {
				index++
			}
			if len(d.pending[stream]) > 0 {
				if err = emit(stream, d.pending[stream]); err != nil {
					return err
				}
				d.pending[stream] = nil
			}
		}
		d.complete = true
	default:
		return errors.New("unknown retained record kind")
	}
	d.sequence = record.Sequence
	return nil
}

// pushDropped goes on after output that was dropped before this reader saw it.
// The note goes out as stderr, which no parser takes for the agent's words, and
// only to a reader that lacks a whole line. A line across the cut has its own.
func (d *LineDecoder) pushDropped(record Record) error {
	if !validDropped(record) {
		return errors.New("invalid retained cut")
	}
	d.pending = map[string][]byte{"stdout": nil, "stderr": nil}
	d.skip = map[string]bool{}
	for _, stream := range tornStreams(record) {
		d.skip[stream] = true
	}
	d.sequence = record.Sequence
	missing := lineKey{record.LineSequence, record.LineIndex}
	note := Line{Sequence: record.Sequence, Index: noteIndex, Stream: "stderr", Data: []byte(droppedNote), missing: &missing}
	if missing.sequence == 0 || !note.needed(d.last) {
		return nil
	}
	d.last = note.key()
	return d.emit(note)
}
