//go:build linux && real_gridcraft_engine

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
	exerciseHostedGridCraftWrite(t, base, 2, true)
}

func exerciseHostedGridCraftWrite(t *testing.T, base []byte, count int, checkStorageRefusal bool) {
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
	launch := craftsession.ExecLauncher("gridcraft", path, hex.EncodeToString(digest[:]), 1024)
	manager := craftsession.NewManager(craftsession.Config{
		Launch: func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
			if rejectOpen.Load() {
				return nil, craftsession.ErrLost
			}
			return launch(ctx, dir, args)
		},
		HostedGridcraft: true,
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
	receive := func(id int, receipt string, edit [][]string) (craftNativeChatApplyResult, string) {
		t.Helper()
		var out craftNativeChatApplyResult
		args := map[string]any{"range": address, "values": edit}
		if receipt != "" {
			args["read_receipt"] = receipt
		}
		raw, _ := rpc("tools/call", id, map[string]any{"name": "write_range", "arguments": args})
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
	if _, reason := receive(12, receipt, values); reason != CraftSheetReasonFeatureOff || writeEnabled.Load() || !publicationCheck.Load() || s.head() != 1 || len(s.opsRows()) != 0 {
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
