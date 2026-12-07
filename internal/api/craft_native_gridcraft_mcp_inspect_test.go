package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func gridCraftMCPInspectResult(t *testing.T, inspect any) json.RawMessage {
	t.Helper()
	text, err := json.Marshal(inspect)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"isError": false, "content": []map[string]string{{"type": "text", "text": string(text)}}})
	return raw
}

func gridCraftMCPInspectText(t *testing.T, result json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var envelope struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type, Text string
		} `json:"content"`
	}
	var out map[string]json.RawMessage
	if json.Unmarshal(result, &envelope) != nil || envelope.IsError || len(envelope.Content) != 1 ||
		json.Unmarshal([]byte(envelope.Content[0].Text), &out) != nil {
		t.Fatalf("not a tool result: %.300s", result)
	}
	return out
}

func TestGridCraftMCPInspectSummaryKeepsSmallResults(t *testing.T) {
	small := gridCraftMCPInspectResult(t, map[string]any{"sheets": []map[string]any{{"name": "L", "used_range": "A1:H577"}}, "names": []string{"Rate"}})
	if got := gridCraftMCPInspectSummary(small); string(got) != string(small) {
		t.Fatalf("small result changed: %s", got)
	}
}

func TestGridCraftMCPInspectSummaryCapsLargeWorkbooks(t *testing.T) {
	sheets := make([]map[string]any, 0, 40)
	for i := range 40 {
		sheets = append(sheets, map[string]any{
			"name": fmt.Sprintf("Sheet%d", i), "used_range": "A1:Z9000", "rows": 9000,
			"styles": strings.Repeat("x", 20000), "cells": []string{strings.Repeat("y", 1000)},
		})
	}
	names := make([]map[string]string, 0, 3000)
	for i := range 3000 {
		names = append(names, map[string]string{"name": fmt.Sprintf("N%d", i), "ref": "Sheet1!$A$1"})
	}
	large := gridCraftMCPInspectResult(t, map[string]any{"sheets": sheets, "names": names, "tables": []string{"T1"}, "dirty": false})
	if len(large) < 800<<10 {
		t.Fatalf("fixture too small: %d", len(large))
	}
	got := gridCraftMCPInspectSummary(large)
	if len(got) > gridCraftMCPInspectCap {
		t.Fatalf("summary %d bytes over the cap", len(got))
	}
	summary := gridCraftMCPInspectText(t, got)
	var listed []map[string]any
	if string(summary["truncated"]) != "true" || json.Unmarshal(summary["sheets"], &listed) != nil || len(listed) != 40 ||
		listed[0]["used_range"] != "A1:Z9000" || listed[0]["styles"] != nil || string(summary["sheet_count"]) != "40" {
		t.Fatalf("summary: %s", got)
	}
	if !strings.Contains(string(summary["note"]), "read_range") || !strings.Contains(string(summary["omitted_sheet_fields"]), "styles") ||
		!strings.Contains(string(summary["omitted_counts"]), `"names":3000`) || string(summary["tables"]) != `["T1"]` || string(summary["dirty"]) != "false" {
		t.Fatalf("summary details: %s", got)
	}

	// Thousands of sheets: the list itself is cut and says so.
	many := make([]map[string]any, 0, 3000)
	for i := range 3000 {
		many = append(many, map[string]any{"name": fmt.Sprintf("Sheet%d", i), "used_range": "A1:B2"})
	}
	got = gridCraftMCPInspectSummary(gridCraftMCPInspectResult(t, map[string]any{"sheets": many}))
	summary = gridCraftMCPInspectText(t, got)
	if len(got) > gridCraftMCPInspectCap || string(summary["sheet_count"]) != "3000" || summary["sheets_listed"] == nil {
		t.Fatalf("many sheets: %d bytes, %s", len(got), summary["sheets_listed"])
	}

	// An unreadable large result is still bounded.
	junk := json.RawMessage(`{"content":[{"type":"text","text":"` + strings.Repeat("z", 40<<10) + `"}]}`)
	if got := gridCraftMCPInspectSummary(junk); len(got) > gridCraftMCPInspectCap || !strings.Contains(string(got), "truncated") {
		t.Fatalf("junk: %.200s", got)
	}
}
