package conversation

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// Role identifies the sender of a conversation message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleSystem    Role = "system"
	RoleTool      Role = "tool"
)

// Part is one ordered segment of a multi-part assistant turn — a run of text,
// a thinking block, a tool call, a tool result, or an image. It is the
// persisted, assembled form of the normalized orchestrator.AgentEvent stream:
// every CLI adapter funnels its
// native output through that one normalized vocabulary, so Part is
// adapter-neutral by construction. Storing the ordered parts lets a reload
// render a turn EXACTLY as it streamed (thinking + tools + interleaved text),
// not just a flattened text blob.
//
// Type uses the same vocabulary as orchestrator.AgentEvent.Type and the
// frontend TurnPart.type, deliberately: one canonical schema shared by the
// live WebSocket stream, the history API, and the renderer, so live and
// reloaded turns are indistinguishable. Known types: "text", "thinking",
// "tool_call", "tool_result", "image". Unknown/transport events
// (status/system/result/error) are NOT parts.
//
// Fields are additive and JSON-omitempty so the schema can grow without
// breaking older JSONL lines; never remove a field, only add.
type Part struct {
	Type     string `json:"type"`
	Content  string `json:"content,omitempty"`
	ToolName string `json:"tool_name,omitempty"`
	ToolID   string `json:"tool_id,omitempty"` // correlates a tool_call with its tool_result
	Metadata any    `json:"metadata,omitempty"`
}

// Message represents a single message in a chat conversation, including
// role, content, and optional tool call metadata.
//
// Content remains the flattened plain text of the turn (used for keyword
// search and prompt-context recall); Parts carries the ordered structured
// segments for faithful re-rendering. Legacy messages written before the
// parts model have a non-empty Content and an empty Parts — NormalizedParts
// bridges that gap so they still render.
type Message struct {
	ID          string    `json:"id"`
	RunID       string    `json:"run_id,omitempty"`
	ChatID      string    `json:"session_id"`
	AgentID     string    `json:"agent_id,omitempty"`
	Role        Role      `json:"role"`
	Content     string    `json:"content"`
	Parts       []Part    `json:"parts,omitempty"`
	RunResults  []Part    `json:"run_results,omitempty"`
	ToolName    string    `json:"tool_name,omitempty"`
	ToolSummary string    `json:"tool_summary,omitempty"`
	Metadata    any       `json:"metadata,omitempty"`
	Timestamp   time.Time `json:"ts"`

	// Author attribution for multi-user group chats. AuthorUserID identifies
	// which human wrote a user message so a shared transcript can show per-turn
	// authorship (avatar/name). Empty for agent/system turns and for legacy
	// messages written before group chat — those fall back to Role.
	AuthorUserID string `json:"author_user_id,omitempty"`

	// NativeCraftInstruction marks a human message that was recorded for an
	// explicit native Craft task and started no run. Only the bridge sets it.
	// Task admission binds nothing else, and every read except ReadTranscript
	// leaves it out, so the instruction reaches the strict task run and no
	// ordinary one.
	NativeCraftInstruction bool `json:"native_craft_instruction,omitempty"`

	// Record marks a control row rather than a message (see RecordSupersede).
	// Only Store writes control rows; every reader consumes them and never
	// returns them as messages.
	Record    string           `json:"record,omitempty"`
	Supersede *SupersedeRecord `json:"supersede,omitempty"`

	// Superseded is set by readers that return older versions
	// (ReadTranscriptView with versions). It is a projection of a later
	// supersede row and is never written.
	Superseded *Supersession `json:"superseded,omitempty"`
}

// NormalizedParts returns the message's structured parts for rendering. When
// Parts is populated (messages written under the parts model) it is returned
// verbatim. For legacy messages that predate the parts model — Content only,
// no Parts — it synthesizes a single text part from Content so old
// conversations render instead of appearing blank. A message with neither
// Parts nor Content yields nil.
func (m Message) NormalizedParts() []Part {
	if len(m.Parts) > 0 {
		return m.Parts
	}
	if m.Content != "" {
		return []Part{{Type: "text", Content: m.Content}}
	}
	return nil
}

// PartAccumulator assembles a normalized orchestrator.AgentEvent stream into an
// ordered []Part for persistence. It coalesces consecutive text deltas into one
// text part and consecutive thinking deltas into one thinking part (the stream
// arrives token-by-token under --include-partial-messages, but we persist the
// assembled block, never per-token rows). Tool calls and tool results each
// become their own part and, critically, BREAK the current text/thinking run —
// so any text that follows tool activity starts a fresh part rather than
// appending to the bubble above the tools.
//
// It is intentionally pure and adapter-agnostic: feed it the normalized event
// (type, content, metadata) that every CLI adapter emits and it produces the
// same parts regardless of which CLI ran.
type PartAccumulator struct {
	parts   []Part
	results []Part
	// open tracks the index of the current coalescing part (-1 when none),
	// and openType its type, so consecutive same-type deltas append in place.
	open     int
	openType string
	text     strings.Builder // content of the open part: one append per delta, not one copy
}

// NewPartAccumulator returns an empty accumulator ready for Add.
func NewPartAccumulator() *PartAccumulator {
	return &PartAccumulator{open: -1}
}

// metaString reads a string field from the normalized event metadata, which
// adapters emit as map[string]any. Missing/!string yields "".
func metaString(metadata any, key string) string {
	m, ok := metadata.(map[string]any)
	if !ok {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// Add folds one normalized event into the accumulator. Content-bearing types
// (text, thinking, tool_call, tool_result, image) become parts; transport and
// telemetry events (status, system, result, error, …) are ignored.
func (a *PartAccumulator) Add(eventType, content string, metadata any) {
	switch eventType {
	case "text", "thinking":
		// Coalesce into the open part of the same type, else open a new one.
		if a.open >= 0 && a.openType == eventType {
			a.text.WriteString(content)
			return
		}
		a.closeRun()
		a.text.WriteString(content)
		a.parts = append(a.parts, Part{Type: eventType, Content: content})
		a.open = len(a.parts) - 1
		a.openType = eventType
	case "tool_call":
		a.parts = append(a.parts, Part{
			Type:     "tool_call",
			Content:  content,
			ToolName: metaString(metadata, "tool_name"),
			ToolID:   metaString(metadata, "tool_id"),
			Metadata: metadata,
		})
		a.closeRun()
	case "tool_result":
		toolID := metaString(metadata, "tool_use_id")
		if toolID == "" {
			toolID = metaString(metadata, "tool_id")
		}
		a.parts = append(a.parts, Part{
			Type:     "tool_result",
			Content:  content,
			ToolID:   toolID,
			Metadata: metadata,
		})
		a.closeRun()
	case "image":
		a.parts = append(a.parts, Part{Type: "image", Content: content, Metadata: metadata})
		a.closeRun()
	case "result":
		a.results = append(a.results, Part{Type: eventType, Content: content, Metadata: metadata})
	default:
		// status / system / result / error and any future transport event:
		// not conversation content, never persisted as a part.
	}
}

// closeRun ends the current text/thinking coalescing run so the next text or
// thinking delta opens a fresh part. This is what segments text-after-tools
// into its own bubble.
func (a *PartAccumulator) closeRun() {
	a.settle()
	a.text = strings.Builder{}
	a.open = -1
	a.openType = ""
}

// settle gives the open part the text collected for it.
func (a *PartAccumulator) settle() {
	if a.openType != "" {
		a.parts[a.open].Content = a.text.String()
	}
}

// Parts returns the assembled ordered parts. Safe to call once at end of turn.
func (a *PartAccumulator) Parts() []Part {
	a.settle()
	return a.parts
}

// Results carries non-rendered terminal envelopes alongside the chat parts.
func (a *PartAccumulator) Results() []Part {
	return a.results
}

// SearchHit is a single conversation_messages row returned by Search,
// ranked by FTS5 BM25 (best match first). It carries the source session
// and timestamp so a caller can follow up by reading the full session
// JSONL via Read.
type SearchHit struct {
	ID          string    `json:"id"`
	RunID       string    `json:"run_id,omitempty"`
	SessionID   string    `json:"session_id"`
	AgentID     string    `json:"agent_id"`
	Role        Role      `json:"role"`
	Content     string    `json:"content"`
	ToolSummary string    `json:"tool_summary,omitempty"`
	Timestamp   time.Time `json:"ts"`
}

// Store persists chat conversation messages as JSONL files, one file per
// session. When a *sql.DB is wired (Option WithDB), Append also dual-writes
// a row into conversation_messages so Search can do cross-session keyword
// recall. The JSONL files remain the durable source of truth; the DB row is
// a searchable mirror that can be rebuilt from JSONL if ever needed.
type Store struct {
	basePath string
	logger   *slog.Logger
	mu       sync.Mutex
	files    map[string]*os.File
	// A failed sync keeps the original descriptor for retry, never for a new append.
	pendingClose map[string]bool
	// unsavedFrom marks where a record begins that was reported as not saved
	// but could not be taken back; settleTail removes it.
	unsavedFrom map[string]int64
	db          *sql.DB
	// write appends one record; tests replace it to fill the disk mid-write.
	write func(*os.File, []byte) (int, error)
	// truncate takes a failed record back; tests make it fail.
	truncate func(*os.File, int64) error

	// indexes caches each transcript's revision and supersede rows
	// (transcript_index.go), extended by the bytes appended since.
	indexMu    sync.Mutex
	indexes    map[string]*transcriptIndex
	indexStats indexStats
}

// Option configures a Store at construction time. Variadic so the common
// JSONL-only callers (tests, code paths without a DB) keep the
// NewStore(basePath, logger) signature unchanged.
type Option func(*Store)

// WithDB enables the searchable conversation_messages mirror. When set,
// Append dual-writes each message to the DB and Search becomes usable.
// When unset (nil db), the Store is JSONL-only and Search returns an
// error explaining the mirror is not configured.
func WithDB(db *sql.DB) Option {
	return func(s *Store) { s.db = db }
}

// NewStore creates a conversation Store that writes session files under
// basePath. Pass WithDB to also enable the searchable DB mirror.
func NewStore(basePath string, logger *slog.Logger, opts ...Option) *Store {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Store{
		basePath: basePath,
		logger:   logger,
		files:    make(map[string]*os.File),
		write:    (*os.File).Write,
		truncate: (*os.File).Truncate,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Bound stored turns and use the same limit when reading them. Streamed
// tool activity can make a complete turn much larger than one tool response.
const maxMessageBytes = 16 * 1024 * 1024

var ErrMessageTooLarge = errors.New("conversation message exceeds storage limit")

func newMessageScanner(reader io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMessageBytes+2)
	return scanner
}

// Append writes a message to the session's JSONL file, creating it if needed.
func (s *Store) Append(ctx context.Context, sessionID string, msg Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := validateID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID: %w", err)
	}

	if msg.Record != "" || msg.Supersede != nil {
		return fmt.Errorf("append: control rows are written by Supersede")
	}
	msg.Superseded = nil
	if msg.Timestamp.IsZero() {
		msg.Timestamp = time.Now().UTC()
	}
	msg.ChatID = sessionID

	data, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("marshal message: %w", err)
	}
	if len(data) > maxMessageBytes {
		return ErrMessageTooLarge
	}
	data = append(data, '\n')

	if err := s.appendJSONL(sessionID, data); err != nil {
		return err
	}

	// Dual-write the searchable mirror. The JSONL above is the durable
	// source of truth — if the mirror write fails we log and continue
	// rather than failing the whole Append, so a transient DB hiccup
	// never loses a chat turn. A row missing from the mirror only means
	// that one turn is not keyword-searchable; the JSONL still has it.
	if s.db != nil {
		if err := s.appendMirror(ctx, sessionID, msg); err != nil {
			s.logger.Warn("conversation search mirror write failed",
				"error", err, "session_id", sessionID, "message_id", msg.ID)
		}
	}
	return nil
}

// SyncSession commits the triggering transcript before a run admission can
// reference it. Unlike periodic Flush, errors must prevent execution.
func (s *Store) SyncSession(ctx context.Context, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[sessionID]
	if s.pendingClose[sessionID] {
		if err := s.syncAndCloseSession(sessionID); err != nil {
			return err
		}
		f = nil
	}
	if f == nil {
		// Restore closes cached descriptors. A different chat's existing transcript
		// still needs its durability barrier; never create missing history here.
		root, err := os.OpenRoot(s.basePath)
		if err != nil {
			return fmt.Errorf("open conversation storage: %w", err)
		}
		defer root.Close()
		f, err = root.OpenFile("conversations/"+sessionID+".jsonl", os.O_WRONLY, 0)
		if err != nil {
			return fmt.Errorf("open existing conversation session: %w", err)
		}
		defer func() {
			// A failed sync transfers ownership to the retry barrier.
			if s.files[sessionID] != f {
				_ = f.Close()
			}
		}()
	}
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat conversation session: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("conversation session has no appended message")
	}
	return s.syncSessionFile(sessionID, f)
}

// appendJSONL serializes file handles only. Never hold this mutex while
// acquiring a database connection: restore publishes under its DB transaction
// and must be able to fence JSONL writers without a Store-to-DB lock cycle.
func (s *Store) appendJSONL(sessionID string, data []byte) error {
	if err := validateID(sessionID); err != nil {
		return fmt.Errorf("invalid session ID: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pendingClose[sessionID] {
		if err := s.syncAndCloseSession(sessionID); err != nil {
			return err
		}
	}
	f, ok := s.files[sessionID]
	if !ok {
		// The configured store base is trusted. Keep every transcript path below
		// its opened root, including when an existing directory/file is a symlink.
		if err := os.MkdirAll(s.basePath, 0750); err != nil {
			return fmt.Errorf("create conversation storage: %w", err)
		}
		root, err := os.OpenRoot(s.basePath)
		if err != nil {
			return fmt.Errorf("open conversation storage: %w", err)
		}
		defer root.Close()
		if err := root.MkdirAll("conversations", 0750); err != nil {
			return fmt.Errorf("create conversation dir: %w", err)
		}
		f, err = root.OpenFile("conversations/"+sessionID+".jsonl", os.O_APPEND|os.O_CREATE|os.O_RDWR, 0640)
		if err != nil {
			return fmt.Errorf("open conversation file: %w", err)
		}
		s.files[sessionID] = f
		if err := s.settleTail(root, sessionID, f); err != nil {
			return errors.Join(err, s.syncAndCloseSession(sessionID))
		}
	}

	// A short earlier write may have left even a valid JSON object without
	// its line terminator. Appending here would silently join two records.
	size, err := completeJSONLSize(f)
	if err != nil {
		return errors.Join(err, s.syncAndCloseSession(sessionID))
	}
	if n, err := s.write(f, data); err != nil {
		err = fmt.Errorf("write message: %w", err)
		if n > 0 {
			// A disk that filled up mid-record: take the fragment back, or the
			// check above refuses every later message of this chat, also once
			// there is room again. The caller reports this one as not saved.
			// If even that fails, the next open sets it aside.
			if terr := s.truncate(f, size); terr != nil {
				if s.unsavedFrom == nil {
					s.unsavedFrom = make(map[string]int64)
				}
				s.unsavedFrom[sessionID] = size
				err = errors.Join(err, fmt.Errorf("remove incomplete message: %w", terr))
			}
		}
		return errors.Join(err, s.syncAndCloseSession(sessionID))
	}
	return nil
}

// completeJSONLSize returns the length of a newline-terminated snapshot.
// An empty regular file has no records and is safe to append to.
func completeJSONLSize(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("conversation transcript is not a regular file")
	}
	n := info.Size()
	if n == 0 {
		return 0, nil
	}
	var tail [1]byte
	if _, err := f.ReadAt(tail[:], n-1); err != nil {
		return 0, err
	}
	if tail[0] != '\n' {
		return 0, errors.New("conversation transcript ends with an incomplete JSONL record")
	}
	return n, nil
}

// appendMirror inserts the searchable row. Triggers (migration v111) keep
// conversation_messages_fts in sync, so this is a single INSERT.
func (s *Store) appendMirror(ctx context.Context, sessionID string, msg Message) error {
	return appendMirror(ctx, s.db, sessionID, msg)
}

func appendMirror(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, sessionID string, msg Message) error {
	var authorUserID any
	if msg.AuthorUserID != "" {
		authorUserID = msg.AuthorUserID
	}
	_, err := db.ExecContext(ctx,
		`INSERT INTO conversation_messages (id, session_id, agent_id, role, content, tool_summary, ts, author_user_id, run_id, native_craft_instruction)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, sessionID, msg.AgentID, string(msg.Role), msg.Content, msg.ToolSummary,
		msg.Timestamp.UTC().Format("2006-01-02T15:04:05.000Z"), authorUserID, msg.RunID, msg.NativeCraftInstruction,
	)
	if err != nil {
		return fmt.Errorf("insert mirror row: %w", err)
	}
	return nil
}

// fts5Phrase wraps the user's free-text search in FTS5 phrase quotes so
// operators like NEAR / OR / * inside the input don't change the query's
// meaning. Internal double quotes are doubled to escape them per the FTS5
// grammar. Returns empty when the input is whitespace. Copied from the
// journal package's helper of the same name (internal/journal/queries.go)
// so the two search surfaces neutralise operators identically.
func fts5Phrase(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	escaped := strings.ReplaceAll(s, `"`, `""`)
	return `"` + escaped + `"`
}

// Search runs a BM25 keyword search over an agent's conversation messages
// and returns up to limit hits, best match first. The agent_id filter is
// ALWAYS applied so an agent can never see another agent's history — it is
// the isolation boundary, not an optional narrowing. The query is wrapped
// via fts5Phrase so FTS5 operators in user input are treated as literal
// text. A whitespace-only or empty query, or an unconfigured mirror, is an
// error rather than an unbounded scan.
//
// It is SearchAgents over a one-element set; see search_multi.go for the
// query itself, which both scopes share so they can never drift.
func (s *Store) Search(ctx context.Context, agentID, query string, limit int) ([]SearchHit, error) {
	return s.SearchAgents(ctx, []string{agentID}, query, limit)
}

// Read returns messages from a session's JSONL file with optional pagination.
// Like every read here except ReadTranscript, it leaves out native Craft
// instructions: those reach the strict task run and the people who may read the
// transcript, and no prompt, memory or other reader built on this store.
func (s *Store) Read(ctx context.Context, sessionID string, offset, limit int) ([]Message, error) {
	return s.read(ctx, sessionID, offset, limit, historyRead)
}

// ReadTranscript returns a session's whole transcript, native Craft
// instructions included. Only a caller that has already applied the chat
// audience and shows the result to that person may use it.
func (s *Store) ReadTranscript(ctx context.Context, sessionID string) ([]Message, error) {
	return s.read(ctx, sessionID, 0, 0, transcriptRead)
}

// ReadTranscriptForRecovery requires a complete JSONL snapshot before a caller
// can confirm a saved message or treat its absence as grounds for replay.
// A last record cut short by a crash is settled first (settleTail).
func (s *Store) ReadTranscriptForRecovery(ctx context.Context, sessionID string) ([]Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateID(sessionID); err != nil {
		return nil, fmt.Errorf("invalid session ID: %w", err)
	}
	if err := s.settleClosedTail(sessionID); err != nil {
		return nil, err
	}
	return s.read(ctx, sessionID, 0, 0, recoveryRead)
}

type readMode uint8

const (
	historyRead readMode = iota
	transcriptRead
	recoveryRead
)

func (s *Store) read(ctx context.Context, sessionID string, offset, limit int, mode readMode) ([]Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := validateID(sessionID); err != nil {
		return nil, fmt.Errorf("invalid session ID: %w", err)
	}

	// Replaced messages (an older answer after "Answer again", an edited
	// message) are not part of the conversation any reader here serves.
	f, superseded, err := s.openSupersessions(ctx, sessionID)
	if err != nil || f == nil {
		return nil, err
	}
	defer f.Close()

	var messages []Message
	var source io.Reader = f
	if mode == recoveryRead {
		n, err := completeJSONLSize(f)
		if err != nil {
			return nil, err
		}
		source = io.NewSectionReader(f, 0, n)
	}
	scanner := newMessageScanner(source)

	eligible := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		var msg Message
		if err := json.Unmarshal(line, &msg); err != nil {
			if mode == recoveryRead {
				return nil, fmt.Errorf("invalid conversation record: %w", err)
			}
			continue
		}
		if (msg.NativeCraftInstruction && mode == historyRead) || msg.Record != "" {
			continue
		}
		if _, replaced := superseded[msg.ID]; replaced {
			continue
		}
		// Offset counts what this reader can get, the same as limit, so
		// consecutive pages neither repeat nor skip a message.
		if eligible++; eligible <= offset {
			continue
		}
		messages = append(messages, msg)

		if limit > 0 && len(messages) >= limit {
			break
		}
	}

	return messages, scanner.Err()
}

// ReadTail returns the newest maxMessages messages of a session,
// oldest-first within that window. Unlike Read(offset, limit) — which
// returns the HEAD (oldest) slice — ReadTail keeps a bounded ring buffer
// while streaming the JSONL, so peak memory is O(maxMessages) rather than
// O(file size). A full conversation can grow to hundreds of thousands of
// turns; loading it whole just to keep the recent window is wasteful and,
// at the extreme, a memory hazard. maxMessages <= 0 means "no cap" and
// behaves like a full read. A missing session file returns (nil, nil).
func (s *Store) ReadTail(ctx context.Context, sessionID string, maxMessages int) ([]Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateID(sessionID); err != nil {
		return nil, fmt.Errorf("invalid session ID: %w", err)
	}

	// The first pass collects supersede rows so the window below is filled
	// with messages the conversation still has: an older answer replaced by
	// "Answer again", or an edited message, must never reach a prompt.
	f, superseded, err := s.openSupersessions(ctx, sessionID)
	if err != nil || f == nil {
		return nil, err
	}
	defer f.Close()

	scanner := newMessageScanner(f)

	// ring holds at most maxMessages entries; head is the index of the
	// oldest retained message. Once full we overwrite the oldest, so the
	// buffer always holds the most recent window seen so far.
	var ring []Message
	head := 0
	count := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg Message
		if err := json.Unmarshal(line, &msg); err != nil || msg.NativeCraftInstruction || msg.Record != "" {
			continue
		}
		if _, replaced := superseded[msg.ID]; replaced {
			continue
		}
		if maxMessages <= 0 {
			ring = append(ring, msg)
			continue
		}
		if len(ring) < maxMessages {
			ring = append(ring, msg)
		} else {
			ring[head] = msg
			head = (head + 1) % maxMessages
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if maxMessages <= 0 || count <= maxMessages {
		return ring, nil
	}

	// Unroll the ring into chronological order starting at head.
	out := make([]Message, 0, len(ring))
	for i := 0; i < len(ring); i++ {
		out = append(out, ring[(head+i)%len(ring)])
	}
	return out, nil
}

// Flush fsyncs every open session file. Append keeps one handle per
// session and writes through it, which reaches the page cache but not
// stable storage — so without this the "the JSONL above is the durable
// source of truth" contract Append documents was not actually true of
// any turn still sitting in cache (#1999). Mirrors
// logcollector.Writer.Flush.
func (s *Store) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, f := range s.files {
		var err error
		if s.pendingClose[id] {
			err = s.syncAndCloseSession(id)
		} else {
			err = s.syncSessionFile(id, f)
		}
		if err != nil {
			s.logger.Error("cannot sync conversation transcript", "session_id", id, "error", err)
		}
	}
}

// Close fsyncs and then closes all open session file handles. The Sync
// is what makes Close a durability boundary rather than just a handle
// release: closing an fd does not flush the page cache, so a session's
// last turns could be lost to a power failure that arrived after the
// user saw them ACKed.
func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, f := range s.files {
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			s.logger.Error("cannot sync and close conversation transcript", "session_id", key, "error", err)
		}
		delete(s.files, key)
		delete(s.pendingClose, key)
	}
}

// syncSessionFile runs under mu. If sync fails, a later barrier can
// retry on the same inode, even if the pathname subsequently changes.
func (s *Store) syncSessionFile(id string, f *os.File) error {
	if err := f.Sync(); err != nil {
		if s.pendingClose == nil {
			s.pendingClose = make(map[string]bool)
		}
		s.pendingClose[id] = true
		s.files[id] = f
		return fmt.Errorf("sync conversation transcript: %w", err)
	}
	return nil
}

func (s *Store) syncAndCloseSession(id string) error {
	f := s.files[id]
	if err := s.syncSessionFile(id, f); err != nil {
		return err
	}
	delete(s.pendingClose, id)
	delete(s.files, id)
	return f.Close()
}

func validateID(s string) error {
	if s == "" || strings.ContainsAny(s, "/\\") || strings.Contains(s, "..") {
		return fmt.Errorf("invalid ID: %q", s)
	}
	return nil
}

// SnapshotTranscripts briefly fences file writes while backup pins read
// descriptors and sizes. It leaves cached append descriptors open and does
// not fsync: the snapshot reads the same page-cache bytes written by Append.
func (s *Store) SnapshotTranscripts(ctx context.Context) (func(), error) {
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	return s.mu.Unlock, nil
}

// LockTranscripts fences append writers through restore publication and commit.
// Closing cached append descriptors prevents restored files from
// leaving subsequent messages on an unlinked inode. Call release exactly once.
func (s *Store) LockTranscripts(ctx context.Context) (func(), error) {
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	var closeErr error
	for id := range s.files {
		closeErr = errors.Join(closeErr, s.syncAndCloseSession(id))
	}
	if closeErr != nil {
		s.mu.Unlock()
		return nil, closeErr
	}
	s.unsavedFrom = nil // The files may be replaced; the offsets are of the old ones.
	return s.mu.Unlock, nil
}
