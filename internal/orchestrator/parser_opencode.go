package orchestrator

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// opencodeStreamParser.parseLine parses stdout lines from `opencode run
// --format json`. Schema verified against the active upstream — github.com/sst/opencode
// (pre-2026) NOW REDIRECTS 301 → github.com/anomalyco/opencode and the
// pre-2026 opencode-ai/opencode npm package is archived. Either repo URL
// resolves; the npm `latest` tag remains opencode-ai@1.14.x. Current emitter
// is packages/opencode/src/cli/cmd/run.ts which writes JSON.stringify({
// type, timestamp, sessionID, ...data }) — a FLAT envelope, not a
// nested {part: {type: ...}} shape.
//
// Top-level "type" values seen in the wild:
//
//   - text          — assistant text chunk;       data has `part`
//   - reasoning     — chain-of-thought;           data has `part`
//   - tool_use      — tool invocation;            data has `part` (with state)
//   - step_start    — model turn boundary begin;  data has `part`
//   - step_finish   — model turn boundary end +   data has `part` (tokens, cost)
//     usage / cost
//   - error         — fatal error;                `error` is an object
//     ({name, data:{message,ref}}); legacy string form also accepted
//
// IDs: messageID and partID live INSIDE part (part.id), not at envelope
// level. The envelope only carries sessionID.
type opencodeEnvelope struct {
	Type      string        `json:"type"`
	SessionID string        `json:"sessionID,omitempty"`
	Part      *opencodePart `json:"part,omitempty"`
	// Error is deliberately json.RawMessage, not string: the real opencode
	// error envelope carries `error` as a NESTED OBJECT
	// ({name, data:{message,ref,...}}), and modelling it as a string made
	// json.Unmarshal of the WHOLE line fail — so every error fell through to
	// the plain-text branch, no "error" event fired, and streamOutput
	// synthesized a non-error terminal result that hid the cause (#1007).
	// decodeOpenCodeError handles both the object and legacy string forms.
	Error json.RawMessage `json:"error,omitempty"`
}

// opencodeErrorObject is the object form of the `error` envelope field
// observed from live opencode runs, e.g.
//
//	{"name":"APIError","data":{"message":"invalid x-api-key","statusCode":401}}
//	{"name":"UnknownError","data":{"message":"Unexpected server error...","ref":"err_..."}}
type opencodeErrorObject struct {
	Name string `json:"name"`
	// OpenCode 2 emits {type,message}; 1.x used {name,data:{message}}.
	Type    string `json:"type"`
	Message string `json:"message"`
	Data    struct {
		Message string `json:"message"`
		Ref     string `json:"ref"`
	} `json:"data"`
}

// decodeOpenCodeError renders a human-readable message from the `error`
// envelope field, accepting both the nested-object form (current opencode)
// and the legacy bare-string form. Returns "" when raw is empty. The object
// form is rendered as "Name: message (ref X)" so the operator sees the error
// class, the upstream message, and the correlation ref in one line.
func decodeOpenCodeError(raw json.RawMessage) string {
	// Never return "" from the error path: an "error"-type envelope must always
	// produce a non-empty message, or the operator sees a run marked failed
	// with no cause — the blind-failure symptom #1007 set out to remove. A null
	// / absent / empty payload (JSON null unmarshals into a string as "") maps
	// to this generic notice.
	const generic = "opencode reported an error (no detail provided)"
	if s := strings.TrimSpace(string(raw)); s == "" || s == "null" {
		return generic
	}
	// Legacy/simple string form.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if strings.TrimSpace(s) != "" {
			return s
		}
		return generic
	}
	// Current object form.
	var obj opencodeErrorObject
	if err := json.Unmarshal(raw, &obj); err == nil {
		msg := obj.Data.Message
		if msg == "" {
			msg = obj.Message
		}
		if obj.Name == "" {
			obj.Name = obj.Type
		}
		switch {
		case obj.Name != "" && msg != "":
			s = obj.Name + ": " + msg
		case msg != "":
			s = msg
		default:
			s = obj.Name
		}
		if obj.Data.Ref != "" {
			s = strings.TrimSpace(s + " (ref " + obj.Data.Ref + ")")
		}
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	// Unknown shape — surface the raw JSON rather than dropping it.
	return string(raw)
}

type opencodePart struct {
	ID       string          `json:"id,omitempty"`
	Text     string          `json:"text,omitempty"`
	ToolName string          `json:"tool,omitempty"`
	State    *opencodeState  `json:"state,omitempty"`
	Path     string          `json:"path,omitempty"`
	Tokens   json.RawMessage `json:"tokens,omitempty"`
	Cost     float64         `json:"cost,omitempty"`
	Reason   string          `json:"reason,omitempty"` // step_finish: "stop" | "tool-calls"
	Provider string          `json:"providerID,omitempty"`
	Model    string          `json:"modelID,omitempty"`
}

// opencodeTextDedup tracks the last accumulated text seen per part so the
// parser can emit only the new suffix. OpenCode `text`/`reasoning` events
// carry the part's ACCUMULATED text so far (the TUI repaints the whole part),
// not deltas — emitting each event verbatim double-appends every chunk.
//
// State is owned by an opencodeStreamParser, created per exec stream — it
// used to be a package-level global (adapters are stateless singletons), but
// a stream that ended without step_finish (the anomalyco/opencode#26855
// early-exit case) left its entries behind for the life of the process,
// silently swallowing re-emitted text on any later stream reusing the same
// session/part ids — and making the package's tests non-idempotent under
// `go test -count>1` (#1235). Keying by sessionID+partID keeps parts from
// colliding within the stream (part ids are unique per session). Entries are
// dropped at each step_finish for their session; the size cap is a backstop
// for streams that never reach a step boundary — on overflow the whole map
// resets, which at worst re-emits one full part once.
type opencodeTextDedup struct {
	mu   sync.Mutex
	seen map[string]string
}

const opencodeDedupCap = 4096

// opencodeStreamParser owns all cross-line parse state for ONE exec stream
// (one `opencode run` process). streamOutput obtains one per stream via
// opencodeAdapter.NewStreamLineParser, so dedup state begins and ends with
// the stream instead of leaking across runs through the adapter singleton.
type opencodeStreamParser struct {
	dedup     opencodeTextDedup
	deltaText bool

	// calls records the tool parts whose tool_call was already emitted, so a
	// finished tool emits its call once: never for a 1.x part that reported
	// running first, always for an OpenCode 2 part that only reports its end.
	callsMu sync.Mutex
	calls   map[string]struct{}
}

// firstCall reports whether no tool_call was emitted yet for this part, and
// records that one is now. An empty id cannot be correlated, so it always
// counts as first. The size cap mirrors the text dedup backstop.
func (p *opencodeStreamParser) firstCall(sessionID, partID string) bool {
	if partID == "" {
		return true
	}
	key := sessionID + "\x00" + partID
	p.callsMu.Lock()
	defer p.callsMu.Unlock()
	if p.calls == nil || len(p.calls) >= opencodeDedupCap {
		p.calls = make(map[string]struct{})
	}
	if _, seen := p.calls[key]; seen {
		return false
	}
	p.calls[key] = struct{}{}
	return true
}

// OpenCode 2's noninteractive renderer already subtracts previously printed
// text. Deduplicating those deltas again loses repeated words and prefixes.
func newOpenCodeV2StreamParser() *opencodeStreamParser {
	p := newOpenCodeStreamParser()
	p.deltaText = true
	return p
}

func (p *opencodeStreamParser) textChunk(sessionID, partID, text string) string {
	if p.deltaText {
		return text
	}
	return p.dedup.suffix(sessionID, partID, text)
}

func newOpenCodeStreamParser() *opencodeStreamParser {
	return &opencodeStreamParser{dedup: opencodeTextDedup{seen: make(map[string]string)}}
}

// suffix returns the not-yet-emitted portion of text for the given part. If
// text does not extend what was seen before (delta-style upstream, or a
// rewrite), it returns text verbatim so nothing is dropped.
func (d *opencodeTextDedup) suffix(sessionID, partID, text string) string {
	if partID == "" {
		return text
	}
	key := sessionID + "\x00" + partID
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.seen) >= opencodeDedupCap {
		d.seen = make(map[string]string)
	}
	prev := d.seen[key]
	d.seen[key] = text
	if prev != "" && strings.HasPrefix(text, prev) {
		return text[len(prev):]
	}
	return text
}

// clearSession drops all dedup state for a session; called on step_finish so
// long-lived processes don't accumulate part keys.
func (d *opencodeTextDedup) clearSession(sessionID string) {
	prefix := sessionID + "\x00"
	d.mu.Lock()
	defer d.mu.Unlock()
	for k := range d.seen {
		if strings.HasPrefix(k, prefix) {
			delete(d.seen, k)
		}
	}
}

type opencodeState struct {
	Metadata json.RawMessage `json:"metadata,omitempty"`
	Status   string          `json:"status,omitempty"` // pending | running | completed | error
	Input    json.RawMessage `json:"input,omitempty"`
	Output   string          `json:"output,omitempty"`
	Error    string          `json:"error,omitempty"`
}

// A completed OpenCode 2 shell part can be a background handoff.
// Only the nested shell metadata describes the process itself.
func (s *opencodeState) shellEvidence(meta map[string]any) {
	var envelope struct {
		Shell struct {
			Exit    *int   `json:"exit"`
			Status  string `json:"status"`
			Signal  string `json:"signal"`
			Timeout bool   `json:"timeout"`
			Killed  bool   `json:"killed"`
		} `json:"metadata"`
	}
	failed := s.Status == "error" || s.Error != ""
	if json.Unmarshal(s.Metadata, &envelope) != nil {
		setToolEvidence(meta, failed, false)
		return
	}
	m := envelope.Shell
	failed = failed || m.Signal != "" || m.Timeout || m.Killed
	if m.Exit != nil {
		meta["exit_code"] = *m.Exit
		failed = failed || *m.Exit != 0
	}
	if !failed && m.Status == "running" {
		meta["outcome"] = "running"
		return
	}
	setToolEvidence(meta, failed, m.Exit != nil)
}

// opencodeModelString renders the resolved model in OpenCode's own
// "provider/model" form (matches the --model flag), falling back to whichever
// half is present.
func opencodeModelString(p *opencodePart) string {
	switch {
	case p == nil:
		return ""
	case p.Provider != "" && p.Model != "":
		return p.Provider + "/" + p.Model
	case p.Model != "":
		return p.Model
	default:
		return ""
	}
}

// parseLine parses one stdout line from `opencode run --format json` (see
// the schema notes at the top of this file). It must be called with lines of
// a single stream only — accumulated-text dedup state lives on the receiver.
func (p *opencodeStreamParser) parseLine(line []byte, handler EventHandler) {
	if handler == nil {
		return
	}

	var msg opencodeEnvelope
	if err := json.Unmarshal(line, &msg); err != nil {
		handler(AgentEvent{Type: "text", Content: string(line) + "\n", Timestamp: time.Now()})
		return
	}

	switch msg.Type {
	case "text":
		// Assistant text. Events carry the part's accumulated text so far —
		// emit only the new suffix (see opencodeTextDedup).
		if msg.Part != nil && msg.Part.Text != "" {
			if chunk := p.textChunk(msg.SessionID, msg.Part.ID, msg.Part.Text); chunk != "" {
				handler(AgentEvent{Type: "text", Content: chunk, Timestamp: time.Now()})
			}
		}

	case "reasoning":
		// Chain-of-thought routes to "thinking" so the UI can render it in
		// the collapsible reasoning pane. Same accumulated-text semantics as
		// "text" parts.
		if msg.Part != nil && msg.Part.Text != "" {
			chunk := p.textChunk(msg.SessionID, msg.Part.ID, msg.Part.Text)
			if chunk == "" {
				return
			}
			handler(AgentEvent{
				Type:      "thinking",
				Content:   chunk,
				Metadata:  map[string]interface{}{"streaming": true},
				Timestamp: time.Now(),
			})
		}

	case "tool_use":
		// Tool invocation. part.id is the correlation id (NOT envelope-level).
		// OpenCode 1.x reported the lifecycle (pending/running, then
		// completed/error). OpenCode 2's `run --format json` prints one event
		// per tool, only once it has finished. The chat needs the call (name
		// and input) for its activity row and cards, so a finished tool whose
		// call was never seen emits that call first.
		if msg.Part == nil {
			return
		}
		state := msg.Part.State
		if state == nil {
			state = &opencodeState{}
		}
		terminal := state.Status == "completed" || state.Status == "error"
		first := p.firstCall(msg.SessionID, msg.Part.ID)
		if !terminal || first {
			var input any
			if len(state.Input) > 0 {
				_ = json.Unmarshal(state.Input, &input)
			}
			handler(AgentEvent{
				Type:    "tool_call",
				Content: msg.Part.ToolName,
				Metadata: map[string]interface{}{
					"tool_name": msg.Part.ToolName,
					"tool_id":   msg.Part.ID,
					"input":     input,
				},
				Timestamp: time.Now(),
			})
		}
		if !terminal {
			return
		}
		failed := state.Status == "error"
		content := state.Output
		if failed && content == "" {
			content = state.Error
		}
		meta := map[string]any{"tool_use_id": msg.Part.ID, "tool_name": msg.Part.ToolName, "status": state.Status, "error": state.Error, "is_error": failed}
		if msg.Part.ToolName == "shell" {
			state.shellEvidence(meta)
		}
		handler(AgentEvent{Type: "tool_result", Content: content, Metadata: meta, Timestamp: time.Now()})

	case "step_finish":
		// Per-turn usage envelope. Note the underscore name — older docs +
		// this codebase's previous parser assumed "step-finish" with hyphen.
		// Real upstream uses snake_case.
		if msg.Part == nil {
			return
		}
		var tokens map[string]interface{}
		if len(msg.Part.Tokens) > 0 {
			_ = json.Unmarshal(msg.Part.Tokens, &tokens)
		}
		// OpenCode has no init/bootstrap event; the resolved model rides on
		// step_finish metadata. Surface it as a system event (the shared
		// Accumulator captures the first one → run record + Crow's Nest).
		// Repeats on later steps are harmless: first capture wins.
		if model := opencodeModelString(msg.Part); model != "" {
			handler(AgentEvent{
				Type:    "system",
				Content: "init",
				Metadata: map[string]interface{}{
					"subtype":    "init",
					"model":      model,
					"session_id": msg.SessionID,
				},
				Timestamp: time.Now(),
			})
		}
		// Map usage into the keys the shared ParseResultUsage consumer reads
		// (total_cost_usd + usage.input_tokens/output_tokens — same contract
		// the Claude adapter emits). The raw OpenCode tokens map is kept for
		// fidelity (reasoning + cache breakdown).
		usage := map[string]interface{}{}
		if v, ok := tokens["input"]; ok {
			usage["input_tokens"] = v
		}
		if v, ok := tokens["output"]; ok {
			usage["output_tokens"] = v
		}
		if n := opencodeStepContextTokens(tokens); n > 0 {
			handler(contextUsageEvent(n, ContextUsageScopeCall))
		}
		handler(AgentEvent{
			Type: "result",
			Metadata: map[string]interface{}{
				"subtype":        "step_finish",
				"reason":         msg.Part.Reason,
				"total_cost_usd": msg.Part.Cost,
				"usage":          usage,
				"tokens":         tokens,
				"provider":       msg.Part.Provider,
				"model":          opencodeModelString(msg.Part),
				"is_error":       false,
			},
			Timestamp: time.Now(),
		})
		// Step boundary: previous parts won't stream further updates.
		p.dedup.clearSession(msg.SessionID)

	case "step_start":
		// Quiet — boundary marker only.
		return

	case "error":
		// Fatal error envelope. `error` is a nested object in current
		// opencode ({name, data:{message,ref}}); decodeOpenCodeError also
		// accepts the legacy string form (#1007).
		handler(AgentEvent{
			Type:      "error",
			Content:   decodeOpenCodeError(msg.Error),
			Timestamp: time.Now(),
		})

	case "retry":
		// OpenCode 2.x retry progress: {"type":"retry","attempt","nextRetryAt",
		// "error"}. It used to fall into the default branch below, which kept
		// only the subtype and dropped attempt and nextRetryAt. Keep the
		// system event (journal, legacy status line) with the fields, then
		// emit the normalised model_retry (B3).
		now := time.Now()
		retry := opencodeModelRetry(line, now)
		meta := map[string]interface{}{
			"subtype":    "retry",
			"session_id": msg.SessionID,
			"attempt":    retry.Attempt,
		}
		if !retry.RetryAt.IsZero() {
			meta["next_retry_at"] = retry.RetryAt.UTC().Format(time.RFC3339Nano)
		}
		if retry.Message != "" {
			meta["error"] = retry.Message
		}
		handler(AgentEvent{Type: "system", Content: "retry", Metadata: meta, Timestamp: now})
		handler(retry.Event(now))

	default:
		// Forward-compat: unknown top-level type preserved as system meta so
		// the journal sees it without polluting chat. Examples we may see in
		// future: session.idle, message.completed.
		handler(AgentEvent{
			Type:    "system",
			Content: msg.Type,
			Metadata: map[string]interface{}{
				"subtype":    msg.Type,
				"session_id": msg.SessionID,
			},
			Timestamp: time.Now(),
		})
	}
}
