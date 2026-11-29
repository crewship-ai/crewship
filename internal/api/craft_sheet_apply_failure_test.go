package api

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

// Like the production manager, this engine keeps a session for the same
// content until the adapter discards it. The underlying session edits a real
// synthetic workbook archive.
type sheetFailureEngine struct {
	sitEngine
	mu     sync.Mutex
	cached *sheetFailureSession
	base   []byte
}

func (e *sheetFailureEngine) Open(ctx context.Context, base []byte) (CraftNativeSheetSession, func(), error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cached != nil {
		if !bytes.Equal(e.base, base) {
			return nil, nil, craftsession.ErrInvalid
		}
		return e.cached, func() {}, nil
	}
	session, release, err := e.sitEngine.Open(ctx, base)
	if err != nil {
		return nil, nil, err
	}
	opens, _ := e.sitEngine.count()
	e.cached = &sheetFailureSession{CraftNativeSheetSession: session, number: opens}
	e.base = base
	return e.cached, release, nil
}

func (e *sheetFailureEngine) Discard(CraftNativeSheetSession) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cached = nil
}

type sheetFailureSession struct {
	CraftNativeSheetSession
	number int
}

func (s *sheetFailureSession) Apply(ctx context.Context, ops []CraftNativeSheetWrite) (int, error) {
	count, err := s.CraftNativeSheetSession.Apply(ctx, ops)
	if err == nil && s.number == 1 {
		return count, craftsession.ErrLost
	}
	return count, err
}

func (s *sheetFailureSession) Snapshot(ctx context.Context) ([]byte, error) {
	switch s.number {
	case 2:
		return nil, craftsession.ErrInvalidOutput
	case 3:
		return nil, &craftsession.FidelityLossError{Parts: []craftsession.FidelityPart{
			{Code: "package_edit", Count: 1, Part: "worksheet", Element: "worksheet", Check: "non_cell_change"},
		}}
	default:
		return s.CraftNativeSheetSession.Snapshot(ctx)
	}
}

func TestSheetITApplyFailureReceiptsAndCleanLargeRetry(t *testing.T) {
	s := newSheetITScenario(t)
	engine := &sheetFailureEngine{}
	adapter := NewCraftNativeSheetAgentAdapter(engine)
	s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
	s.send("Update workbook values", true)
	call := s.agent()
	generation := s.acquire(call)
	db := s.f.rig.db

	for _, failure := range []struct {
		id     string
		phase  sheetApplyFailurePhase
		cause  string
		reason string
		state  string
	}{
		{"write", sheetApplyWrite, "lost", CraftSheetReasonEngineFailed, "retryable"},
		{"snapshot", sheetApplySnapshot, "invalid_output", CraftSheetReasonEngineFailed, "retryable"},
		{"fidelity", sheetApplySnapshot, "refused", CraftSheetReasonFidelityLoss, "refused"},
	} {
		request := sitApply(generation, failure.id)
		answer, refused := s.toolCall(call, "craft_sheet_apply", request)
		if !refused || !strings.Contains(answer, failure.reason) || s.head() != 1 || len(s.opsRows()) != 0 {
			t.Fatalf("%s refusal changed the saved workbook: %s", failure.id, answer)
		}
		if failure.id == "fidelity" && !strings.Contains(answer, "non_cell_change") {
			t.Fatalf("fidelity detail missing: %s", answer)
		}
		var persisted []byte
		var state, reason string
		var saved bool
		if err := db.QueryRow(`SELECT state, reason, failure_receipt, receipt IS NOT NULL
			FROM chat_sheet_apply_audits WHERE run_id=? AND request_id=?`, s.resolver.runID, failure.id).
			Scan(&state, &reason, &persisted, &saved); err != nil {
			t.Fatal(err)
		}
		want := sheetApplyFailureReceipt{
			Phase: failure.phase, Cause: failure.cause, RunID: s.resolver.runID, PageID: "sheet-own", BaseVersion: 1,
		}
		if state != failure.state || reason != failure.reason || saved || !bytes.Equal(persisted, want.encode()) {
			t.Fatalf("%s audit: %s %s saved=%t failure=%s", failure.id, state, reason, saved, persisted)
		}
	}

	const cells = 120
	values := make([][]int, cells)
	for i := range values {
		values[i] = []int{i + 1}
	}
	request := map[string]any{
		"generation": generation, "base_version": "1", "request_id": "large",
		"commands": sitCommands(sitCmd("range.setValues", map[string]any{"sheet": "L", "range": "E1:E120", "values": values})),
	}
	answer := s.tool(call, "craft_sheet_apply", request)
	var result craftNativeChatApplyResult
	if err := json.Unmarshal([]byte(answer), &result); err != nil || result.ChangedCells != cells ||
		result.Version != 2 || s.head() != 2 || len(s.opsRows()) != 1 {
		t.Fatalf("large write did not commit exactly once: %s", answer)
	}
	opens, applies := engine.count()
	if opens != 4 || applies != 4 {
		t.Fatalf("expected a fresh worker for each attempt, opened=%d applied=%d", opens, applies)
	}
	before := sitParseSheet(string(sitParts(t, s.v1)["xl/worksheets/sheet1.xml"]))
	after := sitParseSheet(string(sitParts(t, s.stored(2))["xl/worksheets/sheet1.xml"]))
	if after["B8"] != before["B8"] || after["E120"] != "120" {
		t.Fatal("failed edits leaked into the committed workbook or the large write was incomplete")
	}
}
