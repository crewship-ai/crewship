package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
)

type gridCraftMCPReceiverWriteKey struct{}

func (m *craftNativeAgentManager) gridCraftMCPWriteAllowed(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority) bool {
	return a != nil && m.config.GridCraftMCPWritePilot != nil && m.human.pages.artifactMasterToken != "" &&
		m.config.GridCraftMCPWritePilot(ctx, tx, a.AgentID, a.CrewID)
}

type gridCraftMCPReadProof struct {
	key     []byte
	session string
}

// A run has one logical MCP session per attachment and engine pin. Reconnects
// preserve invocation identity. A reused RPC ID must match the durable claim.
func newGridCraftMCPReadProof(master string, a *artifactRunAuthority, pageID, enginePin string) gridCraftMCPReadProof {
	h := hmac.New(sha256.New, []byte(master))
	scope, _ := json.Marshal([]string{a.WorkspaceID, a.CrewID, a.AgentID, a.HumanUserID, a.RunID, a.ChatID, a.MessageID, pageID, enginePin})
	h.Write([]byte("crewship/gridcraft-mcp/v1\x00"))
	h.Write(scope)
	proof := gridCraftMCPReadProof{key: h.Sum(nil)}
	proof.session = proof.sign("session")
	return proof
}

func (p gridCraftMCPReadProof) sign(value string) string {
	h := hmac.New(sha256.New, p.key)
	h.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (p gridCraftMCPReadProof) receipt(version int64) string {
	v := strconv.FormatInt(version, 10)
	return v + "." + p.sign("read:"+v)
}

func (p gridCraftMCPReadProof) verify(receipt string) (int64, bool) {
	v, _, ok := strings.Cut(receipt, ".")
	version, err := strconv.ParseInt(v, 10, 64)
	return version, ok && err == nil && version > 0 && hmac.Equal([]byte(receipt), []byte(p.receipt(version)))
}

func (p gridCraftMCPReadProof) invocation(id json.RawMessage) string {
	if len(id) == 0 || len(id) > 256 {
		return ""
	}
	var visit string
	if id[0] == '"' {
		var value string
		if json.Unmarshal(id, &value) != nil {
			return ""
		}
		visit = "s:" + value
	} else {
		n, err := strconv.ParseInt(string(id), 10, 64)
		if err != nil {
			return ""
		}
		visit = "n:" + strconv.FormatInt(n, 10)
	}
	return p.sign("invocation:" + visit)
}

func gridCraftMCPAddReadReceipt(result any, receipt string) any {
	raw, ok := result.(json.RawMessage)
	var envelope map[string]json.RawMessage
	if !ok || json.Unmarshal(raw, &envelope) != nil {
		return result
	}
	var content []json.RawMessage
	if json.Unmarshal(envelope["content"], &content) != nil || len(content) == 0 || string(envelope["isError"]) == "true" {
		return result
	}
	note, _ := json.Marshal(map[string]string{
		"type": "text",
		"text": "GridCraft read_receipt for this workbook revision: " + receipt,
	})
	envelope["content"], _ = json.Marshal(append(content, note))
	return envelope
}

// gridCraftMCPAddNotes appends texts to a tool's answer.
func gridCraftMCPAddNotes(result any, notes []string) any {
	if len(notes) == 0 {
		return result
	}
	raw, err := json.Marshal(result)
	var envelope map[string]json.RawMessage
	var content []json.RawMessage
	if err != nil || json.Unmarshal(raw, &envelope) != nil || json.Unmarshal(envelope["content"], &content) != nil {
		return result
	}
	for _, text := range notes {
		note, _ := json.Marshal(map[string]string{"type": "text", "text": text})
		content = append(content, note)
	}
	envelope["content"], _ = json.Marshal(content)
	return envelope
}

const gridCraftMCPWriteInstructions = " Read the target cells first with read_range or get_cell. Pass the read_receipt returned with that read as an argument to the write tool. A stale_version refusal requires a fresh read and reconsideration. If the outcome is unavailable, do not send a new mutation. To change a text prefix in many cells or formula literals, send one replace_in_range with the read_receipt instead of rewriting the cells with write_range. A saved result is the confirmation; do not read the range again to check it."

func gridCraftMCPDeclareReadReceipt(raw json.RawMessage) json.RawMessage {
	var tool, schema map[string]json.RawMessage
	if json.Unmarshal(raw, &tool) != nil || json.Unmarshal(tool["inputSchema"], &schema) != nil || schema == nil {
		return nil
	}
	var props map[string]json.RawMessage
	var required []string
	if json.Unmarshal(schema["properties"], &props) != nil || props == nil ||
		schema["required"] != nil && json.Unmarshal(schema["required"], &required) != nil {
		return nil
	}
	props["read_receipt"] = json.RawMessage(`{"type":"string","description":"Copy the read_receipt from the read of the target workbook revision."}`)
	schema["required"], _ = json.Marshal(append(required, "read_receipt"))
	schema["properties"], _ = json.Marshal(props)
	tool["inputSchema"], _ = json.Marshal(schema)
	raw, _ = json.Marshal(tool)
	return raw
}
