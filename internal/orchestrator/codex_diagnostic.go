package orchestrator

import (
	"crypto/sha256"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

const (
	codexNamespace = "Codex could not create a sandbox namespace. Ask a workspace owner or administrator to verify crew consent and runtime qualification for outer isolation in docs/specs/codex-outer-sandbox.md. MINIMAL stays read-only."
	codexApproval  = "Codex could not obtain approval for a tool call."
	codexProxy     = "Codex could not connect through the proxy."
)

// Allow only a diagnostic at the start of a line, optionally preceded by
// the Codex logger's timestamp, severity and module path.
var codexLogPrefix = regexp.MustCompile(`^(?:[0-9]{4}-[0-9]{2}-[0-9]{2}t[0-9:.+-]+z?\s+)?(?:error|warn|warning):?\s+(?:codex[_a-z0-9]*(?:::[_a-z0-9]+)*:\s+)?`)

func codexDiagnostic(lower string) string {
	line := codexLogPrefix.ReplaceAllString(strings.TrimSpace(lower), "")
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
	}
	return ""
}

func codexDiagnosticEvent(line []byte, handler EventHandler) {
	lower := strings.ToLower(string(line))
	kind := codexDiagnostic(lower)
	message := codexDiagnosis(kind)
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
	shell bool
	key   [32]byte
	// Only a denial already present at start may be cleared by this attempt.
	// Each new denial replaces the pointer, even if its kind is unchanged.
	retryOf *codexBlock
}

type codexBlock struct{ kind string }

type codexBlocks struct {
	shellOK, shellTerminal bool
	active                 map[string]codexAttempt
	diagnosticID           string
	blocked                map[[32]byte]*codexBlock
	unpaired               string
	needsTerminal          bool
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
		b.shellTerminal = b.shellOK
		b.needsTerminal = false
		return
	}
	if m["codex_tool"] != true {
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
		b.active[id] = codexAttempt{shell: m["tool_name"] == "shell" && m["transport"] != "mcp", key: key, retryOf: b.blocked[key]}
	case "tool_result":
		id, _ := m["tool_use_id"].(string)
		attempt, paired := b.active[id]
		delete(b.active, id)
		kind, _ := m["outcome"].(string)
		if paired && attempt.shell && m["transport"] != "mcp" && kind == "completed" && m["exit_code"] == 0 {
			b.shellOK = true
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
	for _, candidate := range []string{"namespace", "denied", "proxy"} {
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
	switch codexDiagnostic(strings.ToLower(string(line))) {
	case "namespace":
		return []byte("bwrap: creating namespace failed")
	case "denied":
		return []byte("approval request failed")
	case "proxy":
		return []byte("proxy error")
	}
	return nil
}
