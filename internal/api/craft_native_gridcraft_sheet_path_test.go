package api

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

// The GridCraft path contract names exactly the tools the host accepts, and
// its writes are the tools the host gates as writes.
func TestGridCraftSheetPathMatchesTheHostTools(t *testing.T) {
	path := craftapps.SheetChatGridCraft
	for _, tool := range path.Tools {
		access := gridCraftMCPAccess(tool)
		if access == gridCraftMCPUnavailable {
			t.Errorf("%s is not a GridCraft tool", tool)
		}
		if (access == gridCraftMCPWrite) != slices.Contains(path.Writes, tool) {
			t.Errorf("%s: host write gate and contract disagree", tool)
		}
	}
	for _, tool := range append(append([]string{}, gridCraftMCPReadTools...), gridCraftMCPWriteTools...) {
		if !slices.Contains(path.Tools, tool) {
			t.Errorf("host serves %s, which the contract does not name", tool)
		}
	}
}

// An agent asked to sort a list rewrote it with write_range, in the wrong order.
// Nothing on that route named the sort of edit_workbook: now write_range does,
// and the search for a sort shows it in the summary.
func TestGridCraftWriteRangeSendsASortToEditWorkbook(t *testing.T) {
	engine := []json.RawMessage{
		json.RawMessage(`{"name":"write_range","description":"Write values.","inputSchema":{"type":"object","properties":{"range":{"type":"string"}}}}`),
		json.RawMessage(`{"name":"set_cell","description":"Write a cell.","inputSchema":{"type":"object","properties":{"cell":{"type":"string"}}}}`),
	}
	seen := false
	for _, raw := range gridCraftMCPListedTools(engine, true, true) {
		var tool struct{ Name, Description string }
		if err := json.Unmarshal(raw, &tool); err != nil {
			t.Fatal(err)
		}
		if tool.Name != "write_range" {
			if strings.Contains(tool.Description, "Never sort") {
				t.Errorf("%s: %q", tool.Name, tool.Description)
			}
			continue
		}
		seen = true
		if tool.Description != "Write values."+gridCraftSortNote {
			t.Errorf("write_range: %q", tool.Description)
		}
	}
	if !seen {
		t.Fatal("write_range is not listed")
	}
	if first, _, _ := strings.Cut(sheetedit.InPlaceDescription, "."); !strings.HasPrefix(first, "Sort") {
		t.Errorf("the summary of edit_workbook hides its sort: %q", first)
	}
}

// One GridCraft run end to end: the bridge's choice for one attached Sheet,
// the instruction it gives, and the tools/list the host serves that run from
// the engine's catalog, with and without write access.
func TestGridCraftRunInstructionMatchesItsToolList(t *testing.T) {
	var engine []json.RawMessage
	for _, name := range append(append([]string{"format_range", "delete_sheet"}, gridCraftMCPReadTools...), gridCraftMCPWriteTools...) {
		engine = append(engine, json.RawMessage(`{"name":"`+name+`","inputSchema":{"type":"object","properties":{"range":{"type":"string"}}}}`))
	}
	prompt, gridCraft := chatbridge.AttachedSheetRun("Set B2 on sheet Data to 42.", []string{"page_1"}, true)
	if !gridCraft || !strings.Contains(prompt, "@page_1") {
		t.Fatalf("one admitted Sheet did not take the GridCraft path for @page_1: %t %q", gridCraft, prompt)
	}
	path := craftapps.SheetChatGridCraft
	if problems := path.Check(prompt); len(problems) > 0 {
		t.Fatalf("instruction:\n%s", strings.Join(problems, "\n"))
	}
	unconditional, conditional := path.Directions(prompt)
	for _, writeEnabled := range []bool{false, true} {
		listed := map[string]json.RawMessage{}
		for _, raw := range gridCraftMCPListedTools(engine, writeEnabled, false) {
			var tool struct{ Name string }
			_ = json.Unmarshal(raw, &tool)
			listed[tool.Name] = raw
			if !slices.Contains(path.Tools, tool.Name) {
				t.Errorf("write=%t: tools/list serves %s outside the path", writeEnabled, tool.Name)
			}
		}
		for _, tool := range unconditional {
			if _, ok := listed[tool]; !ok {
				t.Errorf("write=%t: the instruction directs %s, which tools/list does not serve", writeEnabled, tool)
			}
		}
		for _, tool := range conditional {
			raw, ok := listed[tool]
			if ok != writeEnabled {
				t.Errorf("write=%t: %s listed %t", writeEnabled, tool, ok)
			}
			var schema struct {
				InputSchema struct {
					Required []string `json:"required"`
				} `json:"inputSchema"`
			}
			if ok && (json.Unmarshal(raw, &schema) != nil || !slices.Contains(schema.InputSchema.Required, "read_receipt")) {
				t.Errorf("%s does not require the read_receipt the instruction names: %s", tool, raw)
			}
		}
		for _, tool := range path.Writes {
			if _, ok := listed[tool]; ok != writeEnabled {
				t.Errorf("write=%t: write tool %s listed %t", writeEnabled, tool, ok)
			}
		}
	}
}
