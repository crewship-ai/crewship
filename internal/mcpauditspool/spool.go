// Package mcpauditspool is the on-disk contract of the sidecar MCP gateway
// audit spool (credentials PRD §13 D8), shared by the writer (the sidecar,
// internal/sidecar) and the reader that drains it before crewshipd stops or
// removes a crew container (the container provider and internal/api).
//
// The spool is JSON lines in the sidecar's private state directory: a record
// line {"rec":{...}} is appended (fsync) before the record is queued for
// delivery, and an ack line {"ack":"<event_id>/<phase>"} after crewshipd
// accepted it. Records without an ack are still owed to crewshipd.
//
// The state directory is on the crew container's /tmp, a tmpfs: it survives a
// sidecar restart but not a container stop, so whatever is pending must be
// read out while the container still runs.
package mcpauditspool

import (
	"bufio"
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
)

const (
	// StateDirEnv overrides the state directory. Production does not set it.
	StateDirEnv = "CREWSHIP_SIDECAR_STATE_DIR"
	// DefaultStateDir is the state directory inside the crew container,
	// created 0700 by the sidecar UID (1002) under the sticky /tmp.
	DefaultStateDir = "/tmp/crewship-sidecar-state"
	// MaxLineBytes bounds one spool line on both sides.
	MaxLineBytes = 1 << 20
	// MaxRecordBytes is the largest audit record crewshipd accepts (the
	// audit endpoint and the drain). The sidecar clamps every record to fit.
	MaxRecordBytes = 16 << 10
	// MaxSpoolBytes is the largest spool the drain reads. The sidecar
	// compacts the spool so it stays well below this; a larger one refuses a
	// voluntary stop rather than losing the records.
	MaxSpoolBytes = 32 << 20
)

// FileName is the spool's file name for one crew.
func FileName(crewID string) string {
	return "mcp-gateway-audit." + SafeName(crewID) + ".jsonl"
}

// Path joins the state directory and FileName; an empty dir means
// DefaultStateDir.
func Path(dir, crewID string) string {
	if dir == "" {
		dir = DefaultStateDir
	}
	return filepath.Join(dir, FileName(crewID))
}

// SafeName maps an identifier onto a file-name-safe component.
func SafeName(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	var b strings.Builder
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "unnamed"
	}
	return b.String()
}

type line struct {
	Rec json.RawMessage `json:"rec,omitempty"`
	Ack string          `json:"ack,omitempty"`
}

type recKey struct {
	EventID string `json:"event_id"`
	Phase   string `json:"phase"`
}

// Pending returns the raw JSON of every record in spool that has no ack, in
// spool order. Unparseable lines (a torn final line from a killed process) and
// records without an event id are skipped; the caller validates the rest as it
// would any record received over the audit endpoint.
func Pending(spool []byte) []json.RawMessage {
	type entry struct {
		key string
		raw json.RawMessage
	}
	acked := map[string]bool{}
	var recs []entry
	sc := bufio.NewScanner(bytes.NewReader(spool))
	sc.Buffer(make([]byte, 64<<10), MaxLineBytes)
	for sc.Scan() {
		var l line
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		if l.Ack != "" {
			acked[l.Ack] = true
			continue
		}
		if len(l.Rec) == 0 {
			continue
		}
		var k recKey
		if json.Unmarshal(l.Rec, &k) != nil || k.EventID == "" {
			continue
		}
		recs = append(recs, entry{key: k.EventID + "/" + k.Phase, raw: append(json.RawMessage(nil), l.Rec...)})
	}
	var out []json.RawMessage
	for _, r := range recs {
		if !acked[r.key] {
			out = append(out, r.raw)
		}
	}
	return out
}
