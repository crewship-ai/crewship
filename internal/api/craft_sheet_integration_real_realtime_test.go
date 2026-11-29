//go:build linux && real_gridcraft_engine

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// The ordinary realtime tests use a synthetic engine. This test drives the
// same HTTP and chat-run entry points with the packaged WASM adapter and reopens
// the committed XLSX in a cold engine session.
func TestSheetITRealtimeWithTheRealEngine(t *testing.T) {
	var budget craftsession.WorkerBudget
	engine := newRealSheetEngineWithBudget(t, &budget)
	adapter := NewCraftNativeSheetAgentAdapter(engine)

	const worksheet = "xl/worksheets/sheet1.xml"
	const rowHeader = `<row r="2" ht="26.25" customHeight="1">`
	const humanInput = "human line one\nhuman line two"
	const agentInput = "agent line one\nagent line two"
	workbook := func(t *testing.T, cells sitCells) []byte {
		t.Helper()
		raw := realSheetTestWorkbook(t, cells)
		xml := strings.Replace(string(sitParts(t, raw)[worksheet]), `<row r="2">`, rowHeader, 1)
		if !strings.Contains(xml, rowHeader) {
			t.Fatal("the fixture needs a saved explicit row height")
		}
		return workbookEdited(t, raw, "", map[string]string{worksheet: xml})
	}
	for _, order := range []string{"agent_first", "human_first"} {
		t.Run(order, func(t *testing.T) {
			base := workbook(t, sitCells{"B2": "open B2", "B3": "open B3", "B4": "open B4"})
			submitted := workbook(t, sitCells{"B2": humanInput, "B3": "human B3", "B4": "open B4"})
			s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
			s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
			s.send("Update B3 and B4", true)
			call := s.agent()
			generation := s.acquire(call)
			editor := s.realtimeAdmission()
			save := func() *httptest.ResponseRecorder {
				return s.humanSaveWith(editor.SessionToken, editor.Generation, "1", submitted, "real-sheet-human", "", map[string]string{"X-Craft-Touched": `["'L'!B2:B3"]`})
			}
			human := func() {
				w := save()
				if w.Code != 200 {
					t.Fatalf("human save: %d %s", w.Code, w.Body)
				}
				if order == "agent_first" {
					var merged craftRealtimeMerged
					if err := json.Unmarshal(w.Body.Bytes(), &merged); err != nil || merged.Kind != "merged" ||
						len(merged.Overlap) != 1 || merged.Overlap[0] != (craftSheetRange{Sheet: "L", A1: "B3"}) ||
						!bytes.Equal(merged.Bytes, s.stored(3)) {
						t.Fatalf("merged response: %+v (%v)", merged.Receipt, err)
					}
				}
			}
			var operation string
			agent := func() {
				text, refused := s.toolCall(call, "craft_sheet_apply", map[string]any{
					"generation": generation, "base_version": "1", "request_id": "real-sheet-agent",
					"commands": sitCommands(sitCmd("range.setValues", map[string]any{"sheet": "L", "range": "B3:B4", "values": [][]string{{"agent B3"}, {agentInput}}})),
				})
				var receipt struct {
					ID       string `json:"operation_id"`
					Undoable bool   `json:"undoable"`
				}
				if refused || json.Unmarshal([]byte(text), &receipt) != nil || receipt.ID == "" || !receipt.Undoable {
					t.Fatalf("agent apply: %s", text)
				}
				operation = receipt.ID
			}
			if order == "agent_first" {
				agent()
				hosted := newRealSheetManager(t, &budget, true)
				snapshot := s.stored(2)
				key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "other-run", Version: 2, EnginePin: "test"}
				_, release, err := hosted.OpenHostedWrite(t.Context(), key, func() ([]byte, error) { return snapshot, nil })
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				w := save()
				if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"reason":"busy"`) || s.head() != 2 {
					t.Fatalf("save during a held native writer: %d %s", w.Code, w.Body)
				}
				release()
				human()
			} else {
				human()
				agent()
			}
			read := func(version int64, wanted []any) {
				t.Helper()
				stored := s.stored(version)
				if !bytes.Contains(sitParts(t, stored)[worksheet], []byte(rowHeader)) {
					t.Fatalf("v%d changed the explicit row height of the multiline input", version)
				}
				warm, release, err := engine.Open(t.Context(), stored)
				if err != nil {
					t.Fatal(err)
				}
				engine.Discard(warm)
				release()
				cold, release, err := engine.Open(t.Context(), stored)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				got, err := cold.ReadRange(t.Context(), "'L'!B2:B4", false)
				if err != nil || len(got.Values) != len(wanted) {
					t.Fatalf("reopen version %d: %v %v", version, got.Values, err)
				}
				for i, row := range got.Values {
					if len(row) != 1 || !craftUndoSameInput(row[0], wanted[i]) {
						t.Fatalf("reopened v%d values = %v, want %v", version, got.Values, wanted)
					}
				}
			}
			read(3, []any{humanInput, "agent B3", agentInput})
			w := s.undo(editor.SessionToken, editor.Generation, operation)
			if w.Code != 201 || !strings.Contains(w.Body.String(), `"restored":2`) {
				t.Fatalf("undo real merge: %d %s", w.Code, w.Body)
			}
			restored := "open B3"
			if order == "human_first" {
				restored = "human B3"
			}
			read(4, []any{humanInput, restored, "open B4"})

			// A stale capture can cross the actual workbook's Undo version.
			// The adapter may rewrite the workbook, so prove the cell inputs
			// from the cold persisted bytes rather than from warm engine state.
			stale := workbook(t, sitCells{"B2": "open B2", "B3": "open B3", "B4": "open B4", "C2": "human C2"})
			w = s.humanSaveWith(editor.SessionToken, editor.Generation, "1", stale, "real-sheet-save-after-undo", "", map[string]string{"X-Craft-Touched": `["'L'!C2"]`})
			var afterUndo craftRealtimeMerged
			wantedHeadRange := "B2"
			if order == "human_first" {
				wantedHeadRange = "B2:B3"
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &afterUndo) != nil ||
				len(afterUndo.AgentRanges) != 0 || len(afterUndo.Overlap) != 0 ||
				len(afterUndo.HeadRanges) != 1 || afterUndo.HeadRanges[0] != (craftSheetRange{Sheet: "L", A1: wantedHeadRange}) ||
				!bytes.Equal(afterUndo.Bytes, s.stored(5)) {
				t.Fatalf("real merge over Undo: HTTP %d, effective agent %v, head %v", w.Code, afterUndo.AgentRanges, afterUndo.HeadRanges)
			}
		})
	}
}

func TestSheetITUnqualifiedChatWorkbookWithTheRealEngine(t *testing.T) {
	engine := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	workbook := func(cells sitCells) []byte { return realSheetTestWorkbook(t, cells) }
	base := workbook(sitInitialL())
	s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
	testUnqualifiedChatWorkbook(t, s, workbook)
}

func TestSheetITChatToolScalarContractWithTheRealEngine(t *testing.T) {
	engine := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	profile := CraftNativeDocumentProfile{Application: "gridcraft"}
	base := realSheetTestNamedWorkbook(t, "Data", sitCells{"B2": "number before", "B3": "boolean before", "B4": "null before", "B5": "string before", "B6": "literal before"})
	s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
	s.send("Update cells in Data", true)
	call := s.agent()
	generation := s.acquire(call)

	for _, params := range []map[string]any{
		{"range": "Data!A1:D5"},
		{"range": "Data!B2", "sheet": "Data"},
	} {
		text, refused := s.read(call, sitCmd("sheet.read", params))
		if !refused || !strings.Contains(text, `"reason":"invalid_request"`) || !strings.Contains(text, craftSheetInvalidReadQuery) {
			t.Fatalf("qualified read: refused=%v response=%s", refused, text)
		}
	}
	text, refused := s.read(call, sitCmd("sheet.read", map[string]any{"range": "A1:D5", "sheet": "Data"}))
	if refused || !strings.Contains(text, "number before") || s.head() != 1 || len(s.opsRows()) != 0 {
		t.Fatalf("canonical read: refused=%v response=%s head=%d", refused, text, s.head())
	}

	apply := func(base, id string, commands ...map[string]any) map[string]any {
		return map[string]any{"generation": generation, "base_version": base, "request_id": id, "commands": sitCommands(commands...)}
	}
	// The first failed dev1 command and request ID, using this test's live lease and base.
	numeric := apply("1", "set-data-b2-to-42-20261128", sitCmd("cell.set", map[string]any{"cell": "B2", "input": 42, "sheet": "Data"}))
	for _, invalid := range []struct {
		name   string
		params map[string]any
		reason string
	}{
		{"object", map[string]any{"cell": "B2", "input": map[string]any{"number": 42}, "sheet": "Data"}, CraftSheetReasonInvalid},
		{"missing", map[string]any{"cell": "B2", "sheet": "Data"}, CraftSheetReasonInvalid},
		{"forbidden-formula", map[string]any{"cell": "B2", "input": `=WEBSERVICE("u")`, "sheet": "Data"}, CraftSheetReasonFormula},
	} {
		args := apply("1", "refuse-"+invalid.name, sitCmd("cell.set", invalid.params))
		text, refused := s.toolCall(call, "craft_sheet_apply", args)
		if !refused || !strings.Contains(text, `"reason":"`+invalid.reason+`"`) || s.head() != 1 || len(s.opsRows()) != 0 {
			t.Fatalf("invalid write: refused=%v response=%s head=%d", refused, text, s.head())
		}
	}
	receipt := s.tool(call, "craft_sheet_apply", numeric)
	retry := s.tool(call, "craft_sheet_apply", numeric)
	if receipt != retry || s.head() != 2 || len(s.opsRows()) != 1 {
		t.Fatalf("retry changed the receipt or head: %s / %s, head %d", receipt, retry, s.head())
	}
	more := apply("2", "typed-boolean-null-and-text",
		sitCmd("cell.set", map[string]any{"cell": "B3", "input": true, "sheet": "Data"}),
		sitCmd("cell.set", map[string]any{"cell": "B4", "input": nil, "sheet": "Data"}),
		sitCmd("cell.set", map[string]any{"cell": "B5", "input": "42", "sheet": "Data"}),
		sitCmd("cell.set", map[string]any{"cell": "B6", "input": "'42", "sheet": "Data"}))
	second := s.tool(call, "craft_sheet_apply", more)
	operation := func(text string) string {
		t.Helper()
		var result craftNativeChatApplyResult
		if err := json.Unmarshal([]byte(text), &result); err != nil || !result.Undoable || result.OperationID == "" {
			t.Fatalf("undoable receipt: %s (%v)", text, err)
		}
		return result.OperationID
	}

	check := func(workbook []byte, wanted []any) {
		t.Helper()
		warm, release, err := engine.Open(t.Context(), workbook)
		if err != nil {
			t.Fatal(err)
		}
		engine.Discard(warm)
		release()
		cold, release, err := engine.Open(t.Context(), workbook)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		values, err := cold.ReadRange(t.Context(), "'Data'!B2:B6", false)
		if err != nil || len(values.Values) != len(wanted) {
			t.Fatalf("read cold workbook: %+v (%v)", values, err)
		}
		for i, row := range values.Values {
			if len(row) != 1 || !reflect.DeepEqual(row[0], wanted[i]) {
				t.Fatalf("row %d: got %#v, want %#v", i+2, row, wanted[i])
			}
		}
	}
	// Existing cell entry interprets "42" as a number and "'42" as text.
	wanted := []any{float64(42), true, nil, float64(42), "42"}
	check(s.stored(3), wanted)
	rows := s.opsRows()
	if len(rows) != 2 || !rows[0].Replayable || !rows[1].Replayable ||
		!strings.Contains(rows[0].Ops, `"values":[[42]]`) ||
		!strings.Contains(rows[1].Ops, `"values":[[true]]`) ||
		!strings.Contains(rows[1].Ops, `"values":[[null]]`) ||
		!strings.Contains(rows[1].Ops, `"input":"42"`) ||
		!strings.Contains(rows[1].Ops, `"input":"'42"`) {
		t.Fatalf("typed replay journal: %+v", rows)
	}
	replayed := base
	for _, row := range rows {
		var err error
		replayed, err = adapter.Apply(t.Context(), profile, replayed, json.RawMessage(row.Ops))
		if err != nil {
			t.Fatalf("replay version %d: %v", row.Version, err)
		}
	}
	check(replayed, wanted)

	s.tool(call, "craft_sheet_release", map[string]any{"generation": generation})
	human := s.humanSession()
	lease := s.humanLease(human)
	for _, undo := range []struct {
		id       string
		restored int
	}{
		{operation(second), 4},
		{operation(receipt), 1},
	} {
		response := s.undo(human, lease, undo.id)
		if response.Code != 201 || !strings.Contains(response.Body.String(), fmt.Sprintf(`"restored":%d`, undo.restored)) {
			t.Fatalf("undo %s: %d %s", undo.id, response.Code, response.Body)
		}
	}
	check(s.stored(5), []any{"number before", "boolean before", "null before", "string before", "literal before"})
}

func TestSheetITChatRangeReplaceWithTheRealEngine(t *testing.T) {
	engine := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	base := realSheetTestNamedWorkbook(t, "Data", sitCells{
		"A1": "A_007", "A2": "A_=1+1", "A3": "a_small", "A4": "inside A_label",
		"A5": `="A_formula"|A_formula`, "A6": "A_'quoted", "B1": "A_outside",
	})
	s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
	s.send("Replace the exact prefix in Data", true)
	call := s.agent()
	generation := s.acquire(call)

	apply := func(base, id, find, replace, match string) map[string]any {
		return map[string]any{"generation": generation, "base_version": base, "request_id": id, "commands": sitCommands(
			sitCmd("range.replace", map[string]any{"sheet": "Data", "range": "A1:A6", "find": find, "replace": replace, "match": match}),
		)}
	}
	for _, args := range []map[string]any{
		apply("1", "bad-match", "A_", "Item_", "contains"),
		apply("1", "empty-find", "", "Item_", "prefix"),
	} {
		if response, refused := s.toolCall(call, "craft_sheet_apply", args); !refused || s.head() != 1 {
			t.Fatalf("invalid replace: refused=%v head=%d: %s", refused, s.head(), response)
		}
	}
	args := apply("1", "literal-replace", "A_", "", "prefix")
	result := s.tool(call, "craft_sheet_apply", args)
	if retry := s.tool(call, "craft_sheet_apply", args); result != retry {
		t.Fatalf("replace retry changed the result: %s / %s", result, retry)
	}
	var changed craftNativeChatApplyResult
	if err := json.Unmarshal([]byte(result), &changed); err != nil || changed.Version != 2 || changed.ChangedCells != 3 ||
		changed.Summary.CellsChanged != 3 || !changed.Undoable || !changed.CommandsOmitted || len(changed.Commands) != 0 {
		t.Fatalf("bad replace receipt: %s (%v)", result, err)
	}
	if response, refused := s.toolCall(call, "craft_sheet_apply", apply("1", "literal-replace", "A_", "other", "prefix")); !refused || s.head() != 2 {
		t.Fatalf("same ID accepted different input: refused=%v head=%d: %s", refused, s.head(), response)
	}
	noMatch := apply("2", "no-match", "Missing", "Other", "prefix")
	first := s.tool(call, "craft_sheet_apply", noMatch)
	if retry := s.tool(call, "craft_sheet_apply", noMatch); first != retry || s.head() != 2 || len(s.opsRows()) != 1 {
		t.Fatalf("zero-match retry changed the receipt or head: %s / %s, head %d", first, retry, s.head())
	}
	var unchanged craftNativeChatApplyResult
	if err := json.Unmarshal([]byte(first), &unchanged); err != nil || unchanged.Version != 2 ||
		unchanged.ChangedCells != 0 || unchanged.Undoable || !strings.Contains(string(unchanged.Receipt), `"unchanged":true`) {
		t.Fatalf("bad zero-match receipt: %s (%v)", first, err)
	}
	formula, err := json.Marshal(`="A_formula"`)
	if err != nil {
		t.Fatal(err)
	}
	formulaRead, refused := s.read(call, sitCmd("sheet.read", map[string]any{"sheet": "Data", "range": "A5", "formulas": true}))
	if refused || !strings.Contains(formulaRead, string(formula)) {
		t.Fatalf("targeted formula read: refused=%v response=%s", refused, formulaRead)
	}
	saved := s.stored(2)
	formulaWrite := map[string]any{
		"generation": generation, "base_version": "2", "request_id": "formula-prefix",
		"commands": sitCommands(sitCmd("cell.set", map[string]any{"sheet": "Data", "cell": "A5", "input": `=WEBSERVICE("u")`})),
	}
	if response, refused := s.toolCall(call, "craft_sheet_apply", formulaWrite); !refused ||
		!strings.Contains(response, `"reason":"`+CraftSheetReasonFormula+`"`) || s.head() != 2 ||
		len(s.opsRows()) != 1 || !bytes.Equal(s.stored(2), saved) {
		t.Fatalf("formula write: refused=%v head=%d response=%s", refused, s.head(), response)
	}

	read := func(version int64, expected [][]any) {
		t.Helper()
		workbook := s.stored(version)
		session, release, err := engine.Open(t.Context(), workbook)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		values, err := session.ReadRange(t.Context(), "'Data'!A1:B6", true)
		if err != nil || !reflect.DeepEqual(values.Values, expected) {
			t.Fatalf("version %d: got %#v want %#v, %v", version, values.Values, expected, err)
		}
		literal, err := session.GetCell(t.Context(), "'Data'!A2")
		if err != nil || literal.Formula != "" {
			t.Fatalf("literal formula-looking value became a formula: %+v, %v", literal, err)
		}
	}
	read(2, [][]any{{"007", "A_outside"}, {"=1+1", nil}, {"a_small", nil}, {"inside A_label", nil}, {`="A_formula"`, nil}, {"'quoted", nil}})
	s.tool(call, "craft_sheet_release", map[string]any{"generation": generation})
	human := s.humanSession()
	response := s.undo(human, s.humanLease(human), changed.OperationID)
	if response.Code != 201 || !strings.Contains(response.Body.String(), `"restored":3`) {
		t.Fatalf("undo: %d %s", response.Code, response.Body)
	}
	read(3, [][]any{{"A_007", "A_outside"}, {"A_=1+1", nil}, {"a_small", nil}, {"inside A_label", nil}, {`="A_formula"`, nil}, {"A_'quoted", nil}})
}

func TestSheetITChatRangeReplaceAcrossFormulaCacheTypes(t *testing.T) {
	engine := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	for _, tc := range []struct {
		name, formula, cacheType, replace string
		value                             any
	}{
		{"remove prefix with cache retype", "=1+1|2", "str", "", float64(2)},
		{"L to Loan with cache retype", "=1+1|2", "str", "Item_", float64(2)},
		{"numeric cache", "=1+1|2", "n", "Item_", float64(2)},
		{"stale numeric cache", "=1+1|3", "n", "Item_", float64(2)},
		{"text formula and cache", `="A_formula"|A_formula`, "str", "Item_", "A_formula"},
		{"no formula", "", "", "Item_", nil},
		{"error cache must not publish", "=1+1|#VALUE!", "e", "Item_", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := realSheetTestNamedWorkbook(t, "Data", sitCells{
				"A1": "A_007", "A2": "A_=1+1", "A3": "a_small", "A4": "inside A_label",
				"A5": tc.formula, "A6": "A_'quoted", "B1": "A_outside",
			})
			if tc.cacheType != "" && tc.cacheType != "str" {
				const part = "xl/worksheets/sheet1.xml"
				xml := string(sitParts(t, base)[part])
				base = workbookEdited(t, base, "", map[string]string{
					part: strings.Replace(xml, `r="A5" t="str"`, `r="A5" t="`+tc.cacheType+`"`, 1),
				})
			}
			s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
			s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
			s.send("Replace the exact prefix in Data", true)
			call := s.agent()
			generation := s.acquire(call)
			result, refused := s.toolCall(call, "craft_sheet_apply", map[string]any{
				"generation": generation, "base_version": "1", "request_id": "replace-cache-retype",
				"commands": sitCommands(sitCmd("range.replace", map[string]any{
					"sheet": "Data", "range": "A1:A6", "find": "A_", "replace": tc.replace, "match": "prefix",
				})),
			})
			if tc.cacheType == "e" {
				if !refused || !strings.Contains(result, "formula_cache_type") || s.head() != 1 ||
					len(s.opsRows()) != 0 || !bytes.Equal(s.stored(1), base) {
					t.Fatalf("refusal published or lost the reason: refused=%t head=%d result=%s", refused, s.head(), result)
				}
				return
			}
			var receipt craftNativeChatApplyResult
			if refused || json.Unmarshal([]byte(result), &receipt) != nil || receipt.Version != 2 ||
				receipt.ChangedCells != 3 || !receipt.Undoable || s.head() != 2 {
				t.Fatalf("range replace: %s", result)
			}
			persisted := s.stored(2)
			warm, release, err := engine.Open(t.Context(), persisted)
			if err != nil {
				t.Fatal(err)
			}
			engine.Discard(warm)
			release()
			cold, release, err := engine.Open(t.Context(), persisted)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			changed, err := cold.ReadRange(t.Context(), "'Data'!A1:B6", false)
			want := [][]any{
				{tc.replace + "007", "A_outside"},
				{tc.replace + "=1+1", nil},
				{"a_small", nil},
				{"inside A_label", nil},
				{tc.value, nil},
				{tc.replace + "'quoted", nil},
			}
			if err != nil || !reflect.DeepEqual(changed.Values, want) {
				t.Fatalf("cold reopen: got %#v, want %#v (%v)", changed.Values, want, err)
			}
			if tc.formula != "" {
				formula, _, _ := sitFormula(tc.formula)
				got, err := cold.GetCell(t.Context(), "'Data'!A5")
				if err != nil || got.Formula != "="+formula || got.Value != tc.value {
					t.Fatalf("untouched formula after reopen: %+v (%v)", got, err)
				}
			}
		})
	}
}

func TestSheetITChatRangeReplaceWideAndRejectsOversizedPlans(t *testing.T) {
	engine := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	cells := sitCells{}
	for col := 1; col <= 65; col++ {
		cells[craftUndoA1(col, 1)] = fmt.Sprintf("A_%03d", col)
	}
	for row := 2; row <= 130; row += 2 {
		cells[craftUndoA1(1, row)] = "A_sparse"
	}
	s := newSheetITScenarioWithWorkbook(t, realSheetTestNamedWorkbook(t, "Data", cells), "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	var applyCalls atomic.Int32
	s.m.config.AgentApply = func(ctx context.Context, profile CraftNativeDocumentProfile, raw []byte, commands json.RawMessage) ([]byte, error) {
		applyCalls.Add(1)
		return adapter.Apply(ctx, profile, raw, commands)
	}
	s.m.config.AgentInspect = func(ctx context.Context, profile CraftNativeDocumentProfile, raw []byte, query json.RawMessage) (json.RawMessage, error) {
		var count int
		if err := s.f.rig.db.QueryRowContext(ctx, "SELECT count(*) FROM artifact_storage_reservations").Scan(&count); err != nil || count != 0 {
			t.Errorf("replace read reserved storage before finishing its plan: %d, %v", count, err)
		}
		return adapter.Inspect(ctx, profile, raw, query)
	}
	s.send("Replace the prefix across the first row", true)
	call := s.agent()
	generation := s.acquire(call)
	apply := func(id, address, replacement string) (string, bool) {
		t.Helper()
		return s.toolCall(call, "craft_sheet_apply", map[string]any{
			"generation": generation, "base_version": "1", "request_id": id, "commands": sitCommands(
				sitCmd("range.replace", map[string]any{"sheet": "Data", "range": address, "find": "A_", "replace": replacement, "match": "prefix"}),
			),
		})
	}
	for _, tc := range []struct{ id, address, replacement string }{
		{"too-many-disjoint-blocks", "A2:A130", "Item_"},
		{"expanded-byte-limit", "A1:BM1", strings.Repeat("x", 8192)},
	} {
		result, refused := apply(tc.id, tc.address, tc.replacement)
		if !refused || s.head() != 1 || len(s.opsRows()) != 0 || applyCalls.Load() != 0 {
			t.Fatalf("%s: refusal=%v head=%d engine calls=%d: %s", tc.id, refused, s.head(), applyCalls.Load(), result)
		}
	}
	answer, refused := apply("wide", "A1:BM1", "Item_")
	var result craftNativeChatApplyResult
	if err := json.Unmarshal([]byte(answer), &result); err != nil || refused || result.ChangedCells != 65 || result.Version != 2 ||
		!reflect.DeepEqual(result.Summary.Ranges, []string{"'Data'!A1:BM1"}) || applyCalls.Load() != 1 {
		t.Fatalf("wide replacement: refused=%v engine calls=%d response=%s err=%v", refused, applyCalls.Load(), answer, err)
	}
}

func TestSheetITChatFormulaApplyAndNoOpReplayFromDurableReceipt(t *testing.T) {
	engine := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	base := realSheetTestWorkbook(t, sitCells{"B8": `="A_"&E8|A_8`, "E8": "8", "C8": "5"})
	s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
	s.send("Edit the attached Sheet", true)
	call := s.agent()
	generation := s.acquire(call)
	request := map[string]any{
		"generation": generation, "base_version": "1", "request_id": "mixed-formula",
		"commands": sitCommands(
			sitCmd("cell.set", map[string]any{"sheet": "L", "cell": "B8", "input": `="Item_"&E8`}),
			sitCmd("cell.set", map[string]any{"sheet": "L", "cell": "C8", "input": 8}),
		),
	}
	saved := s.tool(call, "craft_sheet_apply", request)
	if s.head() != 2 {
		t.Fatalf("head: %d, receipt: %s", s.head(), saved)
	}
	// Simulate losing the in-process attempts. A receipt lookup must not use
	// the old entry or require the model to acquire a new lease to replay.
	s.m.mu.Lock()
	for _, entry := range s.m.runs {
		entry.tool = nil
	}
	s.m.mu.Unlock()
	s.m.config.AgentApply = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) ([]byte, error) {
		t.Error("durable replay invoked the engine")
		return nil, ErrCraftNativeAgentEngine
	}
	if replay := s.tool(call, "craft_sheet_apply", request); replay != saved || s.head() != 2 {
		t.Fatalf("replay changed the published result: %s / %s", saved, replay)
	}
	changed := map[string]any{}
	for k, v := range request {
		changed[k] = v
	}
	changed["commands"] = sitCommands(sitCmd("cell.set", map[string]any{"sheet": "L", "cell": "B8", "input": "different"}))
	if response, refused := s.toolCall(call, "craft_sheet_apply", changed); !refused ||
		!strings.Contains(response, CraftSheetReasonStale) || s.head() != 2 {
		t.Fatalf("changed payload accepted: %s", response)
	}

	generation = s.acquire(call)
	noop := map[string]any{
		"generation": generation, "base_version": "2", "request_id": "noop-formula",
		"commands": sitCommands(sitCmd("range.replace", map[string]any{
			"sheet": "L", "range": "B8", "find": "A_", "replace": "Item_", "match": "formula_literal_prefix",
		})),
	}
	result := s.tool(call, "craft_sheet_apply", noop)
	s.m.mu.Lock()
	for _, entry := range s.m.runs {
		entry.tool = nil
	}
	s.m.mu.Unlock()
	if repeat := s.tool(call, "craft_sheet_apply", noop); repeat != result || s.head() != 2 {
		t.Fatalf("no-op replay changed the result or head: %s / %s", result, repeat)
	}
}

func TestSheetITRealtimeFormulaCommitAfterNoOp(t *testing.T) {
	engine := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	base := realSheetTestWorkbook(t, sitCells{"B8": `="A_"&E8|A_8`, "E8": "8"})
	s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
	s.send("Change the prefix on the attached Sheet", true)
	call, admission := s.agent(), s.realtimeAdmission()
	generation := s.acquire(call)
	next := craftNativeOpenStreamHandler(t, s.f.rig, s.human, admission.SessionToken, func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("slug", "sheet-own")
		s.m.human.events(w, r)
	})
	if event, data := next(); event != "sheet_agent_presence_snapshot" || data["committed_version"] != nil {
		t.Fatalf("initial head notification: %s %v", event, data)
	}

	apply := func(requestID, match string, version int64, changed int) {
		t.Helper()
		raw, refused := s.toolCall(call, "craft_sheet_apply", map[string]any{
			"generation": generation, "base_version": "1", "request_id": requestID,
			"commands": sitCommands(sitCmd("range.replace", map[string]any{
				"sheet": "L", "range": "B8", "find": "A_", "replace": "Item_", "match": match,
			})),
		})
		var result craftNativeChatApplyResult
		if refused || json.Unmarshal([]byte(raw), &result) != nil || result.ChangedCells != changed || s.head() != version {
			t.Fatalf("%s: refused=%v head=%d result=%s", match, refused, s.head(), raw)
		}
	}
	apply("realtime-prefix-noop", "prefix", 1, 0)
	apply("realtime-formula-prefix", "formula_literal_prefix", 2, 1)
	for i := 0; i < 8; i++ {
		event, data := next()
		if event != "sheet_agent_presence_snapshot" {
			continue
		}
		if data["committed_version"] != "2" {
			t.Fatalf("expected the formula commit alone: %s %v", event, data)
		}
		return
	}
	t.Fatal("open Sheet did not receive the committed formula version")
}

func TestSheetITRealtimeSlowSaveAcrossRenewalWithTheRealEngine(t *testing.T) {
	engine := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	base := realSheetTestWorkbook(t, sitCells{"B8": "=1+1|2", "B10": "=2+2|4"})
	submitted := realSheetTestWorkbook(t, sitCells{"B8": "=20+1|21", "B10": "=30+1|31"})
	s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
	s.human = craftNativeFreshContext(t, s.f.rig, s.human, 5*time.Minute)
	s.send("Change B8", true)
	call, editor := s.agent(), s.realtimeAdmission()
	result, refused := s.toolCall(call, "craft_sheet_apply", map[string]any{
		"generation": s.acquire(call), "base_version": "1", "request_id": "agent-before-renewal",
		"commands": sitCommands(sitCmd("range.setValues", map[string]any{"sheet": "L", "range": "B8", "values": [][]string{{"=10+1"}}})),
	})
	if refused || s.head() != 2 {
		t.Fatalf("agent write: %s", result)
	}

	mergeStarted, releaseMerge := make(chan struct{}), make(chan struct{})
	var entered, released sync.Once
	unblock := func() { released.Do(func() { close(releaseMerge) }) }
	defer unblock()
	s.m.config.AgentApply = func(ctx context.Context, profile CraftNativeDocumentProfile, workbook []byte, commands json.RawMessage) ([]byte, error) {
		if craftNativeUndo(ctx) {
			entered.Do(func() { close(mergeStarted) })
			select {
			case <-releaseMerge:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return adapter.Apply(ctx, profile, workbook, commands)
	}
	saved := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		saved <- s.humanSaveWith(editor.SessionToken, editor.Generation, "1", submitted, "human-before-renewal", "",
			map[string]string{"X-Craft-Touched": `["'L'!B8","'L'!B10"]`})
	}()
	select {
	case <-mergeStarted:
	case w := <-saved:
		t.Fatalf("save returned before the merge: %d %s", w.Code, w.Body)
	case <-time.After(15 * time.Second):
		t.Fatal("save did not reach the WASI merge")
	}

	fresh := craftNativeFreshContext(t, s.f.rig, s.human, 10*time.Minute)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/pages/sheet-own/craft/sessions/reauthorize", nil).WithContext(fresh)
	request.SetPathValue("slug", "sheet-own")
	request.Header.Set("X-Craft-Session", editor.SessionToken)
	renewal := httptest.NewRecorder()
	s.m.human.reauthorize(renewal, request)
	if renewal.Code != http.StatusOK || !strings.Contains(renewal.Body.String(), `"renewed":true`) {
		t.Fatalf("reauthorization: %d %s", renewal.Code, renewal.Body)
	}
	unblock()
	select {
	case w := <-saved:
		var merged craftRealtimeMerged
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &merged) != nil || merged.Receipt.BaseVersion != "2" ||
			merged.Receipt.Version != "3" || !reflect.DeepEqual(merged.Overlap, []craftSheetRange{{Sheet: "L", A1: "B8"}}) ||
			!bytes.Equal(merged.Bytes, s.stored(3)) {
			t.Fatalf("save across renewal: %d %s", w.Code, w.Body)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("save did not finish after reauthorization")
	}

	cold, release, err := engine.Open(t.Context(), s.stored(3))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for cell, formula := range map[string]string{"B8": "=10+1", "B10": "=30+1"} {
		actual, err := cold.GetCell(t.Context(), "'L'!"+cell)
		if err != nil || actual.Formula != formula {
			t.Fatalf("reopened %s: formula %q, want %q (%v)", cell, actual.Formula, formula, err)
		}
	}
}
