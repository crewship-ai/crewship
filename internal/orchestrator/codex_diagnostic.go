package orchestrator

import (
	"crypto/sha256"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	codexNamespace = "Codex could not create its own sandbox namespace in the crew container. Tool-enabled Codex (CODING, FULL) runs without it, inside the crew container; this run still asked for it, as the MINIMAL profile's read-only mode does. Give the agent the CODING or FULL profile, or check that the server runs the current Crewship version."
	codexApproval  = "Codex could not obtain approval for a tool call."
	codexProxy     = "Codex could not connect through the proxy."

	codexPatchDenied   = "Codex was not allowed to make this file change."
	codexPatchReadOnly = "Codex was not allowed to change files because this run is read-only. The MINIMAL tool profile is read-only; give the agent the CODING or FULL profile if it should edit files."
	codexPatchOutside  = "Codex was not allowed to change a file outside its working directory."

	// Causes of ordinary tool failures. The agent sees them and can work
	// around them, so they never fail the run.
	codexPatchFailed   = "The file change could not be applied."
	codexMCPToolError  = "The MCP tool reported an error."
	codexMCPCallFailed = "The MCP tool call failed."
)

// codexToolErrorMax bounds an MCP error shown in the chat, in bytes.
const codexToolErrorMax = 4096

// The refusals Codex reports only in its log: it rejects such a patch before
// it opens a file_change item.
const codexPatchRejected = "patch rejected: "

var codexPatchReasons = map[string]string{
	"patch_read_only": "writing is blocked by read-only sandbox",
	"patch_outside":   "writing outside of the project",
	"patch_denied":    "not allowed",
}

func codexPatchDiagnostic(line string) string {
	reason, ok := strings.CutPrefix(strings.TrimPrefix(line, "error="), codexPatchRejected)
	if !ok {
		return ""
	}
	for _, kind := range []string{"patch_read_only", "patch_outside"} {
		if strings.HasPrefix(reason, codexPatchReasons[kind]) {
			return kind
		}
	}
	return "patch_denied"
}

// Allow only a diagnostic at the start of a line, optionally preceded by
// the Codex logger's timestamp, severity and module path.
var codexLogPrefix = regexp.MustCompile(`^(?:[0-9]{4}-[0-9]{2}-[0-9]{2}t[0-9:.+-]+z?\s+)?(?:error|warn|warning):?\s+(?:codex[_a-z0-9]*(?:::[_a-z0-9]+)*:\s+)?`)

func codexDiagnostic(lower string) string {
	line := codexLogPrefix.ReplaceAllString(strings.TrimSpace(lower), "")
	// Only the first line is Codex's own. A tool's server writes the causes
	// listed below it, and those must not pass for a Codex decision.
	line, _, _ = strings.Cut(line, "\n")
	line = strings.TrimSpace(line)
	if kind := codexPatchDiagnostic(line); kind != "" {
		return kind
	}
	switch {
	case strings.HasPrefix(line, "bwrap:") && strings.Contains(line, "namespace") && (strings.Contains(line, "not permitted") || strings.Contains(line, "no permissions") || strings.Contains(line, "failed") || strings.Contains(line, "denied") || strings.Contains(line, "can't create")):
		return "namespace"
	case line == "proxy error" || strings.HasPrefix(line, "proxy error:") || strings.HasPrefix(line, "proxy connect failed") || strings.HasPrefix(line, "failed to connect to proxy"):
		return "proxy"
	}
	for _, prefix := range []string{
		"mcp tool call requires approval, but approval policy is never",
		"approval request failed", "approval request denied", "approval denied",
		"approval was denied", "approval rejected", "user rejected", "rejected by user", "user declined",
	} {
		if line == prefix || strings.HasPrefix(line, prefix+":") || strings.HasPrefix(line, prefix+" ") {
			return "denied"
		}
	}
	return ""
}

// Arbitrary program output cannot establish an approval decision. Preserve
// only standalone sandbox and proxy diagnostics on a failed shell command.
func codexCommandDiagnostic(output string) string {
	line := strings.ToLower(strings.TrimSpace(output))
	if strings.ContainsAny(line, "\r\n") {
		return ""
	}
	switch kind := codexDiagnostic(line); kind {
	case "namespace", "proxy":
		return kind
	}
	return ""
}

func codexDiagnosis(kind string) string {
	switch kind {
	case "namespace":
		return codexNamespace
	case "proxy":
		return codexProxy
	case "denied":
		return codexApproval
	case "patch_denied":
		return codexPatchDenied
	case "patch_read_only":
		return codexPatchReadOnly
	case "patch_outside":
		return codexPatchOutside
	}
	return ""
}

// codexToolCause names a cause for the run journal. It returns constant text
// only: the journal never stores what a tool or server wrote.
func codexToolCause(kind string) string {
	switch kind {
	case "patch_denied", "patch_read_only", "patch_outside":
		return codexDiagnosis(kind)
	case "patch_failed":
		return codexPatchFailed
	case "mcp_tool_error":
		return codexMCPToolError
	case "mcp_call_failed":
		return codexMCPCallFailed
	}
	return ""
}

func codexDiagnosticEvent(line []byte, handler EventHandler) {
	lower := strings.ToLower(string(line))
	kind := codexDiagnostic(lower)
	message := codexDiagnosis(kind)
	if _, patch := codexPatchReasons[kind]; patch {
		// No item carries this refusal, so record the call here.
		now := time.Now()
		id := "codex-patch-" + strconv.FormatInt(now.UnixNano(), 36)
		handler(codexFileChangeCall(id, nil, now))
		handler(AgentEvent{Type: "tool_result", Content: message, Metadata: map[string]any{
			"tool_use_id": id, "codex_tool": true, "is_error": true, "denied": true,
			"outcome": "denied", "status": "denied", "cause": kind,
		}, Timestamp: now})
		return
	}
	if message == "" {
		if !strings.Contains(lower, "human approval") {
			return
		}
		message = "Codex requires human approval"
	}
	handler(AgentEvent{Type: "system", Content: message, Metadata: map[string]any{"subtype": "warning", "codex_diagnostic": kind}, Timestamp: time.Now()})
}

// A blocked operation requires a successful retry of the same tool and
// arguments followed by a valid turn completion. Ordinary command failures
// remain tool-local. Keep only a digest for correlation, never journal it.
type codexAttempt struct {
	key [32]byte
	// Only a denial already present at start may be cleared by this attempt.
	// Each new denial replaces the pointer, even if its kind is unchanged.
	retryOf *codexBlock
}

type codexBlock struct{ kind string }

type codexBlocks struct {
	active        map[string]codexAttempt
	diagnosticID  string
	blocked       map[[32]byte]*codexBlock
	unpaired      string
	needsTerminal bool
}

func (b *codexBlocks) observe(e AgentEvent) {
	m := metaMap(e)
	if e.Type == "system" {
		if kind, _ := m["codex_diagnostic"].(string); codexDiagnosis(kind) != "" {
			if len(b.active) == 1 {
				for id, attempt := range b.active {
					b.diagnosticID = id
					b.blocked[attempt.key] = &codexBlock{kind: kind}
				}
			} else {
				b.unpaired = kind
			}
			b.needsTerminal = true
		}
		return
	}
	if e.Type == "result" && m["subtype"] == "turn.completed" && m["codex_terminal"] == true {
		b.needsTerminal = false
		return
	}
	// Codex reports no outcome for a web search, only that it ended. A missing
	// end says nothing about whether the turn was blocked.
	if m["codex_tool"] != true || m["tool_name"] == "web_search" {
		return
	}
	switch e.Type {
	case "tool_call":
		if b.active == nil {
			b.active = make(map[string]codexAttempt)
			b.blocked = make(map[[32]byte]*codexBlock)
		}
		id, _ := m["tool_id"].(string)
		if id == "" || len(b.active) >= RunAgentSpanMaxPerStep {
			return
		}
		data, _ := json.Marshal([]any{m["transport"], m["tool_name"], m["mcp_server"], m["mcp_tool"], m["input"]})
		key := sha256.Sum256(data)
		b.active[id] = codexAttempt{key: key, retryOf: b.blocked[key]}
	case "tool_result":
		id, _ := m["tool_use_id"].(string)
		attempt, paired := b.active[id]
		delete(b.active, id)
		kind, _ := m["outcome"].(string)
		if cause, _ := m["cause"].(string); codexDiagnosis(cause) != "" {
			kind = cause
		}
		if id != "" && id == b.diagnosticID {
			b.diagnosticID = ""
			if codexDiagnosis(kind) == "" {
				return
			}
		}
		if codexDiagnosis(kind) != "" {
			if paired {
				b.blocked[attempt.key] = &codexBlock{kind: kind}
			} else {
				b.unpaired = kind
			}
			b.needsTerminal = true
		} else if paired && kind == "completed" && attempt.retryOf != nil && b.blocked[attempt.key] == attempt.retryOf {
			delete(b.blocked, attempt.key)
			b.needsTerminal = true
		}
	}
}

func (b *codexBlocks) failure() string {
	if b.unpaired != "" {
		return codexDiagnosis(b.unpaired)
	}
	for _, candidate := range []string{"namespace", "denied", "patch_read_only", "patch_outside", "patch_denied", "proxy"} {
		for _, block := range b.blocked {
			if block.kind == candidate {
				return codexDiagnosis(candidate)
			}
		}
	}
	if len(b.active) > 0 {
		return "Codex did not report a tool result."
	}
	if b.needsTerminal {
		return "Codex retry did not reach turn.completed."
	}
	return ""
}

// Protected capture separates streams. Pass only constant, non-JSON markers
// through the line reader, so stderr cannot inject a tool or terminal event.
func codexStderrMarker(adapter string, line []byte) []byte {
	if adapter != "CODEX_CLI" || json.Valid(line) {
		return nil
	}
	kind := codexDiagnostic(strings.ToLower(string(line)))
	if reason, ok := codexPatchReasons[kind]; ok {
		return []byte(codexPatchRejected + reason)
	}
	switch kind {
	case "namespace":
		return []byte("bwrap: creating namespace failed")
	case "denied":
		return []byte("approval request failed")
	case "proxy":
		return []byte("proxy error")
	}
	return nil
}
