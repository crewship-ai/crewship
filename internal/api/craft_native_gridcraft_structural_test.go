package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// The structural engine's catalog as hosted.rs writes it (crewship.catalog with
// --crewship-structural): x-crewship-class per tool, x-crewship-commands on execute_command.
var gridCraftStructuralCatalog = []json.RawMessage{
	json.RawMessage(`{"name":"read_range","inputSchema":{},"x-crewship-class":"read"}`),
	json.RawMessage(`{"name":"set_cell","inputSchema":{},"x-crewship-class":"cells"}`),
	json.RawMessage(`{"name":"insert_chart","description":"Insert a chart","inputSchema":{"type":"object"},"x-crewship-class":"add_charts"}`),
	json.RawMessage(`{"name":"execute_command","inputSchema":{},"x-crewship-class":"commands","x-crewship-commands":[{"id":"insert.chart","class":"add_charts"},{"id":"home.columnWidth","class":"lines"},{"id":"home.rowHeight","class":"lines"},{"id":"home.insertSheet","class":"sheets"}]}`),
}

func engineToolNames(tools []craftagent.EngineTool) map[string]bool {
	out := map[string]bool{}
	for _, t := range tools {
		out[t.Name] = true
	}
	return out
}

func TestGridCraftEngineTools_StructuralOnlyFromTheStructuralWorker(t *testing.T) {
	got := engineToolNames(gridCraftEngineTools(gridCraftStructuralCatalog, true))
	for _, want := range []string{"read_range", "set_cell", "insert_chart", "home.columnWidth", "home.rowHeight", "execute_command"} {
		if !got[want] {
			t.Errorf("structural catalog lacks %s: %v", want, got)
		}
	}
	if got["insert.chart"] {
		t.Error("a command the host has no verifier for was listed")
	}
	// The plain worker never offers a structural tool, whatever it lists.
	plain := engineToolNames(gridCraftEngineTools(gridCraftStructuralCatalog, false))
	if plain["insert_chart"] || plain["home.columnWidth"] || !plain["set_cell"] {
		t.Errorf("plain catalog %v", plain)
	}
	// An engine whose writer does not save the class does not get the tool offered.
	mislabeled := []json.RawMessage{
		json.RawMessage(`{"name":"insert_chart","inputSchema":{},"x-crewship-class":"styles"}`),
		json.RawMessage(`{"name":"execute_command","inputSchema":{},"x-crewship-commands":[{"id":"home.columnWidth","class":"styles"}]}`),
	}
	if got := engineToolNames(gridCraftEngineTools(mislabeled, true)); got["insert_chart"] || got["home.columnWidth"] {
		t.Errorf("mislabeled classes offered: %v", got)
	}
}

// Single source: every structural tool of the policy has a host verifier, and the catalog
// offers it through BuildCatalog only when the engine lists it.
func TestGridCraftStructuralPolicyHasVerifiers(t *testing.T) {
	p := craftagent.MustPolicy(craftapps.Sheet)
	structural := 0
	for _, pt := range p.Tools {
		if pt.Class != craftagent.ClassStructure || pt.Blocked != "" || pt.Name == gridCraftEditTool {
			continue
		}
		structural++
		if _, ok := gridCraftStructuralOps[pt.EngineName()]; !ok {
			t.Errorf("%s (%s) has no host verifier", pt.Name, pt.EngineName())
		}
	}
	if structural != 4 {
		t.Errorf("structural tools = %d", structural)
	}
	for _, name := range gridCraftMCPWriteTools {
		if pt, _ := p.Tool(name); pt.Class != craftagent.ClassContent {
			t.Errorf("the gridcraft-mcp route offers %s (%s)", name, pt.Class)
		}
	}
	doc := craftagent.Document{App: craftapps.Sheet, Format: "xlsx"}
	savable := func(pt craftagent.PolicyTool) (bool, string) { return true, "" }
	c := craftagent.BuildCatalog(p, doc, craftagent.HandoffReplay, gridCraftEngineTools(gridCraftStructuralCatalog, true), savable, true)
	for _, name := range []string{"insert_chart", "set_column_width", "set_row_height", "insert_sheet"} {
		if _, ok := c.Find(name); !ok {
			t.Errorf("%s not offered", name)
		}
	}
	c = craftagent.BuildCatalog(p, doc, craftagent.HandoffReplay, gridCraftEngineTools(gridCraftStructuralCatalog, false), savable, true)
	for _, name := range []string{"insert_chart", "set_column_width", "set_row_height", "insert_sheet"} {
		if w, ok := c.FindWithheld(name); !ok || w.Withheld != craftagent.WithheldNotInEngine {
			t.Errorf("%s: %+v", name, w)
		}
	}
}

func TestGridCraftStructuralEngineCall(t *testing.T) {
	call, err := gridCraftStructuralEngineCall(gridCraftStructuralOps["home.columnWidth"], json.RawMessage(`{"cols":"B:B","width":140}`))
	if err != nil || call.Name != "execute_command" || string(call.Arguments) != `{"command":"home.columnWidth","params":{"cols":"B:B","width":140}}` {
		t.Fatalf("%+v %v", call, err)
	}
	// „Vytvoř z A1:D5 sloupcový graf s názvem Sales 2026.“: the official tool's own arguments,
	// title included, reach the worker unchanged.
	chart := `{"range":"A1:D5","type":"column","title":"Sales 2026"}`
	call, err = gridCraftStructuralEngineCall(gridCraftStructuralOps["insert_chart"], json.RawMessage(chart))
	if err != nil || call.Name != "insert_chart" || string(call.Arguments) != chart {
		t.Fatalf("%+v %v", call, err)
	}
	if _, err := gridCraftStructuralEngineCall(gridCraftStructuralOps["insert_chart"], json.RawMessage(`[1]`)); err == nil {
		t.Fatal("non-object params accepted")
	}
}

func TestCraftUnrefreshedChartWarnings(t *testing.T) {
	if w := craftUnrefreshedChartWarnings(craftsession.SnapshotNotes{}); w != nil {
		t.Fatalf("%v", w)
	}
	notes := craftsession.SnapshotNotes{}
	for i := 0; i < 7; i++ {
		notes.Unrefreshed = append(notes.Unrefreshed, craftsession.UnrefreshedChartCache{Part: "xl/charts/chart1.xml", Ref: "Totals"})
	}
	w := craftUnrefreshedChartWarnings(notes)
	if len(w) != 1 || !strings.HasPrefix(w[0], "chart_cache_unrefreshed:") || !strings.Contains(w[0], "and 2 more") {
		t.Fatalf("%v", w)
	}
}

// A structural version an agent saved is undone through the durable ledger: the version before
// it comes back as a new version, the ledger row of the undo is written in the restoring
// transaction (so it replays after a restart and the open editor's stream announces it), and a
// version the ledger does not know, or one no longer the head, is not undone.
func TestGridCraftStructuralUndoThroughTheDurableLedger(t *testing.T) {
	r := newChatRunSheetRig(t, true, "sheet-own")
	db := r.f.rig.db
	e, err := r.attach(t)
	if err != nil {
		t.Fatal(err)
	}
	app, _ := r.m.documents.application(craftapps.Sheet)
	cfg := app.Store
	cfg.Enabled, cfg.Leases, cfg.Authorize = r.m.human.enabled, r.m.human.leases, r.m.human.authorizeNative
	cfg.EngineRevision, cfg.EngineSHA256, cfg.EditorBundle = strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64)
	cfg.Validate = func(context.Context, []byte) error { return nil }
	store := mooring.NewNativeStore(db, cfg)
	versions := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	if _, err := versions.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: r.a.WorkspaceID, PageID: "sheet-own"}, artifacts.VersionRequest{EntryPoint: "document.json", BaseVersion: 1,
		Files: map[string]artifacts.VersionFile{"document.json": {MediaType: "application/json", Content: []byte(`{"sheets":[],"chart":1}`)}}}, func(context.Context, *sql.Tx) (string, error) { return "agent:" + r.a.AgentID, nil }); err != nil {
		t.Fatal(err)
	}
	b := craftagent.Binding{WorkspaceID: r.a.WorkspaceID, UserID: r.a.HumanUserID, AgentID: r.a.AgentID, RunID: r.a.RunID, ChatID: r.a.ChatID,
		Document: craftagent.Document{WorkspaceID: r.a.WorkspaceID, PageID: "sheet-own", App: craftapps.Sheet}, Write: true}
	ctx := context.WithValue(context.WithValue(r.ctx(), craftNativeAgentContextKey{}, &craftNativeAgentCall{r.m, e, sha256.Sum256([]byte("bearer"))}), craftNativeChatRunKey{}, true)
	g := &gridCraftAgentAdapter{m: r.m, e: e, store: store}

	if out := g.undoStructural(ctx, b, 2, "u0"); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonNotUndoable {
		t.Fatalf("an unknown version was undone: %+v", out)
	}
	// Version 2 as commitStructural leaves it: claimed, then finished in the saving transaction.
	ledger := &craftAgentDBLedger{m: r.m}
	call := craftagent.Call{Tool: "insert_chart", Params: json.RawMessage(`{"range":"A1:D5"}`), BaseVersion: 1, RequestID: "c1"}
	if prior, err := ledger.Claim(ctx, b, "c1", craftAgentCallSHA(call)); prior != nil || err != nil {
		t.Fatalf("claim: %v %v", prior, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := craftagent.AuditRecord{Binding: b, Tool: "insert_chart", Class: craftagent.ClassStructure, Access: craftagent.AccessWrite, RequestID: "c1", BaseVersion: 1, Version: 2, Status: craftagent.StatusSaved}
	if err := craftAgentLedgerSavedTx(ctx, tx, rec, craftagent.Outcome{Status: craftagent.StatusSaved, Tool: "insert_chart", Version: 2, BaseVersion: 1, RequestID: "c1"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	out := g.undoStructural(ctx, b, 2, "u1")
	if out.Refusal != nil || out.Status != craftagent.StatusSaved || out.Version != 3 || out.Undo == nil || out.Undo.RestoresVersion != 1 || out.Editor == nil || out.Editor.Mode != craftagent.HandoffReload {
		t.Fatalf("undo: %+v %+v", out, out.Refusal)
	}
	var restored string
	if err := db.QueryRowContext(ctx, `SELECT undo_of FROM craft_agent_requests WHERE request_id='u1' AND state='done' AND version=3`).Scan(&restored); err != nil || restored != "2" {
		t.Fatalf("undo ledger row: %q %v", restored, err)
	}
	head, err := store.Read(ctx, e.grant.Scope)
	if err != nil || head.LatestVersion != 3 {
		t.Fatalf("head %+v %v", head.LatestVersion, err)
	}
	// After a restart: a new ledger replays the same answer, and the same version is not undone twice.
	g2 := &gridCraftAgentAdapter{m: r.m, e: e, store: store}
	if again := g2.undoStructural(ctx, b, 2, "u1"); !again.Replayed || again.Version != 3 {
		t.Fatalf("replay: %+v", again)
	}
	if twice := g2.undoStructural(ctx, b, 2, "u2"); twice.Refusal == nil || twice.Refusal.Reason != craftagent.ReasonCompare {
		t.Fatalf("second undo: %+v", twice)
	}
}

// rc5GridCraft is the GridCraft adapter on an engine that is not in
// hostedGridCraftStructuralEngines (the signed rc.5): no structural worker, so the plain
// worker's catalog. Cell tools are savable as the write pilot would make them.
type rc5GridCraft struct{ *gridCraftAgentAdapter }

func (r rc5GridCraft) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	return gridCraftEngineTools(gridCraftStructuralCatalog, false), nil
}

func (r rc5GridCraft) Savable(ctx context.Context, doc craftagent.Document, t craftagent.PolicyTool) (bool, string) {
	if t.Class == craftagent.ClassContent {
		return true, ""
	}
	return r.gridCraftAgentAdapter.Savable(ctx, doc, t)
}

// „Vytvoř z A1:D5 sloupcový graf s názvem Sales 2026.“ on an engine without the structural
// writer: no chart, width or height tool is offered, a call is refused before any engine or
// version (the adapter's Commit is never reached), and both agent paths say why in words the
// agent can pass on.
func TestGridCraftChartPromptOnAnEngineWithoutTheStructuralWriter(t *testing.T) {
	g := &gridCraftAgentAdapter{}
	g.qualified.application.Store.Format = mooring.NativeFormatWorkbook
	a := rc5GridCraft{g}
	svc := &craftagent.Service{Flags: craftagent.StaticFlags{craftapps.Sheet: true, gridCraftStructuralFlagApp: true}}
	b := craftagent.Binding{WorkspaceID: "w", UserID: "u", AgentID: "a", Write: true,
		Document: craftagent.Document{WorkspaceID: "w", PageID: "p", App: craftapps.Sheet, Format: "xlsx", Head: 4}}

	res, err := svc.Tools(t.Context(), a, b, craftagent.Query{Text: "chart", Withheld: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Class == craftagent.ClassStructure {
			t.Fatalf("structural tool offered: %+v", res.Tools)
		}
	}
	catalog, err := svc.Catalog(t.Context(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := catalog.Find("set_cell"); !ok {
		t.Fatal("cell writes must stay offered")
	}
	for _, name := range []string{"insert_chart", "set_column_width", "set_row_height", "insert_sheet"} {
		if _, ok := catalog.Find(name); ok {
			t.Fatalf("%s offered", name)
		}
		if _, ok := catalog.FindWithheld(name); !ok {
			t.Fatalf("%s not reported withheld", name)
		}
	}
	if _, err := svc.Tools(t.Context(), a, b, craftagent.Query{Tool: "insert_chart"}); craftagent.AsRefusal(err) == nil || craftagent.AsRefusal(err).Reason != craftagent.ReasonNotSavable {
		t.Fatalf("schema of a withheld tool: %v", err)
	}
	out := svc.Call(t.Context(), a, b, craftagent.Call{Tool: "insert_chart", BaseVersion: 4, RequestID: "r1",
		Params: json.RawMessage(`{"range":"A1:D5","type":"column","title":"Sales 2026"}`)})
	if out.Status != craftagent.StatusRefused || out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonNotSavable ||
		out.Refusal.Hint == "" || out.Refusal.Retry != craftagent.RetryNever || out.Version != 0 {
		t.Fatalf("chart call: %+v %+v", out, out.Refusal)
	}

	// The gridcraft MCP route (mcp__gridcraft__*) lists cell tools only; a chart, width or
	// height asked there is refused with the reason and what to tell the person.
	for _, params := range []string{
		`{"name":"insert_chart","arguments":{"range":"A1:D5","type":"column","title":"Sales 2026"}}`,
		`{"name":"execute_command","arguments":{"command":"home.columnWidth","params":{"cols":"B:B","width":140}}}`,
		`{"name":"set_row_height","arguments":{"rows":"1:1","height":40}}`,
	} {
		if _, reason := parseGridCraftMCPTool(json.RawMessage(params), true); reason != gridCraftMCPCapabilityUnavailable {
			t.Fatalf("%s: %q", params, reason)
		}
		var body map[string]string
		if json.Unmarshal(gridCraftStructuralUnavailableText(gridCraftMCPCapabilityUnavailable, json.RawMessage(params)), &body) != nil ||
			body["reason"] != gridCraftMCPCapabilityUnavailable || !strings.Contains(body["message"], "nothing was changed") ||
			!strings.Contains(body["hint"], "newer GridCraft engine") || !strings.Contains(body["hint"], "Do not rebuild it") {
			t.Fatalf("%s: %v", params, body)
		}
	}
	for _, tc := range []struct{ reason, params string }{
		{gridCraftMCPCapabilityUnavailable, `{"name":"execute_command","arguments":{"command":"file.save"}}`},
		{CraftSheetReasonInvalid, `{"name":"insert_chart","arguments":{}}`},
	} {
		if got := string(gridCraftStructuralUnavailableText(tc.reason, json.RawMessage(tc.params))); got != `{"reason":"`+tc.reason+`"}` {
			t.Fatalf("%s: %s", tc.params, got)
		}
	}
}

// The same engine and edit_workbook: it is not listed, values can still be written,
// and an agent that asks for it or calls it learns that this server lacks it.
func TestEditWorkbookOnAnEngineWithoutIt(t *testing.T) {
	g := &gridCraftAgentAdapter{}
	g.qualified.application.Store.Format = mooring.NativeFormatWorkbook
	a := rc5GridCraft{g}
	svc := &craftagent.Service{Flags: craftagent.StaticFlags{craftapps.Sheet: true, gridCraftStructuralFlagApp: true}}
	b := craftagent.Binding{WorkspaceID: "w", UserID: "u", AgentID: "a", Write: true,
		Document: craftagent.Document{WorkspaceID: "w", PageID: "p", App: craftapps.Sheet, Format: "xlsx", Head: 4}}
	res, err := svc.Tools(t.Context(), a, b, craftagent.Query{})
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, tool := range res.Tools {
		listed[tool.Name] = true
	}
	if listed[gridCraftEditTool] || !listed["set_cell"] || !listed["read_range"] {
		t.Fatalf("listed %v", listed)
	}
	clear := func(what string, r *craftagent.Refusal) {
		t.Helper()
		if r == nil || r.Reason != craftagent.ReasonNotSavable || r.Retry != craftagent.RetryNever ||
			!strings.Contains(r.Message, "does not offer that tool") || !strings.Contains(r.Hint, "newer version of this editor") {
			t.Errorf("%s: %+v", what, r)
		}
	}
	for _, name := range []string{gridCraftEditTool, "insert_chart"} {
		_, err := svc.Tools(t.Context(), a, b, craftagent.Query{Tool: name})
		clear("the schema of "+name, craftagent.AsRefusal(err))
		out := svc.Call(t.Context(), a, b, craftagent.Call{Tool: name, BaseVersion: 4, RequestID: "r1",
			Params: json.RawMessage(`{"sheets":[{"sheet":"Sheet1","insert_rows":[{"before":2}]}]}`)})
		clear("a call of "+name, out.Refusal)
		if out.Status != craftagent.StatusRefused || out.Version != 0 {
			t.Errorf("%s: %+v", name, out)
		}
	}
}

func TestGridCraftMCPWorksheetRefusalNamesExactCraftTool(t *testing.T) {
	for _, params := range []string{
		`{"name":"insert_sheet","arguments":{"name":"Prices"}}`,
		`{"name":"execute_command","arguments":{"command":"home.insertSheet","params":{"name":"Prices"}}}`,
	} {
		raw := json.RawMessage(params)
		_, reason := parseGridCraftMCPTool(raw, true)
		if reason != gridCraftMCPCapabilityUnavailable {
			t.Fatalf("%s: %q", params, reason)
		}
		var body map[string]string
		if err := json.Unmarshal(gridCraftStructuralUnavailableText(reason, raw), &body); err != nil {
			t.Fatal(err)
		}
		if body["tool"] != "home.insertSheet" || !strings.Contains(body["message"], "a new worksheet") ||
			!strings.Contains(body["message"], "nothing was changed") || !strings.Contains(body["hint"], `craft_tools with tool="insert_sheet"`) ||
			!strings.Contains(body["hint"], "craft_call only if the catalog offers") {
			t.Fatalf("%s: %v", params, body)
		}
	}
}

// D10: craft_tools on a GridCraft document answered engine_error because the
// handler ran the catalog with the request's own context, not the chat run's
// bound one; the hosted read could not authorize the document read. The
// context bindCraftAgent returns is the bound one, and it reads the document.
func TestCraftAgentBindingCarriesTheChatRunContext(t *testing.T) {
	r := newChatRunSheetRig(t, true, "sheet-own")
	if _, err := r.attach(t); err != nil {
		t.Fatal(err)
	}
	r.m.documents.mu.Lock()
	app := r.m.documents.applications[craftapps.Sheet]
	app.Store.Format = mooring.NativeFormatWorkbook
	app.Store.EngineRevision, app.Store.EngineSHA256, app.Store.EditorBundle = strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64)
	app.Store.Validate = func(context.Context, []byte) error { return nil }
	r.m.documents.applications[craftapps.Sheet] = app
	r.m.documents.mu.Unlock()
	manager := craftsession.NewManager(craftsession.Config{HostedGridcraft: true})
	defer manager.Close()
	r.m.config.GridCraftMCPPilot = func(context.Context, string, string) bool { return true }
	r.m.config.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return manager }

	// The Sheet is kept as its Excel file, as the hosted engine requires.
	versions := artifacts.NewVersionStore(r.f.rig.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	if _, err := versions.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: r.a.WorkspaceID, PageID: "sheet-own"}, artifacts.VersionRequest{EntryPoint: "workbook.xlsx", BaseVersion: 1,
		Files: map[string]artifacts.VersionFile{"workbook.xlsx": {MediaType: mooring.WorkbookMediaTypeXLSX, Content: []byte("PK")}}}, func(context.Context, *sql.Tx) (string, error) { return "user:" + r.a.HumanUserID, nil }); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/", nil).WithContext(r.ctx())
	req.Header.Set("Authorization", "Bearer bearer")
	svc, b, adapter, ctx, refusal := r.m.bindCraftAgent(req, r.a, "")
	if refusal != nil || svc == nil || adapter == nil || b.Document.PageID != "sheet-own" {
		t.Fatalf("bind: %+v %+v", b, refusal)
	}
	if _, ok := ctx.Value(craftNativeAgentContextKey{}).(*craftNativeAgentCall); !ok {
		t.Fatal("the binding's context is not the chat run's")
	}
	g := adapter.(*gridCraftAgentAdapter)
	if _, err := g.store.Read(ctx, g.e.grant.Scope); err != nil {
		t.Fatalf("the bound context cannot read the document: %v", err)
	}
	if _, err := g.store.Read(req.Context(), g.e.grant.Scope); err == nil {
		t.Fatal("the request's own context read the document; the test proves nothing")
	}
}

// MED1 (review 78db00b6a): engine_busy says "send the same request_id again", so that retry
// must run the engine, not replay the busy answer. The craft_call claim is given back, and
// the Sheet write moves to the request's next attempt past every stored retryable refusal;
// a saved or finally refused attempt is replayed as it is.
func TestGridCraftBusyThenSameRequestIDRunsAgain(t *testing.T) {
	r := newChatRunSheetRig(t, true, "sheet-own")
	db := r.f.rig.db
	e, err := r.attach(t)
	if err != nil {
		t.Fatal(err)
	}
	app, _ := r.m.documents.application(craftapps.Sheet)
	cfg := app.Store
	cfg.Enabled, cfg.Leases, cfg.Authorize = r.m.human.enabled, r.m.human.leases, r.m.human.authorizeNative
	cfg.EngineRevision, cfg.EngineSHA256, cfg.EditorBundle = strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64)
	cfg.Validate = func(context.Context, []byte) error { return nil }
	store := mooring.NewNativeStore(db, cfg)
	b := craftagent.Binding{WorkspaceID: r.a.WorkspaceID, UserID: r.a.HumanUserID, AgentID: r.a.AgentID, RunID: r.a.RunID, ChatID: r.a.ChatID,
		Document: craftagent.Document{WorkspaceID: r.a.WorkspaceID, PageID: "sheet-own", App: craftapps.Sheet}, Write: true}
	ctx := context.WithValue(context.WithValue(r.ctx(), craftNativeAgentContextKey{}, &craftNativeAgentCall{r.m, e, sha256.Sum256([]byte("bearer"))}), craftNativeChatRunKey{}, true)
	g := &gridCraftAgentAdapter{m: r.m, e: e, store: store}
	ledger := &craftAgentDBLedger{m: r.m}
	call := craftagent.Call{Tool: "insert_chart", Params: json.RawMessage(`{"range":"A1:D5","type":"column","title":"Sales 2026"}`), BaseVersion: 1, RequestID: "c1"}
	hash := craftAgentCallSHA(call)
	refusal := func(reason string) craftagent.Outcome {
		return craftagent.Outcome{Status: craftagent.StatusRefused, RequestID: "c1", Refusal: gridCraftAgentRefusal(reason)}
	}

	// The craft_call ledger: busy gives the claim back, a final refusal is replayed.
	if prior, err := ledger.Claim(ctx, b, "c1", hash); prior != nil || err != nil {
		t.Fatalf("claim: %v %v", prior, err)
	}
	g.finishRefused(ctx, ledger, b, refusal(CraftSheetReasonBusy))
	if prior, err := ledger.Claim(ctx, b, "c1", hash); prior != nil || err != nil {
		t.Fatalf("the retry after busy did not get the claim: %+v %v", prior, err)
	}
	g.finishRefused(ctx, ledger, b, refusal(CraftSheetReasonAgentPolicy))
	if prior, err := ledger.Claim(ctx, b, "c1", hash); err != nil || prior == nil || prior.Refusal == nil || prior.Refusal.Reason != craftagent.ReasonAgentPolicy {
		t.Fatalf("a final refusal was not replayed: %+v %v", prior, err)
	}

	// The Sheet write ledger: which invocation the next write of request c2 uses.
	pin := store.EnginePin()
	audit := func(invocation, state, reason string) {
		t.Helper()
		mustExec(t, db, `INSERT INTO chat_sheet_apply_audits(id, chat_id, run_id, request_id, request_digest, claim_until, state, reason)
			VALUES(?,?,?,?,?,unixepoch()+60,?,?)`, generateCUID(), r.a.ChatID, r.a.RunID, gridCraftMCPRequestID(e.grant.Scope, pin, invocation), make([]byte, 32), state, reason)
	}
	if got := r.m.gridCraftAgentInvocation(ctx, e, pin, "c2"); got != "craftagent:c2" {
		t.Fatalf("first attempt %q", got)
	}
	audit("craftagent:c2", "refused", CraftSheetReasonBusy)
	if got := r.m.gridCraftAgentInvocation(ctx, e, pin, "c2"); got != "craftagent:c2#1" {
		t.Fatalf("the retry after busy would replay busy: %q", got)
	}
	audit("craftagent:c2#1", "refused", gridCraftMCPClaimExpired)
	audit("craftagent:c2#2", "saved", "")
	if got := r.m.gridCraftAgentInvocation(ctx, e, pin, "c2"); got != "craftagent:c2#2" {
		t.Fatalf("a saved attempt must be replayed, not run again: %q", got)
	}
	audit("craftagent:c3", "refused", CraftSheetReasonAgentPolicy)
	if got := r.m.gridCraftAgentInvocation(ctx, e, pin, "c3"); got != "craftagent:c3" {
		t.Fatalf("a final refusal must be replayed: %q", got)
	}
}

// A chart asked through mcp__gridcraft__list_commands or inspect_workbook on an engine without
// the structural writer: the answer carries a machine-readable withheld list with the code
// needs_newer_engine, in the text the agent reads and as a field the run records.
func TestGridCraftMCPListCommandsNamesWithheldStructuralOperations(t *testing.T) {
	answer := json.RawMessage(`{"isError":false,"content":[{"type":"text","text":"[{\"id\":\"cell.set\"}]"}]}`)
	var out struct {
		IsError  bool `json:"isError"`
		Content  []struct{ Type, Text string }
		Withheld struct {
			Withheld []map[string]string `json:"withheld"`
		} `json:"withheld"`
	}
	for _, tc := range []struct {
		structural bool
		code       string
	}{{false, "needs_newer_engine"}, {true, "craft_call_only"}} {
		raw, err := json.Marshal(gridCraftMCPAddWithheld(answer, tc.structural))
		if err != nil || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("%s %v", raw, err)
		}
		if out.IsError || len(out.Content) != 2 || out.Content[0].Text != `[{"id":"cell.set"}]` || len(out.Withheld.Withheld) != len(gridCraftStructuralOps) {
			t.Fatalf("%s", raw)
		}
		var note struct {
			Withheld []map[string]string `json:"withheld"`
		}
		if json.Unmarshal([]byte(out.Content[1].Text), &note) != nil || len(note.Withheld) != len(gridCraftStructuralOps) {
			t.Fatalf("note %s", out.Content[1].Text)
		}
		for i, op := range []string{"insert_chart", "home.columnWidth", "home.rowHeight", "home.insertSheet"} {
			w := note.Withheld[i]
			if w["operation"] != op || w["what"] == "" || w["code"] != tc.code || w["reason"] == "" || out.Withheld.Withheld[i]["code"] != tc.code {
				t.Fatalf("%d: %v", i, w)
			}
			tool := []string{"insert_chart", "set_column_width", "set_row_height", "insert_sheet"}[i]
			if tc.structural && (!strings.Contains(w["reason"], `craft_tools with tool="`+tool+`"`) || !strings.Contains(w["reason"], "only if")) {
				t.Fatalf("missing conditional lookup for %s: %v", tool, w)
			}
		}
		if !tc.structural && !strings.Contains(note.Withheld[0]["reason"], "newer GridCraft engine") {
			t.Fatalf("%v", note.Withheld[0])
		}
	}
	// An error answer or one that is not the engine's envelope is left as it is.
	refused := json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"x"}]}`)
	if got := gridCraftMCPAddWithheld(refused, false); string(got.(json.RawMessage)) != string(refused) {
		t.Fatalf("%v", got)
	}
	if got := gridCraftMCPAddWithheld(map[string]any{"tools": 1}, false); got.(map[string]any)["tools"] != 1 {
		t.Fatalf("%v", got)
	}
}
