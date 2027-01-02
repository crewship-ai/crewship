package api

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

type keptCellsRig struct {
	*sitScenario
	call       func(string, any) (string, bool, json.RawMessage)
	generation string
	person     craftNativeSessionResponse
}

func newKeptCellsRig(t *testing.T) *keptCellsRig {
	t.Helper()
	s := newSheetITScenario(t)
	s.send("Mark item 7 done", true)
	call := s.agent()
	return &keptCellsRig{sitScenario: s, call: call, generation: s.acquire(call), person: s.realtimeAdmission()}
}

// save is the person's own save of one cell over the current version.
func (r *keptCellsRig) save(cell, value string) {
	r.t.Helper()
	cells, before := r.headSheets(r.person.SessionToken), r.head()
	cells["L"][cell] = value
	w := r.humanSaveWith(r.person.SessionToken, r.person.Generation, strconv.FormatInt(before, 10), sitWorkbook(cells["L"], cells["Other"]),
		"person-save-of-"+cell+"-"+strconv.FormatInt(before, 10), "", map[string]string{"X-Craft-Touched": `["'L'!` + cell + `"]`})
	if w.Code != 200 || r.head() != before+1 {
		r.t.Fatalf("the person's save of %s: %d %s", cell, w.Code, w.Body)
	}
}

func (r *keptCellsRig) apply(base, request, command string, params map[string]any) (string, bool) {
	params["sheet"] = "L"
	return r.toolCall(r.call, "craft_sheet_apply", map[string]any{"generation": r.generation, "base_version": base, "request_id": request, "commands": sitCommands(sitCmd(command, params))})
}

func (r *keptCellsRig) kept(answer string, refused bool, head int64, ranges ...string) {
	r.t.Helper()
	var got struct {
		Reason string
		Ranges []string
		Cells  int
		Error  string
	}
	if !refused || json.Unmarshal([]byte(answer), &got) != nil || got.Reason != CraftSheetReasonCellsChanged || !reflect.DeepEqual(got.Ranges, ranges) || got.Cells != len(ranges) || !strings.Contains(got.Error, "the whole request was refused") || r.head() != head {
		r.t.Fatalf("refused=%v head %d, want %d and %v: %s", refused, r.head(), head, ranges, answer)
	}
	if strings.Contains(answer, "secret") {
		r.t.Fatalf("the answer carries the person's value: %s", answer)
	}
}

func TestSheetITAgentKeepsCellsThePersonChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		cell, command string
		params        map[string]any
	}{
		"the same cell":    {"B8", "cell.set", map[string]any{"cell": "B8", "input": "agent"}},
		"part of a range":  {"B8", "range.setValues", map[string]any{"range": "B6:B9", "values": [][]string{{"a6"}, {"a7"}, {"a8"}, {"a9"}}}},
		"a formula":        {"B8", "cell.set", map[string]any{"cell": "B8", "input": "=1+1"}},
		"cleared cells":    {"B8", "range.clear", map[string]any{"range": "B2:B9"}},
		"a bulk replace":   {"B8", "range.replace", map[string]any{"range": "B2:B9", "find": "secret", "replace": "agent", "match": "prefix"}},
		"an emptied cell":  {"B8", "cell.set", map[string]any{"cell": "B8", "input": "agent"}},
		"a cell beside it": {"C2", "range.setValues", map[string]any{"range": "B2:C2", "values": [][]string{{"b2", "c2"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newKeptCellsRig(t)
			value := "secret of the person"
			if name == "an emptied cell" {
				value = ""
			}
			r.save(tc.cell, value)
			before := r.headSheets(r.person.SessionToken)
			answer, refused := r.apply("1", "over-the-person", tc.command, tc.params)
			r.kept(answer, refused, 2, "'L'!"+tc.cell)
			if got := r.headSheets(r.person.SessionToken); !reflect.DeepEqual(got, before) {
				t.Fatalf("part of the refused change was saved: %v", got)
			}
			// Having read what the person wrote, the agent may change it.
			if answer, refused = r.apply("2", "after-a-new-read", tc.command, tc.params); refused || r.head() != 3 {
				t.Fatalf("after a new read: %s", answer)
			}
		})
	}
}

// One request with a cell the person changed and cells they did not: all of it
// is refused, and the agent is told so.
func TestSheetITAgentRequestIsRefusedAsAWhole(t *testing.T) {
	r := newKeptCellsRig(t)
	r.save("B8", "secret of the person")
	before := r.headSheets(r.person.SessionToken)
	answer, refused := r.toolCall(r.call, "craft_sheet_apply", map[string]any{"generation": r.generation, "base_version": "1", "request_id": "bulk-change", "commands": sitCommands(
		sitCmd("cell.set", map[string]any{"sheet": "L", "cell": "B2", "input": "agent"}),
		sitCmd("range.setValues", map[string]any{"sheet": "L", "range": "B7:B9", "values": [][]string{{"a7"}, {"a8"}, {"a9"}}}),
		sitCmd("cell.set", map[string]any{"sheet": "Other", "cell": "A2", "input": "agent"}),
	)})
	r.kept(answer, refused, 2, "'L'!B8")
	if got := r.headSheets(r.person.SessionToken); !reflect.DeepEqual(got, before) {
		t.Fatalf("cells beside the person's were saved: %v", got)
	}
}

func TestSheetITAgentChangesOtherCells(t *testing.T) {
	r := newKeptCellsRig(t)
	r.save("B3", "person")
	// Typed and put back: nothing of the person's is lost there.
	r.save("B8", "person")
	r.save("B8", "open")
	if answer, refused := r.apply("1", "another-cell", "cell.set", map[string]any{"cell": "B8", "input": "agent"}); refused || r.head() != 5 {
		t.Fatal(answer)
	}
	if got := r.headSheets(r.person.SessionToken)["L"]; got["B3"] != "person" || got["B8"] != "agent" {
		t.Fatal(got)
	}
}

// The agent's own earlier change is not the person's: it may write there again
// from its own version. From an older one it is told to read again, and not
// that a person changed the cell.
func TestSheetITAgentChangesItsOwnCellTwice(t *testing.T) {
	r := newKeptCellsRig(t)
	r.save("B3", "person")
	again := map[string]any{"cell": "B8", "input": "second"}
	if answer, refused := r.apply("1", "own-cell-first", "cell.set", map[string]any{"cell": "B8", "input": "first"}); refused || r.head() != 3 {
		t.Fatal(answer)
	}
	if answer, refused := r.apply("1", "own-cell-from-an-older-read", "cell.set", again); !refused || !strings.Contains(answer, `"reason":"stale"`) || r.head() != 3 {
		t.Fatal(answer)
	}
	if answer, refused := r.apply("3", "own-cell-second", "cell.set", again); refused || r.head() != 4 {
		t.Fatal(answer)
	}
	if got := r.headSheets(r.person.SessionToken)["L"]; got["B3"] != "person" || got["B8"] != "second" {
		t.Fatal(got)
	}
}

// The person changed the cell after the agent did, to a value of their own or
// back to the one before the agent.
func TestSheetITAgentKeepsWhatThePersonChangedAfterIt(t *testing.T) {
	for name, value := range map[string]string{"another value": "secret of the person", "the value before the agent": "open"} {
		t.Run(name, func(t *testing.T) {
			r := newKeptCellsRig(t)
			if answer, refused := r.apply("1", "agent-first", "cell.set", map[string]any{"cell": "B8", "input": "agent"}); refused || r.head() != 2 {
				t.Fatal(answer)
			}
			r.save("B8", value)
			answer, refused := r.apply("2", "from-its-own-version", "cell.set", map[string]any{"cell": "B8", "input": "agent again"})
			r.kept(answer, refused, 3, "'L'!B8")
			if got := r.headSheets(r.person.SessionToken)["L"]["B8"]; got != value {
				t.Fatal(got)
			}
			if answer, refused := r.apply("3", "after-a-new-read", "cell.set", map[string]any{"cell": "B8", "input": "agent again"}); refused || r.head() != 4 {
				t.Fatal(answer)
			}
		})
	}
}

// The person's save lands after the comparison, while the engine works.
func TestSheetITAgentKeepsACellSavedDuringTheChange(t *testing.T) {
	r := newKeptCellsRig(t)
	original := r.m.config.AgentApply
	var once atomic.Bool
	r.m.config.AgentApply = func(ctx context.Context, p CraftNativeDocumentProfile, workbook []byte, commands json.RawMessage) ([]byte, error) {
		out, err := original(ctx, p, workbook, commands)
		if once.CompareAndSwap(false, true) {
			r.save("B8", "secret of the person")
		}
		return out, err
	}
	answer, refused := r.apply("1", "racing-change", "cell.set", map[string]any{"cell": "B8", "input": "agent"})
	r.kept(answer, refused, 2, "'L'!B8")
	if got := r.headSheets(r.person.SessionToken)["L"]["B8"]; got != "secret of the person" {
		t.Fatal(got)
	}
}

// After an inserted row an old address names another cell, so the change is
// refused although no address matches.
func TestSheetITAgentStopsAfterAnInsertedRow(t *testing.T) {
	r := newKeptCellsRig(t)
	cells := r.headSheets(r.person.SessionToken)
	shifted := sitCells{}
	for address, value := range cells["L"] {
		col, row := sitColRow(address)
		if row >= 5 {
			row++
		}
		shifted[sitAddress(col, row)] = value
	}
	w := r.humanSaveWith(r.person.SessionToken, r.person.Generation, "1", sitWorkbook(shifted, cells["Other"]), "person-inserts-a-row", "", nil)
	if w.Code != 200 || r.head() != 2 {
		t.Fatalf("the person's inserted row: %d %s", w.Code, w.Body)
	}
	answer, refused := r.apply("1", "old-address", "cell.set", map[string]any{"cell": "B8", "input": "agent"})
	if !refused || !strings.Contains(answer, CraftSheetReasonConsentStale) || r.head() != 2 {
		t.Fatalf("refused=%v head %d: %s", refused, r.head(), answer)
	}
}
