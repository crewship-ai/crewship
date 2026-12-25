package sidecar

import (
	"encoding/json"
	"testing"
)

func TestCraftAgentPacketPassesOnlyDocumentedKeys(t *testing.T) {
	packet, ok := craftAgentPacket("call", json.RawMessage(`{"tool":"set_cell","params":{"cell":"A1"},"base_version":3,"request_id":"r1"}`))
	var got map[string]any
	if !ok || json.Unmarshal(packet, &got) != nil || got["op"] != "call" || got["tool"] != "set_cell" {
		t.Fatalf("%s %v", packet, ok)
	}
	for name, args := range map[string]string{
		"op from model":     `{"op":"undo","tool":"x"}`,
		"unknown key":       `{"tool":"x","path":"/etc/passwd"}`,
		"documents w/ args": `{"doc":"p"}`,
		"not an object":     `[1]`,
	} {
		op := "call"
		if name == "documents w/ args" {
			op = "documents"
		}
		if _, ok := craftAgentPacket(op, json.RawMessage(args)); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, ok := craftAgentPacket("delete", json.RawMessage(`{}`)); ok {
		t.Error("unknown op accepted")
	}
}

func TestCraftAgentMCPToolsAreCompact(t *testing.T) {
	for _, tool := range craftAgentMCPCatalog() {
		if len(tool.Description) > 700 || !json.Valid(tool.InputSchema) {
			t.Errorf("%s: %d bytes", tool.Name, len(tool.Description))
		}
	}
}

// A lost host answer is outcome_uncertain only for an operation that may have
// saved; listing documents or tools is an engine error (QA FigCraft: the
// first craft_tools loads the engine and outran the 10 s IPC budget).
func TestCraftAgentTransportRefusalIsUncertainOnlyForChanges(t *testing.T) {
	for op, want := range map[string]string{"documents": "engine_error", "tools": "engine_error", "create": "outcome_uncertain", "call": "outcome_uncertain", "undo": "outcome_uncertain"} {
		got := craftAgentTransportRefusal(op)["refusal"].(map[string]string)["reason"]
		if got != want {
			t.Errorf("%s: %s, want %s", op, got, want)
		}
	}
}

func TestCraftAgentMCPUndo(t *testing.T) {
	found := false
	for _, tool := range craftAgentMCPCatalog() {
		if tool.Name == "craft_undo" {
			found = true
		}
	}
	packet, ok := craftAgentPacket("undo", json.RawMessage(`{"doc":"p","version":2,"request_id":"r"}`))
	var got map[string]any
	if !found || !ok || json.Unmarshal(packet, &got) != nil || got["op"] != "undo" || got["version"] != float64(2) || got["doc"] != "p" || got["request_id"] != "r" {
		t.Fatalf("undo missing or invalid: %s", packet)
	}
	if _, ok := craftAgentPacket("undo", json.RawMessage(`{"doc":"p","version":2,"request_id":"r","params":{}}`)); ok {
		t.Fatal("undo accepted arbitrary tool params")
	}
}

func TestCraftAgentDiscoveryFields(t *testing.T) {
	for _, tool := range craftAgentMCPCatalog() {
		if tool.Name != "craft_tools" {
			continue
		}
		var schema struct {
			Properties map[string]struct{ Type string }
		}
		if json.Unmarshal(tool.InputSchema, &schema) != nil || schema.Properties["offset"].Type != "integer" || schema.Properties["withheld"].Type != "boolean" {
			t.Fatal("missing discovery parameters")
		}
		raw, ok := craftAgentPacket("tools", json.RawMessage(`{"limit":1,"offset":2,"withheld":true}`))
		var got map[string]any
		if !ok || json.Unmarshal(raw, &got) != nil || got["offset"] != float64(2) || got["withheld"] != true || got["op"] != "tools" {
			t.Fatalf("packet %s", raw)
		}
		return
	}
	t.Fatal("craft_tools not registered")
}

func TestCraftAgentMCPCreate(t *testing.T) {
	packet, ok := craftAgentPacket("create", json.RawMessage(`{"app":"word","name":"Plan","source":"/crew/shared/a.docx","request_id":"r"}`))
	var got map[string]string
	if !ok || json.Unmarshal(packet, &got) != nil || got["op"] != "create" || got["app"] != "word" || got["source"] != "/crew/shared/a.docx" {
		t.Fatalf("%s %v", packet, ok)
	}
	if _, ok := craftAgentPacket("create", json.RawMessage(`{"app":"word","name":"Plan","request_id":"r","owner":"someone"}`)); ok {
		t.Fatal("the model named an owner")
	}
}
