package orchestrator

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// parseCodexStreamJSON parses one stdout line from `codex exec --json`. Schema
// is the envelope-and-item model used by the Rust port (codex-rs/exec/src/),
// NOT the Agents-SDK style we initially assumed. Reference:
// developers.openai.com/codex/noninteractive + cli/reference.
//
// Top-level event types (discriminator: "type"):
//
//   - thread.started      — session bootstrap; thread_id (NOT session_id!)
//   - turn.started        — turn boundary begin (no payload)
//   - turn.completed      — turn end + usage:
//     { input_tokens, cached_input_tokens,
//     output_tokens, reasoning_output_tokens }
//     (reasoning_output_tokens added v0.124.0)
//   - turn.failed         — turn error envelope
//   - item.started        — generic item begin
//   - item.updated        — item delta (e.g. text streaming)
//   - item.completed      — item finalised
//   - error               — CLI / model error
//
// Items carry their own discriminator in `item.type`:
//
//   - agent_message       — assistant text  → text events
//   - reasoning           — chain-of-thought → thinking events
//   - command_execution   — shell exec      → tool_call(shell) + tool_result
//   - file_change         — write/edit      → tool_call(file_edit) + tool_result
//   - mcp_tool_call       — MCP server call → tool_call + tool_result
//   - web_search          — web search tool → tool_call + tool_result
//   - plan_update         — plan/todo edit  → system meta event
type codexEnvelope struct {
	Type     string          `json:"type"`
	ThreadID string          `json:"thread_id,omitempty"`
	Item     *codexItem      `json:"item,omitempty"`
	Usage    json.RawMessage `json:"usage,omitempty"`
	Error    json.RawMessage `json:"error,omitempty"`
	Message  string          `json:"message,omitempty"`
	Model    string          `json:"model,omitempty"`
}

// codexItem is the nested payload for item.* events. Field names verified
// against codex-rs/exec/src/exec_events.rs (May 2026). Several fields the
// pre-fix parser assumed do not exist in real upstream output:
//   - command_execution emits `aggregated_output` + `exit_code` (NOT `output`)
//   - mcp_tool_call    emits `server` + `tool` + `arguments` + `result`
//     (NOT `name` + `args`)
//   - error item       emits `message` for the error text
type codexItem struct {
	ID   string `json:"id,omitempty"`
	Type string `json:"type,omitempty"`

	// agent_message / reasoning
	Text  string `json:"text,omitempty"`
	Delta string `json:"delta,omitempty"`

	// command_execution
	Command          string `json:"command,omitempty"`
	AggregatedOutput string `json:"aggregated_output,omitempty"`
	ExitCode         *int   `json:"exit_code,omitempty"`
	Status           string `json:"status,omitempty"`

	// file_change. `path` is the shape of older builds.
	Path    string            `json:"path,omitempty"`
	Changes []codexFileChange `json:"changes,omitempty"`

	// web_search
	Query  json.RawMessage `json:"query,omitempty"`
	Action json.RawMessage `json:"action,omitempty"`

	// mcp_tool_call — canonical field names from codex-rs upstream
	Server    string          `json:"server,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`

	Error json.RawMessage `json:"error,omitempty"`

	// error item
	Message string `json:"message,omitempty"`

	// web_search / generic args fallback (some Codex builds use `args`)
	Args json.RawMessage `json:"args,omitempty"`

	// todo_list
	Items json.RawMessage `json:"items,omitempty"`

	// collab_tool_call (multi-agent peer handoff)
	SenderThreadID    string          `json:"sender_thread_id,omitempty"`
	ReceiverThreadIDs json.RawMessage `json:"receiver_thread_ids,omitempty"`
	Prompt            string          `json:"prompt,omitempty"`
	AgentsStates      json.RawMessage `json:"agents_states,omitempty"`
}

type codexFileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind,omitempty"`
}

func parseCodexStreamJSON(line []byte, handler EventHandler) {
	if handler == nil {
		return
	}

	var msg codexEnvelope
	if err := json.Unmarshal(line, &msg); err != nil {
		// stdout and stderr can be multiplexed. Only agent_message is an answer.
		codexDiagnosticEvent(line, handler)
		return
	}

	switch msg.Type {
	case "thread.started":
		handler(AgentEvent{
			Type:    "system",
			Content: "init",
			Metadata: map[string]interface{}{
				"subtype":   "init",
				"thread_id": msg.ThreadID,
				"model":     msg.Model,
			},
			Timestamp: time.Now(),
		})

	case "turn.started":
		// Quiet — no payload. Could surface as a "system" tick but it would
		// flood the journal on long runs. Drop silently.
		return

	case "turn.completed":
		// Terminal envelope per turn (a Codex run can have many turns when
		// chaining tool calls). Carries the usage block with token counts —
		// Paymaster reads this. Note cached_input_tokens (cache hit savings)
		// and reasoning_output_tokens (o1/o3 thinking tokens, billed
		// separately).
		var usage map[string]interface{}
		if len(msg.Usage) > 0 {
			_ = json.Unmarshal(msg.Usage, &usage)
		}
		if tokens := usageInt(usage["input_tokens"]); tokens > 0 {
			handler(contextUsageEvent(tokens, ContextUsageScopeTurn))
		}
		handler(AgentEvent{
			Type: "result",
			Metadata: map[string]interface{}{
				"subtype":        "turn.completed",
				"codex_terminal": usage != nil,
				"usage":          usage,
				"is_error":       false,
			},
			Timestamp: time.Now(),
		})

	case "turn.failed":
		var usage map[string]interface{}
		if len(msg.Usage) > 0 {
			_ = json.Unmarshal(msg.Usage, &usage)
		}
		handler(AgentEvent{
			Type:    "result",
			Content: codexErrorMessage(msg),
			Metadata: map[string]interface{}{
				"subtype":  "turn.failed",
				"usage":    usage,
				"is_error": true,
			},
			Timestamp: time.Now(),
		})

	case "item.started", "item.updated", "item.completed":
		if msg.Item == nil {
			return
		}
		handleCodexItem(msg.Type, msg.Item, handler)

	case "error":
		detail := codexErrorMessage(msg)
		if isCodexReconnectProgress(line, msg.Message) {
			// Codex exec emits retry progress as an error with a message and
			// no retry code. A failed turn has its own structured event. Keep
			// progress visible and require a later turn.completed.
			handler(AgentEvent{Type: "system", Content: detail,
				Metadata: map[string]interface{}{"subtype": codexReconnectSubtype}, Timestamp: time.Now()})
			if retry, ok := codexModelRetry(msg.Message); ok {
				// B3: Codex says only "n/m"; no delay and usually no status.
				handler(retry.Event(time.Now()))
			}
			return
		}
		handler(AgentEvent{
			Type:      "error",
			Content:   detail,
			Timestamp: time.Now(),
		})

	default:
		return
	}
}

const codexReconnectSubtype = "codex_reconnecting"

var codexReconnectPattern = regexp.MustCompile(`^Reconnecting(?:\.\.\.|…)[[:space:]]+([1-9][0-9]*)/([1-9][0-9]*)(?:[[:space:]]+\(.+\))?$`)

func isCodexReconnectProgress(line []byte, message string) bool {
	var fields map[string]json.RawMessage
	if json.Unmarshal(line, &fields) != nil || len(fields) != 2 || fields["type"] == nil || fields["message"] == nil {
		return false
	}
	parts := codexReconnectPattern.FindStringSubmatch(strings.TrimSpace(message))
	if parts == nil {
		return false
	}
	attempt, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	limit, err := strconv.Atoi(parts[2])
	return err == nil && attempt <= limit
}

func codexErrorMessage(msg codexEnvelope) string {
	detail := codexErrorDetail(msg.Error, msg.Message)
	if message := codexDiagnosis(codexDiagnostic(strings.ToLower(detail))); message != "" {
		return message
	}
	if detail != "" {
		return detail
	}
	return "Codex run failed"
}

func codexErrorDetail(raw json.RawMessage, fallback string) string {
	var plain string
	if json.Unmarshal(raw, &plain) == nil && plain != "" {
		return plain
	}
	var nested struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &nested) == nil && nested.Message != "" {
		return nested.Message
	}
	return fallback
}

// handleCodexItem fans the nested item out by item.type, mapping each into
// the AgentEvent kinds the chat UI / Crow's Nest already understand.
func handleCodexItem(envelopeType string, item *codexItem, handler EventHandler) {
	switch item.Type {
	case "agent_message":
		// Streaming: item.updated with delta; item.completed with full text.
		// We emit per-update so the UI can render token-by-token. The final
		// completed event carries the assembled text — emit only if no
		// updates preceded it (heuristic: delta empty + text present).
		body := item.Delta
		if body == "" && envelopeType == "item.completed" {
			body = item.Text
		}
		if body != "" {
			handler(AgentEvent{Type: "text", Content: body, Timestamp: time.Now()})
		}

	case "reasoning":
		// o1/o3 chain-of-thought. Surfaces as "thinking" so the UI can render
		// it in the collapsible reasoning pane.
		body := item.Delta
		if body == "" && envelopeType == "item.completed" {
			body = item.Text
		}
		if body != "" {
			handler(AgentEvent{
				Type:      "thinking",
				Content:   body,
				Metadata:  map[string]interface{}{"streaming": envelopeType == "item.updated"},
				Timestamp: time.Now(),
			})
		}

	case "command_execution":
		// Shell command. item.started → tool_call, item.completed → tool_result.
		// Output lives in `aggregated_output` (NOT `output`) per upstream
		// codex-rs schema; the previous parser silently produced empty
		// tool_result content for every shell call.
		switch envelopeType {
		case "item.started":
			handler(AgentEvent{
				Type:    "tool_call",
				Content: "shell",
				Metadata: map[string]interface{}{
					"tool_name":  "shell",
					"codex_tool": true,
					"tool_id":    item.ID,
					"input":      map[string]interface{}{"command": item.Command},
				},
				Timestamp: time.Now(),
			})
		case "item.completed":
			handler(codexToolResult(item))
		}

	case "file_change":
		// The call and its result are both reported at completion, so a build
		// that sends no item.started still yields a complete pair.
		if envelopeType == "item.completed" {
			changes := item.Changes
			if len(changes) == 0 && item.Path != "" {
				changes = []codexFileChange{{Path: item.Path}}
			}
			handler(codexFileChangeCall(item.ID, changes, time.Now()))
			handler(codexToolResult(item))
		}

	case "mcp_tool_call":
		// MCP-routed tool call. Upstream emits separate `server` + `tool`
		// fields (NOT a combined `name`); we render them as "server.tool" for
		// the chat UI display name. Arguments live in `arguments` (NOT `args`)
		// and the response in `result` (NOT `output`). The previous parser's
		// field assumptions were inherited from the (different) tool.call
		// shape and silently dropped both directions.
		toolDisplay := item.Tool
		if item.Server != "" {
			toolDisplay = item.Server + "." + item.Tool
		}
		switch envelopeType {
		case "item.started":
			raw := item.Arguments
			if len(raw) == 0 {
				raw = item.Args
			}
			var input any
			if len(raw) > 0 {
				// Retry identity must preserve integers beyond float64 precision.
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.UseNumber()
				_ = decoder.Decode(&input)
			}
			handler(AgentEvent{
				Type:    "tool_call",
				Content: toolDisplay,
				Metadata: map[string]interface{}{
					"tool_name":  toolDisplay,
					"codex_tool": true,
					"tool_id":    item.ID,
					"input":      input,
					"transport":  "mcp",
					"mcp_server": item.Server,
					"mcp_tool":   item.Tool,
				},
				Timestamp: time.Now(),
			})
		case "item.completed":
			handler(codexToolResult(item))
		}

	case "todo_list":
		// Codex's plan/todo emit. Surface as system meta so the UI can render
		// it in the timeline without hijacking chat. Items shape is
		// `[{text, completed}]` per upstream.
		var items any
		if len(item.Items) > 0 {
			_ = json.Unmarshal(item.Items, &items)
		}
		handler(AgentEvent{
			Type:    "system",
			Content: "todo_list",
			Metadata: map[string]interface{}{
				"subtype": "todo_list",
				"items":   items,
			},
			Timestamp: time.Now(),
		})

	case "collab_tool_call":
		// Multi-agent peer handoff (Codex SDK's parallel agent feature).
		// Crewship's peer-orchestration would benefit from rendering this
		// in Crow's Nest, but for now just preserve the metadata.
		var receivers, agentStates any
		if len(item.ReceiverThreadIDs) > 0 {
			_ = json.Unmarshal(item.ReceiverThreadIDs, &receivers)
		}
		if len(item.AgentsStates) > 0 {
			_ = json.Unmarshal(item.AgentsStates, &agentStates)
		}
		handler(AgentEvent{
			Type:    "system",
			Content: "collab_tool_call",
			Metadata: map[string]interface{}{
				"subtype":             "collab_tool_call",
				"tool":                item.Tool,
				"sender_thread_id":    item.SenderThreadID,
				"receiver_thread_ids": receivers,
				"prompt":              item.Prompt,
				"agents_states":       agentStates,
				"status":              item.Status,
			},
			Timestamp: time.Now(),
		})

	case "error":
		if codexDiagnostic(strings.ToLower(item.Message)) != "" {
			codexDiagnosticEvent([]byte(item.Message), handler)
			return
		}
		// Item-level error envelope (NOT the top-level "type":"error"). Codex
		// emits these for non-fatal warnings like backpressure or transient
		// upstream failures inside a turn. Classifying as a hard error would
		// mis-fail otherwise-healthy runs (issue #19689) — surface as warning
		// so the UI shows it but the orchestrator doesn't bail.
		handler(AgentEvent{
			Type:    "system",
			Content: item.Message,
			Metadata: map[string]interface{}{
				"subtype": "warning",
				"item_id": item.ID,
			},
			Timestamp: time.Now(),
		})

	case "web_search":
		switch envelopeType {
		case "item.started":
			var input any
			queries := codexSearchQueries(item)
			if len(queries) == 1 {
				input = map[string]any{"query": queries[0]}
			} else if len(queries) > 1 {
				input = map[string]any{"queries": queries}
			}
			handler(AgentEvent{
				Type:    "tool_call",
				Content: "web_search",
				Metadata: map[string]interface{}{
					"tool_name":  "web_search",
					"codex_tool": true,
					"tool_id":    item.ID,
					"input":      input,
				},
				Timestamp: time.Now(),
			})
		case "item.completed":
			handler(codexToolResult(item))
		}

	case "plan_update":
		// Plan / todo edits — surface as a system event so they show up in the
		// timeline without hijacking the chat.
		handler(AgentEvent{
			Type:    "system",
			Content: "plan_update",
			Metadata: map[string]interface{}{
				"subtype": "plan_update",
				"text":    item.Text,
			},
			Timestamp: time.Now(),
		})

	default:
		// Unknown item.type — preserve in journal.
		handler(AgentEvent{
			Type:    "system",
			Content: item.Type,
			Metadata: map[string]interface{}{
				"subtype":       item.Type,
				"envelope_type": envelopeType,
			},
			Timestamp: time.Now(),
		})
	}
}

func codexFileChangeCall(id string, changes []codexFileChange, at time.Time) AgentEvent {
	input := map[string]interface{}{}
	if len(changes) > 0 {
		input["path"] = changes[0].Path
	}
	if len(changes) > 1 {
		input["changes"] = changes
	}
	return AgentEvent{
		Type:    "tool_call",
		Content: "file_edit",
		Metadata: map[string]interface{}{
			"tool_name":  "file_edit",
			"codex_tool": true,
			"tool_id":    id,
			"input":      input,
		},
		Timestamp: at,
	}
}

// codexMCPErrorText returns what the MCP tool or its server reported, bounded
// for the chat.
func codexMCPErrorText(item *codexItem) string {
	text := strings.TrimSpace(codexErrorDetail(item.Error, item.Message))
	if text == "" {
		var result struct {
			Content json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(item.Result, &result)
		var parts []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(result.Content, &text) != nil && json.Unmarshal(result.Content, &parts) == nil {
			var lines []string
			for _, part := range parts {
				if part.Text != "" {
					lines = append(lines, part.Text)
				}
			}
			text = strings.Join(lines, "\n")
		}
		text = strings.TrimSpace(text)
	}
	text, _ = truncateBytes(text, codexToolErrorMax)
	return text
}

// Codex can supply the query only at completion. Extract it independently
// on each event, keeping URLs, page patterns and arbitrary args out of chat.
func codexSearchQueries(item *codexItem) []string {
	var action struct {
		Type    string   `json:"type"`
		Query   string   `json:"query"`
		Queries []string `json:"queries"`
	}
	if len(item.Action) > 0 && string(item.Action) != "null" {
		if json.Unmarshal(item.Action, &action) != nil || action.Type != "search" {
			return nil
		}
	}
	var direct string
	if json.Unmarshal(item.Query, &direct) == nil && strings.TrimSpace(direct) != "" {
		return []string{direct}
	}
	if strings.TrimSpace(action.Query) != "" {
		return []string{action.Query}
	}
	queries := action.Queries[:0]
	for _, q := range action.Queries {
		if strings.TrimSpace(q) != "" {
			queries = append(queries, q)
		}
	}
	if len(queries) > 0 {
		return queries
	}
	var args struct {
		Query string `json:"query"`
	}
	if json.Unmarshal(item.Args, &args) == nil && strings.TrimSpace(args.Query) != "" {
		return []string{args.Query}
	}
	return nil
}

// Keep tool content on the existing tool channel for scanning and rendering.
// Only bounded classifications are eligible for the run journal.
func codexToolResult(item *codexItem) AgentEvent {
	meta := map[string]any{"tool_use_id": item.ID, "codex_tool": true}
	if item.Type == "web_search" {
		meta["tool_name"] = "web_search"
	}
	body := item.AggregatedOutput
	cause := ""
	var flags struct {
		Error bool `json:"isError"`
		Snake bool `json:"is_error"`
	}
	known := false
	failed := len(item.Error) > 0 && string(item.Error) != "null"
	switch item.Type {
	case "file_change":
		cause = "patch_failed"
		lines := make([]string, 0, len(item.Changes))
		for _, change := range item.Changes {
			lines = append(lines, strings.TrimSpace(change.Kind+" "+change.Path))
		}
		body = strings.Join(lines, "\n")
	case "web_search":
		// The item has no outcome field. Codex sends it when the search ended.
		known = true
		body = ""
		if queries := codexSearchQueries(item); len(queries) > 0 {
			body = "Searched: " + strings.Join(queries, "\nSearched: ")
		}
	case "mcp_tool_call":
		meta["transport"] = "mcp"
		cause = "mcp_call_failed"
		if len(item.Result) > 0 && string(item.Result) != "null" {
			known = true
			if json.Unmarshal(item.Result, &body) != nil {
				body = string(item.Result)
			}
			_ = json.Unmarshal(item.Result, &flags)
			if flags.Error || flags.Snake {
				failed = true
				cause = "mcp_tool_error"
			}
		}
	default:
		if item.ExitCode != nil {
			known = true
			meta["exit_code"] = *item.ExitCode
			failed = failed || *item.ExitCode != 0
		}
	}
	status := strings.ToLower(item.Status)
	switch status {
	case "completed", "success", "succeeded":
		// A shell item can finish without reporting a process exit. Only
		// an explicit zero exit can prove a blocked command recovered.
		if item.Type != "command_execution" {
			known = true
		}
	case "":
	default:
		failed = true
	}
	diagnostic := codexDiagnostic(strings.ToLower(codexErrorDetail(item.Error, item.Message)))
	if codexPatchReasons[diagnostic] != "" && item.Type != "file_change" {
		diagnostic = "" // another tool's own wording, not a Codex decision
	}
	if diagnostic == "" && item.Type == "command_execution" && (failed || !known) {
		diagnostic = codexCommandDiagnostic(body)
	}
	switch {
	case status == "declined" || status == "denied" || status == "rejected":
		status = "denied"
		if item.Type == "file_change" {
			cause = "patch_denied"
		}
	case codexPatchReasons[diagnostic] != "":
		status, cause = "denied", diagnostic
	case diagnostic != "":
		status = diagnostic
	case failed:
		status = "failed"
	case !known:
		status = "unknown"
	default:
		status = "completed"
	}
	if status != "failed" && (status != "denied" || codexDiagnosis(cause) == "") {
		cause = ""
	}
	if message := codexDiagnosis(cause); message != "" {
		body = message
	} else if message := codexDiagnosis(status); message != "" {
		body = message
	} else if status == "failed" {
		body = "Codex tool call failed."
		if message := codexToolCause(cause); message != "" {
			body = message
		}
		if text := codexMCPErrorText(item); item.Type == "mcp_tool_call" && text != "" {
			body = text
		}
	} else if status == "unknown" {
		body = "Codex did not report a tool outcome."
	}
	meta["outcome"] = status
	if cause != "" {
		meta["cause"] = cause
	}
	if status == "denied" {
		meta["denied"] = true
	}
	if status == "completed" && (item.Status == "success" || item.Status == "succeeded") {
		status = item.Status
	}
	meta["status"] = status
	meta["is_error"] = meta["outcome"] != "completed"
	return AgentEvent{Type: "tool_result", Content: body, Metadata: meta, Timestamp: time.Now()}
}
