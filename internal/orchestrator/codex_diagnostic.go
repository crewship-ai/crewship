package orchestrator

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"time"
)

const (
	codexNamespace = "Codex could not create a sandbox namespace. Ask a workspace owner or administrator to verify crew consent and runtime qualification for outer isolation in docs/specs/codex-outer-sandbox.md. MINIMAL stays read-only."
	codexApproval  = "Codex could not obtain approval for a tool call."
	codexProxy     = "Codex could not connect through the proxy."
)

// Accept only fixed diagnostics from unframed lines. Neither the line nor
// arbitrary JSON on stderr is allowed to supply a result or assistant text.
func codexDiagnostic(lower string) string {
	switch {
	case strings.Contains(lower, "bwrap") && strings.Contains(lower, "namespace") && (strings.Contains(lower, "not permitted") || strings.Contains(lower, "no permissions") || strings.Contains(lower, "failed") || strings.Contains(lower, "denied") || strings.Contains(lower, "can't create")):
		return "namespace"
	case strings.Contains(lower, "mcp tool call requires approval, but approval policy is never"),
		strings.Contains(lower, "approval request failed") || strings.Contains(lower, "user rejected") || strings.Contains(lower, "rejected by user") || strings.Contains(lower, "approval request denied") || strings.Contains(lower, "approval denied"):
		return "denied"
	case strings.Contains(lower, "proxy") && (strings.Contains(lower, "proxy connect failed") || strings.Contains(lower, "proxy error") || strings.Contains(lower, "connect to proxy")):
		return "proxy"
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
type codexBlocks struct {
	active        map[string][32]byte
	diagnosticID  string
	blocked       map[[32]byte]string
	unpaired      string
	needsTerminal bool
}

func (b *codexBlocks) observe(e AgentEvent) {
	m := metaMap(e)
	if e.Type == "system" {
		if kind, _ := m["codex_diagnostic"].(string); codexDiagnosis(kind) != "" {
			if len(b.active) == 1 {
				for id, key := range b.active {
					b.diagnosticID = id
					b.blocked[key] = kind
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
	if m["codex_tool"] != true {
		return
	}
	switch e.Type {
	case "tool_call":
		if b.active == nil {
			b.active = make(map[string][32]byte)
			b.blocked = make(map[[32]byte]string)
		}
		id, _ := m["tool_id"].(string)
		if id == "" || len(b.active) >= RunAgentSpanMaxPerStep {
			return
		}
		data, _ := json.Marshal([]any{m["transport"], m["tool_name"], m["input"]})
		b.active[id] = sha256.Sum256(data)
	case "tool_result":
		id, _ := m["tool_use_id"].(string)
		key, paired := b.active[id]
		delete(b.active, id)
		kind, _ := m["outcome"].(string)
		if id != "" && id == b.diagnosticID {
			b.diagnosticID = ""
			if codexDiagnosis(kind) == "" {
				return
			}
		}
		if codexDiagnosis(kind) != "" {
			if paired {
				b.blocked[key] = kind
			} else {
				b.unpaired = kind
			}
			b.needsTerminal = true
		} else if paired && kind == "completed" && b.blocked[key] != "" {
			delete(b.blocked, key)
			b.needsTerminal = true
		}
	}
}

func (b *codexBlocks) failure() string {
	if b.unpaired != "" {
		return codexDiagnosis(b.unpaired)
	}
	for _, candidate := range []string{"namespace", "denied", "proxy"} {
		for _, kind := range b.blocked {
			if kind == candidate {
				return codexDiagnosis(kind)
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
