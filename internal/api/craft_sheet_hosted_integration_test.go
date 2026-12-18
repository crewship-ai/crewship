//go:build (linux || darwin) && real_gridcraft_engine

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/work"
)

func TestHostedGridcraftNativeMCP(t *testing.T) {
	engine := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(module)
	pin := hex.EncodeToString(digest[:])
	manager := craftsession.NewManager(craftsession.Config{
		Launch:          craftsession.ExecLauncher("gridcraft", engine, pin, 4096),
		HostedGridcraft: true,
		MaxSessions:     3,
	})
	defer manager.Close()

	ctx := t.Context()
	base := realSheetTestNamedWorkbook(t, "Data", sitCells{
		"E8": "7", "E9": "8", "B8": `="A_"&E8|A_7`, "B9": `="A_"&E9|A_8`,
		"C2": "'007", "D2": "'=abc", "E2": `=GETPIVOTDATA("Status",Z99)|73`,
	})
	key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "page-one", Version: 1, EnginePin: pin}
	revision := func() ([]byte, error) { return base, nil }
	reader, release, err := manager.AcquireHostedReader(ctx, key, revision)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer release()
	secondKey := key
	secondKey.PageID = "page-two"
	second, releaseSecond, err := manager.AcquireHostedReader(ctx, secondKey, revision)
	if err != nil || second == reader {
		t.Fatalf("same bytes across pages: second=%p first=%p error=%v", second, reader, err)
	}
	defer releaseSecond()

	call := func(session interface {
		HostedCall(context.Context, string, any) (json.RawMessage, error)
	}, method string, args any) json.RawMessage {
		t.Helper()
		raw, err := session.HostedCall(ctx, "crewship."+method, args)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return raw
	}
	tool := func(name string, args any) map[string]any {
		return map[string]any{"name": name, "arguments": args}
	}
	catalog := call(reader, "catalog", map[string]any{})
	var listing struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	if json.Unmarshal(catalog, &listing) != nil || len(listing.Tools) != 9 {
		t.Fatalf("catalog: %s", catalog)
	}
	for _, tool := range listing.Tools {
		if tool.Name == "open_workbook" || tool.InputSchema.Properties["window"] != nil || tool.InputSchema.Properties["doc"] != nil {
			t.Fatalf("desktop scope leaked: %+v", tool)
		}
	}
	for _, tc := range []struct {
		name  string
		args  map[string]any
		field string
	}{
		{"inspect_workbook", map[string]any{}, "sheets"},
		{"get_cell", map[string]any{"cell": "Data!B8"}, "formula"},
		{"list_functions", map[string]any{"search": "SUM"}, "SUM"},
		{"evaluate_formula", map[string]any{"formula": "=SUM(E8:E9)"}, "result"},
		{"list_commands", map[string]any{"search": "cell.set"}, "cell.set"},
	} {
		raw := call(reader, "read", tool(tc.name, tc.args))
		if !strings.Contains(string(raw), `"ok":true`) || !strings.Contains(string(raw), tc.field) ||
			strings.Contains(string(raw), "/work/") || strings.Contains(string(raw), "WEBSERVICE") {
			t.Fatalf("hosted read %s: %s", tc.name, raw)
		}
	}
	commands := call(reader, "resource", map[string]any{"uri": "gridcraft://commands"})
	if strings.Contains(string(commands), "file.save") || !strings.Contains(string(commands), "range.setValues") {
		t.Fatalf("command policy: %s", commands)
	}
	for _, tc := range []struct {
		name, reason string
		args         map[string]any
	}{
		{"execute_command", "capability_unavailable", map[string]any{"command": "file.save"}},
		{"read_range", "invalid_request", map[string]any{"range": "B8", "doc": "other"}},
		{"evaluate_formula", "formula_not_allowed", map[string]any{"formula": `=INDIRECT("E8")`}},
	} {
		result := call(reader, "read", tool(tc.name, tc.args))
		if !strings.Contains(string(result), tc.reason) {
			t.Fatalf("%s: %s", tc.name, result)
		}
	}
	read := func(session *craftsession.HostedReader, prefix string) {
		t.Helper()
		result := call(session, "read", tool("read_range", map[string]any{"range": "Data!B8:B9", "formulas": true}))
		if !strings.Contains(string(result), prefix) || !strings.Contains(string(result), `"isError":false`) {
			t.Fatalf("read prefix %s: %s", prefix, result)
		}
	}
	read(reader, "A_")
	undoReader := gridCraftMCPUndoReader{reader}
	profile := CraftNativeDocumentProfile{Application: "gridcraft"}
	// The hosted reader must distinguish literal formula-looking text and
	// refuse inverses that would require restoring an Excel-held value.
	query := json.RawMessage(`{"command":"sheet.read","params":{"sheet":"Data","range":"C2:E2","formulas":true}}`)
	raw, err := undoReader.inspect(ctx, profile, base, query)
	var undoInputs struct{ Result CraftNativeSheetValues }
	if err != nil || json.Unmarshal(raw, &undoInputs) != nil || len(undoInputs.Result.Values) != 1 ||
		len(undoInputs.Result.Values[0]) != 3 || undoInputs.Result.Values[0][0] != "'007" ||
		undoInputs.Result.Values[0][1] != "'=abc" || len(undoInputs.Result.HeldValues) != 1 ||
		undoInputs.Result.HeldValues[0] != "E2" {
		t.Fatalf("hosted typed Undo inputs: %s, %v", raw, err)
	}
	write := tool("write_range", map[string]any{"range": "Data!B8", "values": [][]any{{`="Item_"&E8`}, {`="Item_"&E9`}}})
	single := call(reader, "prepare", tool("set_cell", map[string]any{"cell": "Data!B8", "input": `="Item_"&E8`}))
	if !strings.Contains(string(single), `"command":"cell.set"`) || !strings.Contains(string(single), `"range":"B8"`) {
		t.Fatalf("set_cell plan: %s", single)
	}
	var prepared struct {
		OK   bool            `json:"ok"`
		Plan json.RawMessage `json:"plan"`
	}
	if raw := call(reader, "prepare", write); json.Unmarshal(raw, &prepared) != nil || !prepared.OK || !strings.Contains(string(prepared.Plan), "B8:B9") {
		t.Fatalf("prepare: %s", raw)
	}
	if _, err = reader.HostedCall(ctx, "crewship.apply", write); !errors.Is(err, craftsession.ErrRefused) {
		t.Fatalf("reader accepted apply: %v", err)
	}
	if _, _, err := manager.OpenHostedWrite(ctx, key, revision); !errors.Is(err, craftsession.ErrBusy) {
		t.Fatalf("open write with active readers: %v", err)
	}
	release()
	releaseSecond()
	mutable, closeMutable, err := manager.OpenHostedWrite(ctx, key, revision)
	if err != nil {
		t.Fatalf("open write: %v", err)
	}
	defer closeMutable()
	if reader.Alive() || second.Alive() {
		t.Fatal("write left an idle reader running")
	}
	if _, _, err := manager.AcquireHostedReader(ctx, key, revision); !errors.Is(err, craftsession.ErrBusy) {
		t.Fatalf("read during exclusive write: %v", err)
	}
	write["plan"] = map[string]any{"command": "cell.set"}
	if raw := call(mutable, "apply", write); !strings.Contains(string(raw), "invalid_request") {
		t.Fatalf("tampered plan: %s", raw)
	}
	write["plan"] = prepared.Plan
	if raw := call(mutable, "apply", write); !strings.Contains(string(raw), `"ok":true`) {
		t.Fatalf("apply: %s", raw)
	}
	snapshot, err := mutable.Snapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot from read-only mount: %v", err)
	}
	closeMutable()
	old, releaseOld, err := manager.AcquireHostedReader(ctx, key, revision)
	if err != nil {
		t.Fatalf("reopen original: %v", err)
	}
	read(old, "A_")
	releaseOld()
	key.Version++
	reopened, closeReopened, err := manager.AcquireHostedReader(ctx, key, func() ([]byte, error) { return snapshot, nil })
	if err != nil {
		t.Fatalf("cold reopen: %v", err)
	}
	defer closeReopened()
	read(reopened, "Item_")
}

func TestHostedGridcraftMCPAttachedReceiver(t *testing.T) {
	engine := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(module)
	manager := craftsession.NewManager(craftsession.Config{
		Launch:          craftsession.ExecLauncher("gridcraft", engine, hex.EncodeToString(digest[:]), 4096),
		HostedGridcraft: true,
		MaxSessions:     1,
	})
	defer manager.Close()

	const path = "/api/v1/internal/craft-native/gridcraft-mcp"
	base := realSheetTestWorkbook(t, sitCells{"B8": `="A_"&E8|A_8`, "E8": "8"})
	s := newSheetITScenarioWithWorkbook(t, base, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	s.m.config.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return manager }
	var enabled atomic.Bool
	s.m.config.GridCraftMCPPilot = func(_ context.Context, agentID, crewID string) bool {
		return enabled.Load() && agentID == s.f.a.AgentID && crewID == s.f.a.CrewID
	}
	router := s.host.Config.Handler.(*Router)
	router.mux.Handle("POST "+path, s.resolver.internal.requireInternal(withHostChatOrigin(http.HandlerFunc(s.m.gridCraftMCP))))
	s.send("Read the attached workbook", true)
	a := s.f.a
	master := s.f.pages.artifactMasterToken
	crew := internaltoken.DeriveCrewToken(master, a.WorkspaceID, a.CrewID)
	runKey := internaltoken.DeriveAgentRunKey(master, a.WorkspaceID, a.CrewID)
	validBearer := internaltoken.DeriveAgentRunToken(runKey, a.WorkspaceID, a.AgentID, s.resolver.runID)
	client := &http.Client{Timeout: 60 * time.Second}
	call := func(bearer, method string, params any) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.host.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Token", crew)
		req.Header.Set("Authorization", "Bearer "+bearer)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if res.StatusCode != 200 || err != nil {
			t.Fatalf("receiver %s: HTTP %d: %s (%v)", method, res.StatusCode, raw, err)
		}
		return string(raw)
	}
	args := map[string]any{"name": "read_range", "arguments": map[string]any{"range": "L!B8", "formulas": true}}
	if response := call("agtv2.invalid", "tools/call", args); !strings.Contains(response, "not_attached") || strings.Contains(response, "A_") {
		t.Fatalf("unbound read: %s", response)
	}
	if response := call(validBearer, "tools/call", args); !strings.Contains(response, CraftSheetReasonFeatureOff) || strings.Contains(response, "A_") {
		t.Fatalf("default-off read: %s", response)
	}
	enabled.Store(true)
	if response := call(validBearer, "tools/list", struct{}{}); !strings.Contains(response, "read_range") || strings.Contains(response, `"name":"write_range"`) {
		t.Fatalf("read-only catalog: %s", response)
	}
	if response := call(validBearer, "tools/call", args); !strings.Contains(response, "A_") || !strings.Contains(response, "isError") || strings.Contains(response, `"isError":true`) {
		t.Fatalf("read formulas: %s", response)
	}
	var sheet, address string
	var cells, formulaTexts, version int
	err = s.f.rig.db.QueryRow(`SELECT json_extract(payload,'$.sheet'), json_extract(payload,'$.range'),
		json_extract(payload,'$.cells_returned'), json_extract(payload,'$.formula_texts_returned'), json_extract(payload,'$.version')
		FROM journal_entries WHERE trace_id=? AND entry_type='artifact.sheet_read'
		AND json_extract(payload,'$.source')='gridcraft_mcp' AND json_extract(payload,'$.formulas')=1`, s.resolver.runID).
		Scan(&sheet, &address, &cells, &formulaTexts, &version)
	if err != nil || sheet != "L" || address != "B8" || cells != 1 || formulaTexts != 1 || version != 1 {
		t.Fatalf("durable structural read evidence: sheet=%s range=%s cells=%d formula texts=%d version=%d: %v", sheet, address, cells, formulaTexts, version, err)
	}
	write := map[string]any{"name": "set_cell", "arguments": map[string]any{"cell": "L!B8", "input": "changed"}}
	if response := call(validBearer, "tools/call", write); !strings.Contains(response, "capability_unavailable") || s.head() != 1 {
		t.Fatalf("write bypassed staging: %s", response)
	}
	// Finish the first simulated execution before admitting another run
	// for the same agent. The fixture stops before launching its model.
	if err := work.NewStore(s.f.rig.db).FinishHostChat(t.Context(), s.resolver.runID, work.HostChatResult{Status: "FAILED"}); err != nil {
		t.Fatal(err)
	}
	// The next run's short access horizon is captured at admission.
	original := *s.resolver.source
	expiry := time.Now().Add(3 * time.Second).UTC()
	original.ExpiresAt = expiry.Format(time.RFC3339Nano)
	s.resolver.source = &original
	s.send("Read with a short-lived login", true)
	validBearer = internaltoken.DeriveAgentRunToken(runKey, a.WorkspaceID, a.AgentID, s.resolver.runID)
	timer := time.NewTimer(time.Until(expiry) + time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	}
	if response := call(validBearer, "tools/call", args); !strings.Contains(response, CraftSheetReasonAuthExpired) || strings.Contains(response, "A_") {
		t.Fatalf("expired run credential was not diagnosed: %s", response)
	}
	if response := call("agtv2.invalid", "tools/call", args); !strings.Contains(response, CraftSheetReasonNotAttached) || strings.Contains(response, CraftSheetReasonAuthExpired) {
		t.Fatalf("unauthenticated caller learned credential state: %s", response)
	}
	enabled.Store(false)
	if response := call(validBearer, "tools/call", args); !strings.Contains(response, CraftSheetReasonFeatureOff) || strings.Contains(response, "A_") {
		t.Fatalf("warm receiver ignored pilot disable: %s", response)
	}
}

func TestHostedGridcraftWorkerBudgetReal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("worker RSS assertions require Linux /proc")
	}
	engine := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(module)
	pin := hex.EncodeToString(digest[:])
	var budget craftsession.WorkerBudget
	var worker *craftengine.Worker
	launchWorker := craftsession.ExecLauncher("gridcraft", engine, pin, 4096)
	launch := func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
		if worker != nil {
			select {
			case <-worker.Done():
			default:
				t.Error("budgeted worker processes overlapped")
			}
		}
		next, err := launchWorker(ctx, dir, args)
		if err == nil {
			worker = next
		}
		return next, err
	}
	legacy := craftsession.NewManager(craftsession.Config{Launch: launch, WorkerBudget: &budget})
	defer legacy.Close()
	// A second legacy manager stands in for a retained engine pin.
	otherLegacy := craftsession.NewManager(craftsession.Config{Launch: launch, WorkerBudget: &budget})
	defer otherLegacy.Close()
	hosted := craftsession.NewManager(craftsession.Config{Launch: launch, WorkerBudget: &budget, HostedGridcraft: true, MaxSessions: 1})
	defer hosted.Close()

	ctx := t.Context()
	legacyWorkbook := realSheetTestWorkbook(t, sitCells{"B8": "8"})
	hostedWorkbook := realSheetTestWorkbook(t, sitCells{"B8": "9"})
	loadLegacy := func() ([]byte, error) { return legacyWorkbook, nil }
	loadHosted := func() ([]byte, error) { return hostedWorkbook, nil }
	key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "hosted-chat", Version: 1, EnginePin: pin}

	logWorkerMemory := func(name string) {
		t.Helper()
		status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", worker.Pid()))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(status), "\n") {
			if strings.HasPrefix(line, "VmHWM:") {
				t.Logf("%s worker %s", name, line)
				return
			}
		}
		t.Fatal("worker high-water RSS unavailable")
	}

	old, releaseOld, err := legacy.Acquire(ctx, "legacy-chat", loadLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseOld()
	logWorkerMemory("legacy")
	shared, releaseShared, err := legacy.Acquire(ctx, "legacy-chat", loadLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseShared()
	if shared != old {
		t.Fatal("two reads of the same key did not share the worker")
	}
	for _, manager := range []*craftsession.Manager{legacy, otherLegacy} {
		if _, release, err := manager.Acquire(ctx, "second-legacy-chat", loadHosted); !errors.Is(err, craftsession.ErrBusy) {
			if release != nil {
				release()
			}
			t.Fatalf("second legacy document during active work: %v", err)
		}
	}
	releaseShared()
	if _, release, err := hosted.OpenHostedWrite(ctx, key, loadHosted); !errors.Is(err, craftsession.ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("hosted write during active legacy chat: %v", err)
	}
	releaseOld()
	second, releaseSecond, err := legacy.Acquire(ctx, "second-legacy-chat", loadHosted)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSecond()
	if old.Alive() || !second.Alive() {
		t.Fatal("same manager did not retire the idle worker before opening the next workbook")
	}
	releaseSecond()
	peer, releasePeer, err := otherLegacy.Acquire(ctx, "retained-pin", loadLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer releasePeer()
	if second.Alive() || !peer.Alive() {
		t.Fatal("other legacy manager did not evict the idle worker")
	}
	releasePeer()

	write, releaseWrite, err := hosted.OpenHostedWrite(ctx, key, loadHosted)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseWrite()
	if peer.Alive() || !write.Alive() {
		t.Fatal("idle legacy worker survived hosted write admission")
	}
	if _, release, err := legacy.Acquire(ctx, "legacy-chat", loadLegacy); !errors.Is(err, craftsession.ErrBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("legacy request during active hosted write: %v", err)
	}
	logWorkerMemory("hosted")
	releaseWrite()

	_, releaseRetry, err := legacy.Acquire(ctx, "legacy-chat", loadLegacy)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseRetry()
	if write.Alive() {
		t.Fatal("closed hosted worker survived legacy retry")
	}
}

func TestHostedGridcraftHandoffDiscardsCanceledMutation(t *testing.T) {
	engine := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(engine)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(module)
	pin := hex.EncodeToString(sum[:])
	var budget craftsession.WorkerBudget
	launched := 0
	start := craftsession.ExecLauncher("gridcraft", engine, pin, 1024)
	manager := craftsession.NewManager(craftsession.Config{
		HostedGridcraft: true,
		WorkerBudget:    &budget,
		Launch: func(ctx context.Context, dir string, args []string) (*craftengine.Worker, error) {
			launched++
			return start(ctx, dir, args)
		},
	})
	t.Cleanup(manager.Close)
	ctx := t.Context()
	base := realSheetTestWorkbook(t, sitCells{"B8": "old"})
	key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "sheet", Version: 1, EnginePin: pin}
	load := func() ([]byte, error) { return base, nil }
	reader, releaseRead, err := manager.AcquireHostedReader(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	releaseRead()
	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	writer, closeWriter, err := manager.OpenHostedWriteFromRead(writeCtx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWriter()
	if launched != 1 {
		t.Fatal("write did not take over the reader worker")
	}
	if _, err := reader.GetCell(ctx, "L!B8"); !errors.Is(err, craftsession.ErrDiscarded) {
		t.Fatalf("old read capability survived takeover: %v", err)
	}
	call := gridCraftMCPToolCall{Name: "set_cell", Arguments: json.RawMessage(`{"cell":"L!B8","input":"new"}`)}
	plan, err := gridCraftMCPPlan(writeCtx, writer, call)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := writer.HostedCall(writeCtx, "crewship.apply", map[string]any{"name": call.Name, "arguments": call.Arguments, "plan": plan.worker})
	if _, err := gridCraftMCPWorkerResult(raw, err); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := writer.Snapshot(writeCtx); err == nil {
		t.Fatal("canceled write unexpectedly returned a candidate")
	}
	closeWriter()
	if writer.Alive() || manager.Len() != 0 {
		t.Fatal("a canceled mutation left a worker in the pool")
	}
	reopened, closeRead, err := manager.AcquireHostedReader(ctx, key, load)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRead()
	cell, err := reopened.GetCell(ctx, "L!B8")
	if err != nil || launched != 2 || cell.Value != "old" {
		t.Fatal("next read inherited an unpublished mutation")
	}
}

// Exercise the three structural operations against the same hosted worker
// and package validators used by the agent. Each save becomes the next base.
func TestHostedGridcraftStructuralRoundTrip(t *testing.T) {
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(module)
	pin := hex.EncodeToString(digest[:])
	m := craftsession.NewManager(craftsession.Config{Launch: craftsession.ExecLauncher("gridcraft", path, pin, 1024), HostedGridcraft: true, HostedGridcraftStructural: true})
	defer m.Close()
	base := realSheetTestNamedWorkbook(t, "Sales", sitCells{"A1": "Country", "B1": "Q1", "C1": "Q2", "D1": "Q3", "A2": "Czech", "B2": "10", "C2": "20", "D2": "30", "A3": "Poland", "B3": "11", "C3": "21", "D3": "31", "A4": "Austria", "B4": "12", "C4": "22", "D4": "32", "A5": "Germany", "B5": "13", "C5": "23", "D5": "33"})
	for i, step := range []struct{ tool, params, marker string }{
		{"insert_chart", `{"range":"Sales!A1:D5","type":"column","title":"Revenue"}`, "<drawing"},
		{"home.columnWidth", `{"cols":"B:B","width":140}`, "customWidth"},
		{"home.rowHeight", `{"rows":"2:2","height":40}`, "customHeight"},
		{"home.insertSheet", `{"name":"Graf"}`, "Graf"},
	} {
		key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "sales", Version: int64(i + 1), EnginePin: pin}
		writer, release, err := m.OpenHostedWrite(t.Context(), key, func() ([]byte, error) { return base, nil })
		if err != nil {
			t.Fatalf("%s open: %v", step.tool, err)
		}
		defer release()
		run := &gridCraftStructuralRun{op: gridCraftStructuralOps[step.tool]}
		call, err := gridCraftStructuralEngineCall(run.op, json.RawMessage(step.params))
		if err != nil {
			t.Fatal(err)
		}
		plan, err := gridCraftStructuralPlan(t.Context(), writer, call, run)
		if err != nil {
			t.Fatalf("%s prepare: %v", step.tool, err)
		}
		candidate, err := gridCraftStructuralApply(t.Context(), writer, release, base, call, plan, run, nil)
		if err != nil {
			t.Fatalf("%s save: %v", step.tool, err)
		}
		parts := sitParts(t, candidate)
		target := parts["xl/worksheets/sheet1.xml"]
		if step.tool == "home.insertSheet" {
			target = parts["xl/workbook.xml"]
			if string(parts["xl/worksheets/sheet2.xml"]) != craftBlankSheet {
				t.Fatal("missing blank sheet")
			}
		}
		if !bytes.Contains(parts["xl/charts/chart1.xml"], []byte("Revenue")) || !bytes.Contains(target, []byte(step.marker)) {
			t.Fatalf("%s missing changes or lost chart", step.tool)
		}
		base = candidate
	}

	// An ordinary cell edit after structural saves must preserve the chart.
	key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "sales", Version: 5, EnginePin: pin}
	writer, release, err := m.OpenHostedWrite(t.Context(), key, func() ([]byte, error) { return base, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	call := gridCraftMCPToolCall{Name: "set_cell", Arguments: json.RawMessage(`{"cell":"Sales!B2","input":"999"}`)}
	plan, err := gridCraftMCPPlan(t.Context(), writer, call)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := gridCraftMCPApplyPlan(t.Context(), writer, release, base, call, plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	parts := sitParts(t, candidate)
	if !bytes.Contains(parts["xl/workbook.xml"], []byte("Graf")) || !bytes.Contains(parts["xl/charts/chart1.xml"], []byte(">999<")) || !bytes.Contains(parts["xl/worksheets/sheet1.xml"], []byte(">999<")) {
		t.Fatal("set_cell did not update both the sheet and chart cache")
	}
}

// Exercise the three separate commits needed for "graf na novém listu - ceny".
// Each step reopens the bytes produced by its predecessor.
func TestHostedGridcraftChartOnNewSheet(t *testing.T) {
	path := os.Getenv("GRIDCRAFT_ENGINE_WASM")
	module, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(module)
	pin := hex.EncodeToString(digest[:])
	m := craftsession.NewManager(craftsession.Config{Launch: craftsession.ExecLauncher("gridcraft", path, pin, 1024), HostedGridcraft: true, HostedGridcraftStructural: true})
	defer m.Close()
	base := realSheetTestNamedWorkbook(t, "Sales", sitCells{"A1": "Region", "B1": "Q1", "A2": "North", "B2": "120", "A3": "South", "B3": "85"})
	original := sitParts(t, base)["xl/worksheets/sheet1.xml"]
	for i, step := range []struct{ tool, params string }{
		{"home.insertSheet", `{"name":"ceny"}`},
		{"write_range", `{"range":"ceny!A1","values":[["Region","Q1"],["North","120"],["South","85"]]}`},
		{"insert_chart", `{"range":"ceny!A1:B3","type":"column","title":"Q1"}`},
	} {
		key := craftsession.HostedWorkbookKey{WorkspaceID: "workspace", PageID: "ceny", Version: int64(i + 1), EnginePin: pin}
		writer, release, err := m.OpenHostedWrite(t.Context(), key, func() ([]byte, error) { return base, nil })
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if step.tool == "write_range" {
			call := gridCraftMCPToolCall{Name: step.tool, Arguments: json.RawMessage(step.params)}
			plan, e := gridCraftMCPPlan(t.Context(), writer, call)
			if e != nil {
				t.Fatal(e)
			}
			base, err = gridCraftMCPApplyPlan(t.Context(), writer, release, base, call, plan, nil)
		} else {
			run := &gridCraftStructuralRun{op: gridCraftStructuralOps[step.tool]}
			call, e := gridCraftStructuralEngineCall(run.op, json.RawMessage(step.params))
			if e != nil {
				t.Fatal(e)
			}
			plan, e := gridCraftStructuralPlan(t.Context(), writer, call, run)
			if e != nil {
				t.Fatalf("%s prepare: %v", step.tool, e)
			}
			base, err = gridCraftStructuralApply(t.Context(), writer, release, base, call, plan, run, nil)
		}
		if err != nil {
			t.Fatalf("%s save: %v", step.tool, err)
		}
		if !bytes.Equal(original, sitParts(t, base)["xl/worksheets/sheet1.xml"]) {
			t.Fatalf("%s changed Sales", step.tool)
		}
	}
	parts := sitParts(t, base)
	chart := parts["xl/charts/chart1.xml"]
	if !bytes.Contains(parts["xl/worksheets/sheet2.xml"], []byte("<drawing")) || !bytes.Contains(chart, []byte("ceny")) || !bytes.Contains(chart, []byte(">120<")) || !bytes.Contains(chart, []byte(">85<")) {
		t.Fatal("missing chart on ceny or wrong source data")
	}
}
