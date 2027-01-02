package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// oneCellEngine writes value into A1 of the first sheet, whatever it is asked.
type oneCellEngine struct {
	value string
	runs  int
	made  []byte // the last file it wrote
}

func (e *oneCellEngine) Turn(context.Context) (func(), error) { return func() {}, nil }

func (e *oneCellEngine) Run(_ context.Context, file []byte, _ []sheetedit.Command) ([]byte, error) {
	e.runs++
	if e.value == "" {
		return nil, &sheetedit.StepError{Step: 1, Why: "no such thing"}
	}
	in, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	for _, f := range in.File {
		r, err := f.Open()
		if err != nil {
			return nil, err
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(f.Name, "sheet1.xml") {
			raw = []byte(strings.Replace(string(raw), `<sheetData/>`, `<sheetData><row r="1"><c r="A1"><v>`+e.value+`</v></c></row></sheetData>`, 1))
		}
		w, err := z.Create(f.Name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(raw); err != nil {
			return nil, err
		}
	}
	err = z.Close()
	e.made = out.Bytes()
	return out.Bytes(), err
}

func (e *oneCellEngine) Calculate(_ context.Context, file []byte, _ sheetresults.Report) ([]byte, sheetresults.Written, error) {
	return file, sheetresults.Written{}, nil
}

// editScenario is a chat run on a workbook, as craft_call binds it.
func editScenario(t *testing.T, workbook []byte, engine sheetedit.Engine) (*sitScenario, *gridCraftAgentAdapter, craftagent.Binding, context.Context) {
	t.Helper()
	return editScenarioFrom(t, workbook, engine, func(*sitScenario) {})
}

// editScenarioMadeHere is the same with a workbook that began empty in Crewship:
// what it holds is its second version.
func editScenarioMadeHere(t *testing.T, workbook []byte, engine sheetedit.Engine) (*sitScenario, *gridCraftAgentAdapter, craftagent.Binding, context.Context) {
	t.Helper()
	s, g, b, ctx := editScenarioFrom(t, workbook, engine, func(s *sitScenario) {
		s.savedBy("user:"+s.f.a.HumanUserID, 1)
		_, blank, _ := craftapps.Blank(craftapps.Sheet)
		digest := sha256.Sum256(blank)
		mustExec(t, s.f.rig.db, `UPDATE artifact_versions SET manifest_json=replace(manifest_json,
			(SELECT json_extract(f.value,'$.hash') FROM json_each(manifest_json,'$.files') f WHERE f.key=json_extract(manifest_json,'$.entry_point')),?) WHERE page_id='sheet-own' AND version=1`, hex.EncodeToString(digest[:]))
	})
	if !g.m.sheetMadeHere(ctx, b.WorkspaceID, b.Document.PageID) || b.Document.Head != 2 {
		t.Fatalf("not a workbook made here: %+v", b.Document)
	}
	return s, g, b, ctx
}

func editScenarioFrom(t *testing.T, workbook []byte, engine sheetedit.Engine, before func(*sitScenario)) (*sitScenario, *gridCraftAgentAdapter, craftagent.Binding, context.Context) {
	t.Helper()
	s := newSheetITScenarioWithWorkbook(t, workbook, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	manager := craftsession.NewManager(craftsession.Config{HostedGridcraft: true})
	t.Cleanup(manager.Close)
	s.m.config.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return manager }
	s.m.config.GridCraftMCPPilot = func(context.Context, string, string) bool { return true }
	s.m.config.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return true }
	before(s)
	s.humanSession()
	s.send("Fill in the workbook", true)
	a := s.f.a
	master := s.f.pages.artifactMasterToken
	runKey := internaltoken.DeriveAgentRunKey(master, a.WorkspaceID, a.CrewID)
	var b craftagent.Binding
	var adapter craftagent.Adapter
	var bound context.Context
	handler := s.resolver.internal.requireInternal(withHostChatOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, allowed := s.m.human.pages.artifactAgentRequestMode(w, r, false)
		if !allowed {
			return
		}
		run, _ := r.Context().Value(artifactRunKey{}).(*artifactRunAuthority)
		var refusal *craftagent.Refusal
		if _, b, adapter, bound, refusal = s.m.bindCraftAgent(r, run, ""); refusal != nil {
			t.Errorf("bind: %+v", refusal)
		}
	})))
	req := httptest.NewRequest("POST", "/", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(master, a.WorkspaceID, a.CrewID))
	req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(runKey, a.WorkspaceID, a.AgentID, s.resolver.runID))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if adapter == nil {
		t.Fatalf("not bound: %d %s", rec.Code, rec.Body)
	}
	g := adapter.(*gridCraftAgentAdapter)
	g.edit = engine
	return s, g, b, bound
}

var editTool = craftagent.Tool{Name: gridCraftEditTool, Class: craftagent.ClassStructure, Access: craftagent.AccessWrite}

func TestEditWorkbookSavesReplaysAndIsUndone(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	engine := &oneCellEngine{value: "5"}
	s, g, b, ctx := editScenario(t, blank, engine)
	if ok, why := g.Savable(ctx, b.Document, craftagent.PolicyTool{Name: gridCraftEditTool, Class: craftagent.ClassStructure}); !ok {
		t.Fatalf("not offered: %s", why)
	}
	call := craftagent.Call{Tool: gridCraftEditTool, BaseVersion: b.Document.Head, RequestID: "e1", Params: json.RawMessage(`{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[5]]}]}]}`)}
	out, err := g.Commit(ctx, b, editTool, call)
	if err != nil || out.Status != craftagent.StatusSaved || out.Version != b.Document.Head+1 || out.Editor == nil || out.Editor.Mode != craftagent.HandoffReload {
		t.Fatalf("%+v %+v %v", out, out.Refusal, err)
	}
	want := []craftagent.Change{{Kind: "addresses", Target: "kept"}, {Kind: "range", Target: "'Sheet1'!A1", Count: 1}}
	if !reflect.DeepEqual(out.Editor.Changes, want) {
		t.Errorf("changes %+v", out.Editor.Changes)
	}
	var stored sheetedit.Saved
	if json.Unmarshal(out.Stored, &stored) != nil || len(stored.Sheets) != 1 || stored.Sheets[0].Used != "A1" || len(stored.Written) != 1 || stored.Written[0] != "'Sheet1'!A1" {
		t.Fatalf("stored %s", out.Stored)
	}
	again, err := g.Commit(ctx, b, editTool, call)
	if err != nil || !again.Replayed || again.Version != out.Version || engine.runs != 1 || string(again.Stored) != string(out.Stored) {
		t.Fatalf("replay: %+v %v, %d runs", again, err, engine.runs)
	}
	undone := g.undoStructural(ctx, b, out.Version, "u1")
	if undone.Status != craftagent.StatusSaved || undone.Version != out.Version+1 {
		t.Fatalf("undo: %+v %+v", undone, undone.Refusal)
	}
	state, err := g.store.Read(ctx, g.e.grant.Scope)
	if err != nil {
		t.Fatal(err)
	}
	if now, err := nativeAgentDocumentBytes(state); err != nil || sha256.Sum256(now) != sha256.Sum256(blank) {
		t.Fatalf("undo did not bring the bytes back: %v", err)
	}
	_ = s
}

// What an open editor hears: every sheet, and as many ranges as it reads.
func TestEditWorkbookChanges(t *testing.T) {
	w := &gridCraftWorkbookEdit{}
	plan := &w.result.Plan
	plan.Moved, plan.Gone = true, []string{"Old"}
	plan.Change.Sheets = []sheetproof.Sheet{{Name: "Kept", From: "Kept"}, {Name: "It's", From: "Its"}, {Name: "New"}}
	for i := 0; i < 300; i++ {
		plan.Areas, plan.Sizes = append(plan.Areas, "'New'!A1:B2"), append(plan.Sizes, 4)
	}
	got := w.changes()
	if len(got) != maxHandoffChanges || !reflect.DeepEqual(got[:5], []craftagent.Change{{Kind: "addresses", Target: "moved"}, {Kind: "sheet_deleted", Target: "Old"},
		{Kind: "sheet_renamed", Target: "It's"}, {Kind: "sheet_added", Target: "New"}, {Kind: "range", Target: "'New'!A1:B2", Count: 4}}) || got[199] != (craftagent.Change{Kind: "truncated", Count: 300 - 195}) {
		t.Errorf("%d changes, %+v … %+v", len(got), got[:5], got[len(got)-1])
	}
}

// A refusal says which parameter and why, and nothing is saved.
func TestEditWorkbookRefusals(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	engine := &oneCellEngine{value: "6"}
	_, g, b, ctx := editScenario(t, blank, engine)
	for i, tc := range []struct{ value, params, reason, detail string }{
		{"6", `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[5]]}]}]}`, craftagent.ReasonLostFidelity, "A1"},
		{"7", `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[5]]}]}]}`, craftagent.ReasonLostFidelity, "use them; otherwise tell the person"},
		{"6", `{"sheets":[{"sheet":"Nope"}]}`, craftagent.ReasonInvalid, `"param":"sheets[0].sheet"`},
		{"6", `{"sheets":[{}]}`, craftagent.ReasonInvalid, "name is required"},
		{"6", `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[["=WEBSERVICE(\"http://example.com\")"]]}]}]}`, craftagent.ReasonInvalid, "the function WEBSERVICE is not offered"},
		{"", `{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[5]]}]}]}`, craftagent.ReasonInvalid, "the engine refused it: no such thing"},
	} {
		engine.value = tc.value
		out, err := g.Commit(ctx, b, editTool, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: b.Document.Head, RequestID: "r" + string(rune('0'+i)), Params: json.RawMessage(tc.params)})
		refusal := out.Refusal
		if err != nil {
			refusal = craftagent.AsRefusal(err)
		}
		if refusal == nil || refusal.Reason != tc.reason {
			t.Errorf("%s: %+v %v", tc.params, out, err)
			continue
		}
		if tc.reason == craftagent.ReasonLostFidelity && i == 0 && !strings.Contains(refusal.Message, `What would differ: sheet "Sheet1", cell A1: `) {
			t.Errorf("%s: message %q", tc.params, refusal.Message)
		}
		detail, _ := json.Marshal(refusal.Detail)
		var plain any
		_ = json.Unmarshal(detail, &plain)
		var said bytes.Buffer
		enc := json.NewEncoder(&said)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(plain)
		if !strings.Contains(said.String(), tc.detail) {
			t.Errorf("%s: detail %s", tc.params, detail)
		}
	}
	if state, err := g.store.Read(ctx, g.e.grant.Scope); err != nil || state.LatestVersion != b.Document.Head {
		t.Errorf("a refused call saved version %d, %v", state.LatestVersion, err)
	}
}

// Only a workbook that began empty here, and that no file replaced, is written
// anew; any other takes the change into its own file.
func TestEditWorkbookWritesAnewOnlyAWorkbookMadeHere(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	tool := craftagent.PolicyTool{Name: gridCraftEditTool, Class: craftagent.ClassStructure}
	refused := func(name string, g *gridCraftAgentAdapter, b craftagent.Binding, ctx context.Context) {
		t.Helper()
		if ok, why := g.Savable(ctx, b.Document, tool); !ok {
			t.Errorf("%s: not offered: %s", name, why)
		}
		out, err := g.Commit(ctx, b, editTool, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: b.Document.Head, RequestID: "x", Params: json.RawMessage(`{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[5]]}]}]}`)})
		if raw, _ := json.Marshal(out.Refusal); err != nil || !strings.Contains(string(raw), sheetedit.OtherProgram) {
			t.Errorf("%s: %s %v", name, raw, err)
		}
	}
	s, g, b, ctx := editScenario(t, blank, &oneCellEngine{value: "5"})
	mustExec(t, s.f.rig.db, `INSERT INTO audit_logs(id,workspace_id,action,entity_type,entity_id,metadata) VALUES('import-1',?,?,'page',?,'{"source":"import"}')`,
		b.WorkspaceID, auditActionCraftSheetSaved, b.Document.PageID)
	refused("a file replaced the workbook", g, b, ctx)
	uploaded, err := (&oneCellEngine{value: "1"}).Run(t.Context(), blank, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, g, b, ctx = editScenario(t, uploaded, &oneCellEngine{value: "5"})
	refused("an uploaded workbook", g, b, ctx)
	g.edit = nil
	if ok, why := g.Savable(ctx, b.Document, tool); ok || why != craftagent.WithheldHostDisabled {
		t.Error("offered without an engine")
	}
}

// An answer too long for the ledger loses parts of it, never its place there.
func TestCraftAgentOutcomeOfAnyLengthIsKept(t *testing.T) {
	long, _ := json.Marshal(strings.Repeat("x", 2*craftAgentOutcomeMax))
	raw, err := craftAgentOutcomeJSON(craftagent.Outcome{Status: craftagent.StatusSaved, Version: 7, Stored: long})
	if err != nil || len(raw) > craftAgentOutcomeMax || !strings.Contains(raw, `"version":7`) {
		t.Fatalf("%d bytes, %v", len(raw), err)
	}
}

// catalogSheet answers with the tools of a real structural worker.
type catalogSheet struct{ *gridCraftAgentAdapter }

func (catalogSheet) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	return append(gridCraftEngineTools(gridCraftStructuralCatalog, true),
		craftagent.EngineTool{Name: gridCraftEditTool, Description: sheetedit.Description, InputSchema: json.RawMessage(sheetedit.Schema)}), nil
}

// In a workbook made in Crewship one tool does it all: a search finds it first
// and the single tools it replaces point to it. Another workbook keeps them, and
// has it only for what no single tool does: formats.
func TestEditWorkbookIsFoundFirst(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	uploaded, err := (&oneCellEngine{value: "1"}).Run(t.Context(), blank, nil)
	if err != nil {
		t.Fatal(err)
	}
	replaced := []string{"insert_chart", "insert_sheet", "set_column_width", "set_row_height"}
	for name, c := range map[string]struct {
		file []byte
		edit sheetedit.Engine
		made bool
	}{"made here": {blank, &oneCellEngine{}, true}, "uploaded": {uploaded, &oneCellEngine{}, false}, "no engine for it": {blank, nil, false}} {
		_, g, b, ctx := editScenario(t, c.file, c.edit)
		if c.edit == nil {
			g.edit = nil
		}
		g.structural = g.manager
		svc := &craftagent.Service{Flags: craftagent.StaticFlags{craftapps.Sheet: true}}
		sheet := catalogSheet{g}
		for _, query := range []string{"chart", "sheet", "width", "format"} {
			found, err := svc.Tools(ctx, sheet, b, craftagent.Query{Text: query})
			if err != nil {
				t.Fatal(name, query, err)
			}
			if first := len(found.Tools) != 0 && found.Tools[0].Name == gridCraftEditTool; first != (c.made || name == "uploaded" && query == "format") {
				t.Errorf("%s: %q finds %+v", name, query, found.Tools)
			}
		}
		catalog, err := svc.Catalog(ctx, sheet, b)
		if err != nil {
			t.Fatal(err)
		}
		if format, _ := catalog.FindWithheld("format_range"); (format.Withheld == craftagent.WithheldUse+gridCraftEditTool) != (c.edit != nil) {
			t.Errorf("%s: format_range %q", name, format.Withheld)
		}
		for _, tool := range replaced {
			if _, offered := catalog.Find(tool); offered == c.made {
				t.Errorf("%s: %s offered: %t", name, tool, offered)
			}
		}
		if !c.made {
			continue
		}
		out := svc.Call(ctx, sheet, b, craftagent.Call{Tool: "insert_chart", Params: json.RawMessage(`{"range":"A1:A6,D1:D6"}`), BaseVersion: 1, RequestID: "chart-1"})
		if out.Refusal == nil || !strings.Contains(out.Refusal.Hint, "Call edit_workbook instead") {
			t.Errorf("the refusal: %+v", out.Refusal)
		}
		start, err := svc.Start(ctx, sheet, b)
		if err != nil || start == nil {
			t.Fatalf("start %+v: %v", start, err)
		}
		if _, ok := start.Schemas[gridCraftEditTool]; !ok || len(start.Schemas) != 1 {
			t.Errorf("schemas %v", start.Schemas)
		}
	}
}

// Where edit_workbook could not do its work, the next list of tools has the
// single ones that its answer names, and only there. What it refused to save,
// none of them would save either.
func TestEditWorkbookGivesTheSingleToolsBack(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	engine := &oneCellEngine{value: "7"}
	s, g, b, ctx := editScenario(t, blank, engine)
	g.structural = g.manager
	svc := &craftagent.Service{Flags: craftagent.StaticFlags{craftapps.Sheet: true}}
	offered := func(b craftagent.Binding, runID string) bool {
		t.Helper()
		was := g.e.chat.authority.RunID
		defer func() { g.e.chat.authority.RunID = was }()
		g.e.chat.authority.RunID, b.RunID = runID, runID
		c, err := svc.Catalog(ctx, catalogSheet{g}, b)
		if err != nil {
			t.Fatal(err)
		}
		_, ok := c.Find("insert_chart")
		return ok
	}
	edit := func(b craftagent.Binding, id string) string {
		t.Helper()
		out := svc.Call(ctx, catalogSheet{g}, b, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: b.Document.Head, RequestID: id,
			Params: json.RawMessage(`{"sheets":[{"sheet":"Sheet1","cells":[{"at":"A1","values":[[5]]}]}]}`)})
		if out.Refusal == nil {
			t.Fatalf("%s was saved: %+v", id, out)
		}
		detail, _ := json.Marshal(out.Refusal.Detail)
		return string(detail)
	}
	run := b.RunID
	if offered(b, run) {
		t.Fatal("insert_chart is offered before anything failed")
	}
	// Another number than the one asked for in a cell nobody named.
	engine.value = "6</v></c><c r=\"B1\"><v>9"
	if said := edit(b, "wrong"); !strings.Contains(said, "insert_chart") {
		t.Errorf("wrong result: %s", said)
	}
	if !offered(b, run) {
		t.Error("the answer names insert_chart, and it is withheld")
	}
	if offered(b, "another-run") {
		t.Error("one run's failure changed the tools of another")
	}
	for name, op := range gridCraftStructuralOps {
		if lost := op.verify(ctx, blank, engine.made); len(lost) == 0 {
			t.Errorf("%s would save what edit_workbook refused", name)
		}
	}

	// The next version is larger than it can change, for whoever asks.
	var large bytes.Buffer
	in, err := zip.NewReader(bytes.NewReader(blank), int64(len(blank)))
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(&large)
	for _, f := range in.File {
		if err := z.Copy(f); err != nil {
			t.Fatal(err)
		}
	}
	w, err := z.CreateHeader(&zip.FileHeader{Name: "xl/media/image1.png", Method: zip.Store})
	if err == nil {
		_, err = w.Write(make([]byte, 9<<20))
	}
	if err != nil || z.Close() != nil {
		t.Fatal(err)
	}
	versions := artifacts.NewVersionStore(s.f.rig.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	if _, err := versions.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: b.WorkspaceID, PageID: b.Document.PageID}, artifacts.VersionRequest{EntryPoint: "workbook.xlsx", BaseVersion: b.Document.Head,
		Files: map[string]artifacts.VersionFile{"workbook.xlsx": {MediaType: mooring.WorkbookMediaTypeXLSX, Content: large.Bytes()}}}, func(context.Context, *sql.Tx) (string, error) { return "agent:" + b.AgentID, nil }); err != nil {
		t.Fatal(err)
	}
	b.Document.Head++
	// The person allows changes to this version.
	b.ConsentVersion, g.e.chat.consentVersion = b.Document.Head, b.Document.Head
	if offered(b, run) {
		t.Error("the failure of one version changed the tools of the next")
	}
	runs := engine.runs
	if said := edit(b, "large"); !strings.Contains(said, "this workbook is too large") || !strings.Contains(said, "insert_chart") || strings.Contains(said, "smaller") || engine.runs != runs {
		t.Errorf("too large: %s, %d runs", said, engine.runs-runs)
	}
	if !offered(b, run) || !offered(b, "another-run") {
		t.Error("a workbook too large for edit_workbook has no other tool")
	}
}

func TestEditFailuresAreBounded(t *testing.T) {
	var f gridCraftEditFailures
	f.note("w", "p", 1, "r", &sheetedit.Problem{})
	f.note("w", "p", 1, "", sheetedit.ErrResults)
	if len(f.list) != 0 {
		t.Errorf("%d records of what is no failure of the tool", len(f.list))
	}
	for v := int64(1); v <= maxEditFailures+5; v++ {
		f.note("w", "p", v, "r", sheetedit.ErrResults)
	}
	if len(f.list) != maxEditFailures || !f.has("w", "p", maxEditFailures+5, "r") {
		t.Errorf("%d records", len(f.list))
	}
	old := gridCraftEditFailure{"w", "p", maxEditFailures + 5, "r"}
	f.list[old] = time.Now().Add(-editFailureLife - time.Minute)
	if f.has("w", "p", old.version, "r") {
		t.Error("a record outlived its time")
	}
	f.note("w", "q", 1, "r", sheetproof.ErrTooLarge)
	if _, ok := f.list[old]; ok {
		t.Error("an old record stays")
	}
}

// The start of a new document has to show edit_workbook, whatever is
// added to its schema.
func TestEditWorkbookFitsTheStart(t *testing.T) {
	tool := craftagent.EngineTool{Name: gridCraftEditTool, Description: sheetedit.Description, InputSchema: json.RawMessage(sheetedit.Schema)}
	if !craftagent.StartFits(craftapps.Sheet, tool) {
		t.Errorf("%d bytes of schema leave edit_workbook out", len(tool.InputSchema)+len(tool.Description))
	}
	tool.Description = strings.Repeat("x", craftagent.MaxStartBytes)
	if craftagent.StartFits(craftapps.Sheet, tool) {
		t.Error("a schema over the limit fits")
	}
}

// A workbook another program made: only how it looks changes, in its own file,
// and undo brings the version before back.
func TestEditWorkbookChangesAForeignWorkbookInPlace(t *testing.T) {
	file, err := os.ReadFile("../sheetpatch/testdata/everything.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	engine := &oneCellEngine{value: "5"}
	s, g, b, ctx := editScenario(t, file, engine)
	head := b.Document.Head
	call := craftagent.Call{Tool: gridCraftEditTool, BaseVersion: head, RequestID: "look-1", Params: json.RawMessage(`{"sheets":[{"sheet":"Data","freeze":"A2","widths":[{"columns":"B","chars":20}],"formats":[{"range":"A1:D1","fill":"#FFE699","bold":true}]}]}`)}
	out, err := g.Commit(ctx, b, editTool, call)
	if err != nil || out.Status != craftagent.StatusSaved || out.Version != head+1 {
		t.Fatalf("%+v %+v %v", out, out.Refusal, err)
	}
	if !strings.Contains(string(out.Stored), "Values and formulas are as they were") {
		t.Errorf("%s", out.Stored)
	}
	before, after := sitParts(t, file), sitParts(t, s.stored(head+1))
	for name, old := range before {
		if changed := !bytes.Equal(old, after[name]); changed != (name == "xl/styles.xml" || name == "xl/worksheets/sheet1.xml") {
			t.Errorf("%s changed: %v", name, changed)
		}
	}
	for _, params := range []string{`{"sheets":[{"sheet":"Data","cells":[{"at":"A1","values":[[1]]}]}]}`, `{"sheets":[{"name":"New"}]}`, `{"sheets":[{"sheet":"Data","delete":true}]}`} {
		refused, err := g.Commit(ctx, b, editTool, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: head + 1, RequestID: params, Params: json.RawMessage(params)})
		raw, _ := json.Marshal(refused.Refusal)
		if err != nil || refused.Status != craftagent.StatusRefused || !strings.Contains(string(raw), sheetedit.OtherProgram) {
			t.Errorf("%s: %s %v", params, raw, err)
		}
	}
	_, locked, lb, lctx := editScenario(t, lockedWorkbook(t, `<sheetProtection sheet="1"/>`, ""), engine)
	for params, want := range map[string]string{
		`{"sheets":[{"sheet":"Data","formats":[{"range":"A1","bold":true}]}]}`: "locks the format of cells",
		`{"sheets":[{"sheet":"Data","widths":[{"columns":"A","chars":9}]}]}`:   "locks column widths",
	} {
		out, err := locked.Commit(lctx, lb, editTool, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: lb.Document.Head, RequestID: params, Params: json.RawMessage(params)})
		if raw, _ := json.Marshal(out.Refusal); err != nil || !strings.Contains(string(raw), want) {
			t.Errorf("%s: %s %v", params, raw, err)
		}
	}
	undone := g.undoStructural(ctx, b, head+1, "undo-1")
	if undone.Refusal != nil || !bytes.Equal(s.stored(undone.Version), file) {
		t.Errorf("%+v %+v", undone, undone.Refusal)
	}
	filter := json.RawMessage(`{"sheets":[{"sheet":"Data","filter":{"range":"A1:D7"}}]}`)
	s, g, b, ctx = editScenario(t, file, engine)
	filtered, err := g.Commit(ctx, b, editTool, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: b.Document.Head, RequestID: "filter-1", Params: filter})
	if err != nil || filtered.Status != craftagent.StatusSaved || filtered.Version != b.Document.Head+1 {
		t.Fatalf("%+v %+v %v", filtered, filtered.Refusal, err)
	}
	if undone = g.undoStructural(ctx, b, filtered.Version, "undo-2"); undone.Refusal != nil || !bytes.Equal(s.stored(undone.Version), file) {
		t.Errorf("%+v %+v", undone, undone.Refusal)
	}
	// A sort is one version as well, and undo brings the old order back.
	if file, err = os.ReadFile("../sheetpatch/testdata/invoices-plain.xlsx"); err != nil {
		t.Fatal(err)
	}
	s, g, b, ctx = editScenario(t, file, engine)
	sorted, err := g.Commit(ctx, b, editTool, craftagent.Call{Tool: gridCraftEditTool, BaseVersion: b.Document.Head, RequestID: "sort-1",
		Params: json.RawMessage(`{"sheets":[{"sheet":"Faktury","sort":{"range":"A1:D7","header":true,"by":[{"column":"C"}]}}]}`)})
	if err != nil || sorted.Status != craftagent.StatusSaved || sorted.Version != b.Document.Head+1 || !strings.Contains(string(sorted.Stored), "order asked for") {
		t.Fatalf("%+v %+v %v", sorted, sorted.Refusal, err)
	}
	if undone = g.undoStructural(ctx, b, sorted.Version, "undo-3"); undone.Refusal != nil || !bytes.Equal(s.stored(undone.Version), file) {
		t.Errorf("%+v %+v", undone, undone.Refusal)
	}
}
