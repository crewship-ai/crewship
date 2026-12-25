//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/storageheadroom"
)

func TestHostedGridcraftMCPWriteTransaction(t *testing.T) {
	base := realSheetTestWorkbook(t, sitCells{
		"B8": `="A_"&E8|A_8`, "B9": `="A_"&E9|A_9`, "E8": "8", "E9": "9",
	})
	exerciseHostedGridCraftWrite(t, base, 2, true, false, false)
}

// replace_in_range on the hosted path: the agent sends only the prefix, the
// host resolves one write_range over the matching formulas of the read base.
func TestHostedGridcraftMCPReplaceTransaction(t *testing.T) {
	cells := sitCells{"B11": "Total"}
	for row := 8; row <= 10; row++ {
		cells[fmt.Sprintf("B%d", row)] = fmt.Sprintf(`="A_"&E%d|A_%d`, row, row)
		cells[fmt.Sprintf("E%d", row)] = fmt.Sprint(row)
	}
	exerciseHostedGridCraftWrite(t, realSheetTestWorkbook(t, cells), 3, false, false, true)
}

const clearTestFilter = `<autoFilter ref="A7:B9"><filterColumn colId="0"><filters><filter val="keep"/></filters></filterColumn></autoFilter>`

func TestHostedGridcraftMCPClearTransaction(t *testing.T) {
	base := realSheetTestWorkbook(t, sitCells{"A7": "Category", "B7": "Amount", "A8": "keep", "A9": "hide", "B8": "8", "B9": "9", "E8": "retained"})
	parts := sitParts(t, base)
	const sheetPart = "xl/worksheets/sheet1.xml"
	const typesPart = "[Content_Types].xml"
	const relsPart = "xl/_rels/workbook.xml.rels"
	sheet := strings.Replace(string(parts[sheetPart]), `<c r="B8">`, `<c r="B8" s="1">`, 1)
	sheet = strings.Replace(sheet, `<row r="9">`, `<row r="9" hidden="1">`, 1)
	sheet = strings.Replace(sheet, "</worksheet>", clearTestFilter+"</worksheet>", 1)
	styles := `<styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
		`<fonts count="1"><font><sz val="11"/><name val="Calibri"/></font></fonts>` +
		`<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>` +
		`<borders count="1"><border/></borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>` +
		`<cellXfs count="2"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/><xf numFmtId="2" fontId="0" fillId="0" borderId="0" xfId="0" applyNumberFormat="1"/></cellXfs></styleSheet>`
	base = workbookEdited(t, base, "", map[string]string{
		sheetPart:       sheet,
		"xl/styles.xml": styles,
		typesPart: strings.Replace(string(parts[typesPart]), "</Types>",
			`<Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/></Types>`, 1),
		relsPart: strings.Replace(string(parts[relsPart]), "</Relationships>",
			`<Relationship Id="rIdStyles" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`, 1),
	})
	exerciseHostedGridCraftWrite(t, base, 2, false, true, false)
}

// loadGridCraftTools reads the engine's tool list as the server does when it
// starts. Until then a run is told that the engine is still starting.
func loadGridCraftTools(t *testing.T, m *craftNativeAgentManager) {
	t.Helper()
	m.preloadGridCraftTools()
	m.gridCraftLists.mu.Lock()
	entry := m.gridCraftLists.current
	m.gridCraftLists.mu.Unlock()
	if entry == nil {
		t.Fatal("the engine's tool list is not read ahead")
	}
	if _, reason := m.gridCraftLists.wait(t.Context(), entry, 2*time.Minute); reason != "" {
		t.Fatal("the engine's tool list: ", reason)
	}
}

func exerciseHostedGridCraftWrite(t *testing.T, base []byte, count int, checkStorageRefusal, clear, replace bool) {
	t.Helper()
	var fullDisk atomic.Bool
	if checkStorageRefusal {
		// The synthetic transaction must not depend on free space on the CI host.
		restoreProbe := storageheadroom.SetUsageForTest(func(string) (diskusage.Stats, error) {
			if fullDisk.Load() {
				return diskusage.Stats{}, nil
			}
			return diskusage.Stats{FreeBytes: 1 << 40}, nil
		})
		t.Cleanup(restoreProbe)
	}
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatal("missing test engine")
	}
	digest := sha256.Sum256(module)
	var rejectOpen atomic.Bool
	var budget craftsession.WorkerBudget
	launch := craftsession.ExecLauncher("gridcraft", path, hex.EncodeToString(digest[:]), 1024)
	manager := craftsession.NewManager(craftsession.Config{
		Launch: func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
			if rejectOpen.Load() {
				return nil, craftsession.ErrLost
			}
			return launch(ctx, dir, args)
		},
		HostedGridcraft: true,
		WorkerBudget:    &budget,
	})
	defer manager.Close()
	legacy := newRealSheetEngine(t)
	adapter := NewCraftNativeSheetAgentAdapter(legacy)
	s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	s.m.config.AgentApply, s.m.config.AgentInspect = adapter.Apply, adapter.Inspect
	human := s.humanSession()
	s.send("Change the attached workbook", true)
	a := s.f.a
	master := s.f.pages.artifactMasterToken
	crew := internaltoken.DeriveCrewToken(master, a.WorkspaceID, a.CrewID)
	runKey := internaltoken.DeriveAgentRunKey(master, a.WorkspaceID, a.CrewID)
	bearer := internaltoken.DeriveAgentRunToken(runKey, a.WorkspaceID, a.AgentID, s.resolver.runID)
	const route = "/api/v1/internal/craft-native/gridcraft-mcp"
	s.m.config.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return manager }
	s.m.config.GridCraftMCPPilot = func(context.Context, string, string) bool { return true }
	var writeEnabled atomic.Bool
	s.m.config.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return writeEnabled.Load() }
	router := s.host.Config.Handler.(*Router)
	router.mux.Handle("POST "+route, s.resolver.internal.requireInternal(withHostChatOrigin(http.HandlerFunc(s.m.gridCraftMCP))))
	client := &http.Client{Timeout: 170 * time.Second}
	var session string
	rpc := func(method string, id int, params any) (json.RawMessage, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		req, err := http.NewRequestWithContext(t.Context(), "POST", s.host.URL+route, bytes.NewReader(body))
		if err != nil {
			t.Fatal("request")
		}
		req.Header.Set("X-Internal-Token", crew)
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		reply, err := client.Do(req)
		if err != nil {
			t.Fatal("receiver request", err)
		}
		defer reply.Body.Close()
		var envelope struct {
			Result json.RawMessage
		}
		raw, err := io.ReadAll(reply.Body)
		if reply.StatusCode != http.StatusOK || err != nil || json.Unmarshal(raw, &envelope) != nil || len(envelope.Result) == 0 {
			t.Fatalf("receiver %s HTTP %d", method, reply.StatusCode)
		}
		return envelope.Result, reply.Header.Get("Mcp-Session-Id")
	}
	address := fmt.Sprintf("L!B8:B%d", count+7)
	values := make([][]string, count)
	for i := range values {
		values[i] = []string{fmt.Sprintf(`="Item_"&E%d`, i+8)}
	}
	receiveTool := func(id int, receipt, name string, args map[string]any) (craftNativeChatApplyResult, string) {
		t.Helper()
		var out craftNativeChatApplyResult
		if receipt != "" {
			args["read_receipt"] = receipt
		}
		raw, _ := rpc("tools/call", id, map[string]any{"name": name, "arguments": args})
		var response struct {
			IsError bool
			Content []struct{ Text string }
		}
		if json.Unmarshal(raw, &response) != nil || len(response.Content) != 1 {
			t.Fatal("MCP reply shape")
		}
		if response.IsError {
			var refusal struct{ Reason string }
			_ = json.Unmarshal([]byte(response.Content[0].Text), &refusal)
			return out, refusal.Reason
		}
		if json.Unmarshal([]byte(response.Content[0].Text), &out) != nil {
			t.Fatal("typed receipt")
		}
		return out, ""
	}
	receive := func(id int, receipt string, edit [][]string) (craftNativeChatApplyResult, string) {
		return receiveTool(id, receipt, "write_range", map[string]any{"range": address, "values": edit})
	}
	if _, reason := receive(1, "", values); reason != gridCraftMCPCapabilityUnavailable || s.head() != 1 {
		t.Fatal("default-off write", reason)
	}
	policy := &craftapps.Policy{Locked: map[string]bool{craftapps.Agents: true}}
	s.m.human.apps = newCraftAppsGate(policy, s.f.rig.db)
	setPolicy := func(desired craftapps.Desired, drain time.Duration) {
		t.Helper()
		if _, _, err := policy.Set(t.Context(), s.f.rig.db, craftapps.Sheet, desired, "test-admin", drain); err != nil {
			t.Fatal(err)
		}
	}
	setPolicy(craftapps.Enabled, 0)
	writeEnabled.Store(true)
	loadGridCraftTools(t, s.m)
	_, session = rpc("initialize", 2, struct{}{})
	if session == "" {
		t.Fatal("write pilot did not start a session")
	}
	catalog, _ := rpc("tools/list", 3, struct{}{})
	if !strings.Contains(string(catalog), `"name":"write_range"`) || !strings.Contains(string(catalog), `"read_receipt"`) {
		t.Fatal("write tools missing receipt contract")
	}
	read := func(id int) string {
		t.Helper()
		raw, _ := rpc("tools/call", id, map[string]any{"name": "read_range", "arguments": map[string]any{"range": address, "formulas": true}})
		var response struct {
			IsError bool
			Content []struct{ Text string }
		}
		if json.Unmarshal(raw, &response) != nil || response.IsError || len(response.Content) != 2 {
			t.Fatal("read receipt missing")
		}
		receipt, ok := strings.CutPrefix(response.Content[1].Text, "GridCraft read_receipt for this workbook revision: ")
		if !ok {
			t.Fatal("read receipt shape")
		}
		return receipt
	}
	if _, reason := receive(4, "", values); reason != "read_receipt_required" || s.head() != 1 {
		t.Fatal("write admitted without a read receipt", reason)
	}
	receipt := read(5)
	if replace {
		// Texts meant as values: E8 is read by a formula, G1 by none.
		for i, c := range []struct {
			tool, at string
			value    any
			why      string
		}{
			{"write_range", "'L'!E8", [][]string{{"1,5"}}, "send 1.5 without quotes"},
			{"set_cell", "'L'!E8", "100 Kč", "send 100 without quotes"},
			{"set_cell", "'L'!G1", "5.6.2026", "=DATE(2026,6,5)"},
		} {
			args := map[string]any{"read_receipt": receipt, "range": c.at, "values": c.value}
			if c.tool == "set_cell" {
				args = map[string]any{"read_receipt": receipt, "cell": c.at, "input": c.value}
			}
			raw, _ := rpc("tools/call", 40+i, map[string]any{"name": c.tool, "arguments": args})
			if !strings.Contains(string(raw), c.why) || !strings.Contains(string(raw), CraftSheetReasonInvalid) || s.head() != 1 {
				t.Fatalf("%s %v: head %d, %s", c.tool, c.value, s.head(), raw)
			}
		}
		replaceRange := func(id int, find string) (craftNativeChatApplyResult, string) {
			// The range reaches the literal in B11, which does not match.
			return receiveTool(id, receipt, gridCraftMCPReplaceTool, map[string]any{"range": fmt.Sprintf("'L'!B8:B%d", count+8), "find": find, "replace": "Loan_"})
		}
		if !strings.Contains(string(catalog), `"name":"replace_in_range"`) {
			t.Fatal("replace_in_range not listed for a writer")
		}
		none, reason := replaceRange(30, "Missing_")
		if reason != "" || none.ChangedCells != 0 || s.head() != 1 || len(s.opsRows()) != 0 {
			t.Fatalf("no-op replace: cells=%d reason=%q head=%d", none.ChangedCells, reason, s.head())
		}
		result, reason := replaceRange(31, "A_")
		if reason != "" || result.Version != 2 || result.ChangedCells != count || !result.Undoable || s.head() != 2 || len(s.opsRows()) != 1 ||
			len(result.Summary.Ranges) != 1 || result.Summary.Ranges[0] != fmt.Sprintf("'L'!B8:B%d", count+7) {
			t.Fatalf("replace receipt version=%d cells=%d undoable=%t reason=%q head=%d ranges=%v", result.Version, result.ChangedCells, result.Undoable, reason, s.head(), result.Summary.Ranges)
		}
		if again, reason := replaceRange(31, "A_"); reason != "" || !bytes.Equal(result.Receipt, again.Receipt) || s.head() != 2 {
			t.Fatalf("replace replay reason=%q head=%d", reason, s.head())
		}
		if _, reason := replaceRange(32, "Loan_"); reason != gridCraftMCPStaleVersion || s.head() != 2 {
			t.Fatalf("replace accepted a stale read receipt: %q", reason)
		}
		session, release, err := legacy.Open(t.Context(), s.stored(2))
		if err != nil {
			t.Fatal("cold reopen")
		}
		defer release()
		defer legacy.Discard(session)
		got, err := session.ReadRange(t.Context(), fmt.Sprintf("'L'!B8:B%d", count+8), true)
		if err != nil || len(got.Values) != count+1 || got.Values[count][0] != "Total" {
			t.Fatal("replace touched a cell that did not match")
		}
		for i, row := range got.Values[:count] {
			if row[0] != fmt.Sprintf(`="Loan_"&E%d`, i+8) {
				t.Fatalf("replaced formula mismatch at row %d", i+8)
			}
		}
		lease := s.humanLease(human)
		undo := s.undo(human, lease, result.OperationID)
		var restored craftUndoReceipt
		if undo.Code != http.StatusCreated || s.head() != 3 || json.Unmarshal(undo.Body.Bytes(), &restored) != nil || restored.Restored != int64(count) {
			t.Fatalf("replace Undo status=%d head=%d", undo.Code, s.head())
		}
		return
	}
	if clear {
		clearRange := func(id int) (craftNativeChatApplyResult, string) {
			return receiveTool(id, receipt, "clear_range", map[string]any{"range": address})
		}
		result, reason := clearRange(20)
		if reason != "" || result.Version != 2 || result.ChangedCells != 1 || !result.Undoable || s.head() != 2 || len(s.opsRows()) != 1 {
			t.Fatalf("clear receipt version=%d cells=%d undoable=%t reason=%q head=%d", result.Version, result.ChangedCells, result.Undoable, reason, s.head())
		}
		if again, reason := clearRange(20); reason != "" || !bytes.Equal(result.Receipt, again.Receipt) || s.head() != 2 {
			t.Fatalf("clear replay reason=%q head=%d", reason, s.head())
		}
		if _, reason := clearRange(21); reason != gridCraftMCPStaleVersion || s.head() != 2 {
			t.Fatalf("clear accepted stale read receipt: %q", reason)
		}
		originalStyles := sitParts(t, base)["xl/styles.xml"]
		if len(result.Summary.Ranges) != 1 || result.Summary.Ranges[0] != "'L'!B8" {
			t.Fatal("clear receipt included a range that did not change")
		}
		checkContents := func(version int64, first, filtered string) {
			t.Helper()
			parts := sitParts(t, s.stored(version))
			sheet := string(parts["xl/worksheets/sheet1.xml"])
			if !bytes.Equal(parts["xl/styles.xml"], originalStyles) || !strings.Contains(sheet, `<c r="B8" s="1"`) {
				t.Fatalf("clear or Undo changed the cell style in v%d", version)
			}
			if !strings.Contains(sheet, clearTestFilter) || !strings.Contains(sheet, `<row r="9" hidden="1">`) {
				t.Fatalf("clear or Undo changed the filter in v%d", version)
			}
			cells := sitParseSheet(strings.Replace(sheet, `<c r="B8" s="1"`, `<c r="B8"`, 1))
			if cells["B8"] != first || cells["B9"] != filtered || cells["E8"] != "retained" {
				t.Fatalf("clear or Undo changed unexpected cells in v%d", version)
			}
		}
		checkContents(2, "", "9")
		lease := s.humanLease(human)
		afterClear := s.stored(2)
		sheetPart := "xl/worksheets/sheet1.xml"
		xml := string(sitParts(t, afterClear)[sheetPart])
		edited := strings.Replace(xml, `<c r="B9"><v>9</v></c>`, `<c r="B9"><v>19</v></c>`, 1)
		if edited == xml {
			t.Fatal("filtered cell missing from clear snapshot")
		}
		mine := workbookEdited(t, afterClear, "", map[string]string{sheetPart: edited})
		if saved := s.humanSaveWith(human, lease, "2", mine, "human-edited-filtered-cell", "",
			map[string]string{"X-Craft-Touched": `["'L'!B9"]`}); saved.Code != http.StatusOK || s.head() != 3 {
			t.Fatalf("human save after clear status=%d head=%d", saved.Code, s.head())
		}
		undo := s.undo(human, lease, result.OperationID)
		var restored craftUndoReceipt
		if undo.Code != http.StatusCreated || s.head() != 4 || len(s.opsRows()) != 3 ||
			json.Unmarshal(undo.Body.Bytes(), &restored) != nil || restored.Restored != 1 || restored.Skipped != 0 {
			t.Fatalf("clear Undo status=%d head=%d restored=%d skipped=%d", undo.Code, s.head(), restored.Restored, restored.Skipped)
		}
		checkContents(4, "8", "19")
		return
	}
	drain, err := manager.ReserveHostedExclusive()
	if err != nil {
		t.Fatal(err)
	}
	drain()
	rejectOpen.Store(true)
	if _, reason := receive(1001, receipt, values); reason != CraftSheetReasonEngineFailed || s.head() != 1 {
		t.Fatal("open failure changed the workbook", reason)
	}
	rejectOpen.Store(false)
	wantFailure := sheetApplyFailureReceipt{
		Phase: sheetApplyOpen, Cause: "lost", RunID: s.resolver.runID, PageID: "sheet-own", BaseVersion: 1,
	}
	var failure []byte
	if err := s.f.rig.db.QueryRow(`SELECT failure_receipt FROM chat_sheet_apply_audits WHERE run_id=? AND state='refused' AND receipt IS NULL`, s.resolver.runID).Scan(&failure); err != nil || !bytes.Equal(failure, wantFailure.encode()) {
		t.Fatalf("hosted open diagnostic: %s, %v", failure, err)
	}
	if _, reason := receive(6, "2."+receipt, values); reason != "read_receipt_required" || s.head() != 1 {
		t.Fatal("write admitted with a forged receipt", reason)
	}
	setPolicy(craftapps.Disabled, time.Minute)
	if _, reason := receive(11, receipt, values); reason != CraftSheetReasonAgentPolicy || s.head() != 1 || len(s.opsRows()) != 0 {
		t.Fatal("new write lease admitted while draining", reason)
	}
	setPolicy(craftapps.Enabled, 0)
	receipt = read(19)
	var revokeAtPublication atomic.Bool
	revokeAtPublication.Store(true)
	var publicationCheck atomic.Bool
	s.m.config.GridCraftMCPWritePilot = func(ctx context.Context, tx *sql.Tx, _, _ string) bool {
		// The candidate already exists by the time native publication calls
		// the selector with this transaction and marker.
		if tx != nil && ctx.Value(craftNativeAgentDirectWriteKey{}) != nil && revokeAtPublication.Swap(false) {
			publicationCheck.Store(true)
			writeEnabled.Store(false)
		}
		return writeEnabled.Load()
	}
	if _, reason := receive(12, receipt, values); reason != CraftSheetReasonFeatureOff || writeEnabled.Load() || !publicationCheck.Load() || s.head() != 1 || len(s.opsRows()) != 0 || manager.Len() != 0 {
		t.Fatal("selector removal after preparation did not prevent publication", reason)
	}
	writeEnabled.Store(true)

	s.m.mu.Lock()
	entry := s.m.runs[s.resolver.runID]
	s.m.mu.Unlock()
	if entry == nil {
		t.Fatal("run did not bind")
	}
	qualified, ok := s.m.documents.resolveDocument(entry.grant.Application, entry.grant.Proof.pin)
	if !ok {
		t.Fatal("missing qualified document")
	}
	store := mooring.NewNativeStore(s.f.rig.db, qualified.application.Store)
	proof := newGridCraftMCPReadProof(master, &entry.chat.authority, entry.grant.Scope.ArtifactID, store.EnginePin())
	argBytes, _ := json.Marshal(map[string]any{"range": address, "values": values})
	callBytes, _ := json.Marshal(gridCraftMCPToolCall{Name: "write_range", Arguments: argBytes})
	canonical, err := mooring.CanonicalJSON(callBytes)
	if err != nil {
		t.Fatal(err)
	}
	input := craftNativeAgentToolRequest{
		Operation: "gridcraft-mcp", BaseVersion: "1", Commands: canonical,
		RequestID: gridCraftMCPRequestID(entry.grant.Scope, store.EnginePin(), proof.invocation(json.RawMessage("13"))),
	}
	abandoned, fresh, err := s.m.beginGridCraftMCPClaim(t.Context(), &entry.chat.authority, input)
	if err != nil || !fresh {
		t.Fatal("claim before interruption", err)
	}
	if _, reason := receive(14, receipt, values); reason != gridCraftMCPPending {
		t.Fatal("active pending claim did not exclude concurrent writer", reason)
	}
	if _, err := s.f.rig.db.ExecContext(t.Context(), `UPDATE chat_sheet_apply_audits SET claim_until=unixepoch()-1 WHERE id=?`, abandoned.ID); err != nil {
		t.Fatal(err)
	}
	s.m.mu.Lock()
	delete(s.m.runs, s.resolver.runID)
	delete(s.m.entries, entry.workID)
	s.m.mu.Unlock()
	if _, reason := receive(13, receipt, values); reason != gridCraftMCPClaimExpired || s.head() != 1 {
		t.Fatal("interrupted invocation was not terminal after rebind", reason)
	}
	// A still-running replica can also have cached uncertainty for this
	// invocation. The fenced terminal ledger must release that local block.
	s.m.mu.Lock()
	rebound := s.m.runs[s.resolver.runID]
	s.m.mu.Unlock()
	if rebound == nil {
		t.Fatal("interrupted run did not rebind")
	}
	attempt := &craftNativeAgentToolAttempt{revision: "native-agent:" + input.RequestID}
	rebound.callMu.Lock()
	rebound.tool = &craftNativeAgentToolState{
		requests:  map[string]*craftNativeAgentToolAttempt{input.RequestID: attempt},
		uncertain: true, uncertainAttempt: attempt,
	}
	rebound.callMu.Unlock()
	resumed := make(chan error, 1)
	go func() {
		tx, err := s.m.writer(t.Context())
		if err != nil {
			resumed <- err
			return
		}
		defer tx.Rollback()
		resumed <- abandoned.saveReceipt(t.Context(), tx, []byte(`{}`))
	}()
	result, reason := receive(7, receipt, values)
	if reason != "" || result.Version != 2 || result.ChangedCells != count || !result.Undoable || s.head() != 2 || len(s.opsRows()) != 1 {
		t.Fatalf("write failed: reason=%q version=%d cells=%d undoable=%t head=%d", reason, result.Version, result.ChangedCells, result.Undoable, s.head())
	}
	if err := <-resumed; !errors.Is(err, errSheetApplyAuditClaimExpired) {
		t.Fatal("original executor retained a publication claim", err)
	}
	// Rebind the authenticated run from storage with no in-memory receipts.
	s.m.mu.Lock()
	entry = s.m.runs[s.resolver.runID]
	delete(s.m.runs, s.resolver.runID)
	if entry != nil {
		delete(s.m.entries, entry.workID)
	}
	s.m.mu.Unlock()
	repeat, reason := receive(7, receipt, values)
	if reason != "" || !bytes.Equal(result.Receipt, repeat.Receipt) || s.head() != 2 || len(s.opsRows()) != 1 {
		t.Fatal("durable retry", reason)
	}
	if _, reason = receive(7, receipt, [][]string{{"different"}}); reason != "invocation_conflict" {
		t.Fatal("same invocation accepted different input", reason)
	}
	if _, reason = receive(8, receipt, values); reason != gridCraftMCPStaleVersion || s.head() != 2 {
		t.Fatal("stale pin was accepted", reason)
	}
	newReceipt := read(9)
	if _, reason = receive(8, newReceipt, values); reason != "invocation_conflict" || s.head() != 2 {
		t.Fatal("retry silently adopted another version", reason)
	}
	writeEnabled.Store(false)
	if _, reason = receive(10, newReceipt, values); reason != gridCraftMCPCapabilityUnavailable || s.head() != 2 {
		t.Fatal("write remained enabled after selector removal", reason)
	}

	check := func(version int64, prefix string) {
		t.Helper()
		file := s.stored(version)
		session, release, err := legacy.Open(t.Context(), file)
		if err != nil {
			t.Fatal("cold reopen")
		}
		defer release()
		defer legacy.Discard(session)
		rng := fmt.Sprintf("'L'!B8:B%d", count+7)
		cells, err := session.ReadRange(t.Context(), rng, true)
		if err != nil || len(cells.Values) != count {
			t.Fatal("cold reopen shape")
		}
		for i, row := range cells.Values {
			if len(row) != 1 || row[0] != fmt.Sprintf(`="%s"&E%d`, prefix, i+8) {
				t.Fatalf("cold reopen formula mismatch at row %d", i+8)
			}
		}
		cached, err := session.ReadRange(t.Context(), rng, false)
		if err != nil || len(cached.Values) != count {
			t.Fatal("cold reopen cache shape")
		}
		for i, row := range cached.Values {
			if len(row) != 1 {
				t.Fatal("cold reopen cache width")
			}
			value, ok := row[0].(string)
			if !ok || !strings.HasPrefix(value, prefix) {
				t.Fatalf("cold reopen cache mismatch at row %d", i+8)
			}
		}
	}
	check(2, "Item_")
	hostedKey := craftsession.HostedWorkbookKey{WorkspaceID: a.WorkspaceID, PageID: entry.grant.Scope.ArtifactID, Version: 2, EnginePin: store.EnginePin()}
	reader, releaseReader, err := manager.AcquireHostedReader(t.Context(), hostedKey, func() ([]byte, error) { return s.stored(2), nil })
	if err != nil {
		t.Fatal("open reader before Undo")
	}
	defer releaseReader()
	lease := s.humanLease(human)
	busy := s.undo(human, lease, result.OperationID)
	if busy.Code != http.StatusServiceUnavailable || s.head() != 2 || !reader.Alive() {
		t.Fatalf("Undo with a held hosted reader: status=%d head=%d", busy.Code, s.head())
	}
	releaseReader()
	if checkStorageRefusal {
		fullDisk.Store(true)
		refused := s.undo(human, lease, result.OperationID)
		fullDisk.Store(false)
		var problem struct{ Code string }
		if json.Unmarshal(refused.Body.Bytes(), &problem) != nil || refused.Code != http.StatusInsufficientStorage ||
			problem.Code != "storage_headroom" || s.head() != 2 || len(s.opsRows()) != 1 {
			t.Fatalf("Undo below the disk reserve: HTTP %d code=%q head=%d", refused.Code, problem.Code, s.head())
		}
	}
	undo := s.undo(human, lease, result.OperationID)
	if undo.Code != http.StatusCreated || s.head() != 3 || len(s.opsRows()) != 2 {
		t.Fatalf("Undo failed: status=%d head=%d", undo.Code, s.head())
	}
	if reader.Alive() || manager.Len() != 0 || legacy.manager.Len() != 0 {
		t.Fatal("Undo kept an idle reader or used the legacy engine")
	}
	var restored craftUndoReceipt
	if json.Unmarshal(undo.Body.Bytes(), &restored) != nil || restored.Restored != int64(count) || restored.Skipped != 0 {
		t.Fatal("Undo receipt did not cover the restored cells")
	}
	check(3, "A_")
	writeEnabled.Store(true)
	finalReceipt := read(15)
	if _, err := s.f.rig.db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS
		(VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<256)
		INSERT INTO chat_sheet_apply_audits(id, chat_id, run_id, request_id, request_digest, state)
		SELECT 'filled-'||i, ?, ?, 'filled-'||i, zeroblob(32), 'refused' FROM n
		WHERE i <= (SELECT 256-COUNT(*) FROM chat_sheet_apply_audits WHERE chat_id=? AND run_id=?)`,
		entry.chat.authority.ChatID, entry.chat.authority.RunID, entry.chat.authority.ChatID, entry.chat.authority.RunID); err != nil {
		t.Fatal(err)
	}
	if _, reason := receive(16, finalReceipt, values); reason != gridCraftMCPAuditLimit || s.head() != 3 {
		t.Fatal("exhausted audit cap answered as pending", reason)
	}
}
