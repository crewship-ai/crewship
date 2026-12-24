package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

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
	return out.Bytes(), err
}

func (e *oneCellEngine) Calculate(_ context.Context, file []byte, _ sheetresults.Report) ([]byte, sheetresults.Written, error) {
	return file, sheetresults.Written{}, nil
}

// editScenario is a chat run on a workbook, as craft_call binds it.
func editScenario(t *testing.T, workbook []byte, engine sheetedit.Engine) (*sitScenario, *gridCraftAgentAdapter, craftagent.Binding, context.Context) {
	t.Helper()
	s := newSheetITScenarioWithWorkbook(t, workbook, "workbook.xlsx", mooring.WorkbookMediaTypeXLSX)
	manager := craftsession.NewManager(craftsession.Config{HostedGridcraft: true})
	t.Cleanup(manager.Close)
	s.m.config.GridCraftMCPReader = func(CraftNativeDocumentProfile) *craftsession.Manager { return manager }
	s.m.config.GridCraftMCPPilot = func(context.Context, string, string) bool { return true }
	s.m.config.GridCraftMCPWritePilot = func(context.Context, *sql.Tx, string, string) bool { return true }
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

// Only a workbook that began empty here, and that no file replaced.
func TestEditWorkbookOnlyForAWorkbookMadeHere(t *testing.T) {
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	tool := craftagent.PolicyTool{Name: gridCraftEditTool, Class: craftagent.ClassStructure}
	s, g, b, ctx := editScenario(t, blank, &oneCellEngine{})
	mustExec(t, s.f.rig.db, `INSERT INTO audit_logs(id,workspace_id,action,entity_type,entity_id,metadata) VALUES('import-1',?,?,'page',?,'{"source":"import"}')`,
		b.WorkspaceID, auditActionCraftSheetSaved, b.Document.PageID)
	if ok, _ := g.Savable(ctx, b.Document, tool); ok {
		t.Error("offered although a file replaced the workbook")
	}
	uploaded, err := (&oneCellEngine{value: "1"}).Run(t.Context(), blank, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, g, b, ctx = editScenario(t, uploaded, &oneCellEngine{})
	if ok, _ := g.Savable(ctx, b.Document, tool); ok {
		t.Error("offered for an uploaded workbook")
	}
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
// and the single tools it replaces point to it. Another workbook keeps them.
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
			if first := len(found.Tools) != 0 && found.Tools[0].Name == gridCraftEditTool; first != c.made {
				t.Errorf("%s: %q finds %+v", name, query, found.Tools)
			}
		}
		catalog, err := svc.Catalog(ctx, sheet, b)
		if err != nil {
			t.Fatal(err)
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
		// A workbook it could not change gets the single tools its answer names.
		offered := func() bool {
			c, err := svc.Catalog(ctx, sheet, b)
			if err != nil {
				t.Fatal(err)
			}
			_, ok := c.Find("insert_chart")
			return ok
		}
		for _, failed := range []error{sheetproof.ErrTooLarge, sheetedit.ErrResults, sheetproof.Differences{{}}} {
			g.m.editCannot(b.WorkspaceID, b.Document.PageID, failed)
			if !offered() {
				t.Errorf("after %v: insert_chart is withheld", failed)
			}
			g.m.editCannot(b.WorkspaceID, b.Document.PageID, nil)
			if offered() {
				t.Error("insert_chart is offered again although edit_workbook works")
			}
		}
		g.m.editCannot(b.WorkspaceID, b.Document.PageID, &sheetedit.Problem{})
		if offered() {
			t.Error("a wrong parameter gave the single tools back")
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
