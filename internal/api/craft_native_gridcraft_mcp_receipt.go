package api

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/crewship-ai/crewship/internal/mooring"
)

type hostedMCPReceiverWriteKey struct{}

func (m *craftNativeAgentManager) gridCraftMCPWriteAllowed(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority) bool {
	return a != nil && m.config.GridCraftMCPWritePilot != nil && m.human.pages.artifactMasterToken != "" &&
		m.config.GridCraftMCPWritePilot(ctx, tx, a.AgentID, a.CrewID)
}

func hostedMCPReadProof(master, app string, a *artifactRunAuthority, pageID, enginePin string) mooring.HostedMCPReadProof {
	return mooring.NewHostedMCPReadProof(master, app, a.WorkspaceID, a.CrewID, a.AgentID, a.HumanUserID, a.RunID, a.ChatID, a.MessageID, pageID, enginePin)
}

func newGridCraftMCPReadProof(master string, a *artifactRunAuthority, pageID, enginePin string) mooring.HostedMCPReadProof {
	return hostedMCPReadProof(master, "gridcraft", a, pageID, enginePin)
}

func gridCraftMCPAddReadReceipt(result any, receipt string) any {
	return hostedMCPAddReadReceipt(result, "GridCraft read_receipt for this workbook revision: "+receipt)
}

func hostedMCPAddReadReceipt(result any, noteText string) any {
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
		"text": noteText,
	})
	envelope["content"], _ = json.Marshal(append(content, note))
	return envelope
}

const gridCraftMCPWriteInstructions = " Read the target cells first with read_range or get_cell. Pass the read_receipt returned with that read as an argument to the write tool. A stale_version refusal requires a fresh read and reconsideration. If the outcome is unavailable, do not send a new mutation."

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
