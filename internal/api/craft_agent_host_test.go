package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
)

type craftAgentStubWord struct{}

func (craftAgentStubWord) App() string { return "wordcraft" }
func (craftAgentStubWord) Handoff(craftagent.Document) craftagent.HandoffMode {
	return craftagent.HandoffLease
}
func (craftAgentStubWord) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	return nil, nil
}
func (craftAgentStubWord) Savable(context.Context, craftagent.Document, craftagent.PolicyTool) (bool, string) {
	return true, ""
}
func (craftAgentStubWord) Read(context.Context, craftagent.Document, craftagent.Call, []byte) (json.RawMessage, error) {
	return nil, nil
}
func (craftAgentStubWord) Write(context.Context, craftagent.Document, craftagent.Call, []byte) (craftagent.Candidate, error) {
	return craftagent.Candidate{}, nil
}
func (craftAgentStubWord) Verify(context.Context, craftagent.Document, craftagent.Tool, craftagent.Call, []byte, []byte) error {
	return nil
}

// A Word document attached to the run's message binds only when the Word
// adapter is registered and craft_agent_tools_wordcraft is on; a Sheet binds
// as before; the craft_sheet path keeps refusing a non-Sheet entry.
func TestChatRunBindsAnotherAppOnlyWithAdapterAndFlag(t *testing.T) {
	r := newChatRunSheetRig(t, true, "word-own")
	if _, err := r.attach(t); err == nil {
		t.Fatal("a Word document bound without an adapter")
	}

	r = newChatRunSheetRig(t, true, "word-own")
	reg := &craftagent.Registry{}
	if err := reg.Register(craftAgentStubWord{}); err != nil {
		t.Fatal(err)
	}
	r.m.config.CraftAgents = reg
	mustExec(t, r.f.rig.db, `UPDATE feature_flags SET enabled=0 WHERE key='craft_agent_tools_wordcraft'`)
	if _, err := r.attach(t); err == nil {
		t.Fatal("a Word document bound with its flag off")
	}

	r = newChatRunSheetRig(t, true, "word-own")
	r.m.config.CraftAgents = reg
	mustExec(t, r.f.rig.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('ffo_cat_word','ff_craft_agent_tools_wordcraft',?,1)`, r.a.WorkspaceID)
	e, err := r.attach(t)
	if err != nil {
		t.Fatalf("Word with adapter and flag refused: %v", err)
	}
	if e.grant.Application != "wordcraft" || e.grant.Scope.ArtifactID != "word-own" {
		t.Fatalf("bound %+v", e.grant.Scope)
	}

	s := newChatRunSheetRig(t, true, "sheet-own")
	if e, err := s.attach(t); err != nil || e.grant.Application != "gridcraft" {
		t.Fatalf("Sheet binding changed: %v", err)
	}
}

func TestCraftAgentHostHelpers(t *testing.T) {
	for app, want := range map[string]string{"wordcraft": "docx", "cadcraft": "dxf", "pdfcraft": "pdf", "figcraft": "figcraft"} {
		if got := craftAgentFormat(app, "Plan.DXF"); app == "cadcraft" && got != want {
			t.Errorf("%s: %s", app, got)
		} else if app != "cadcraft" && craftAgentFormat(app, "x") != want {
			t.Errorf("%s: %s", app, craftAgentFormat(app, "x"))
		}
	}
	if r := craftagent.AsRefusal(craftAgentStoreRefusal(context.DeadlineExceeded)); r.Reason != craftagent.ReasonUncertain {
		t.Fatalf("%+v", r)
	}
}

// craftAgentReadingWord reads the bytes of the head the host hands it.
type craftAgentReadingWord struct{ craftAgentStubWord }

func (craftAgentReadingWord) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	return []craftagent.EngineTool{{Name: "document.inspect"}}, nil
}
func (craftAgentReadingWord) Read(_ context.Context, _ craftagent.Document, _ craftagent.Call, current []byte) (json.RawMessage, error) {
	return json.Marshal(map[string]string{"body": string(current)})
}

type craftAgentTestEngine struct{}

func (craftAgentTestEngine) Application() string { return "wordcraft" }
func (craftAgentTestEngine) Runtime() string     { return "wasm" }
func (craftAgentTestEngine) SHA256() string      { return strings.Repeat("b", 64) }
func (craftAgentTestEngine) Root(string) string  { return "/work" }
func (craftAgentTestEngine) Run(context.Context, string, []string, io.Writer, io.Writer) error {
	return nil
}

// QA D11: a read of a Word document bound through the agent-tools request
// (bearer, bindCraftAgent, EngineScoped engine from the installed profile)
// returns the document. The host's store read runs under the bound run's
// context; with the bare request context it was refused by the native
// authority and every read answered outcome_uncertain. A read never answers
// outcome_uncertain.
func TestCraftAgentToolsReadsTheBoundWordDocument(t *testing.T) {
	r := newChatRunSheetRig(t, true, "word-own")
	reg := &craftagent.Registry{}
	if err := reg.Register(craftAgentReadingWord{}); err != nil {
		t.Fatal(err)
	}
	r.m.config.CraftAgents = reg
	db := r.f.rig.db
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{ChainKey: []byte("synthetic-artifact-refs-chain"), FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	r.m.human.pages.journal = writer
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('ffo_read_word','ff_craft_agent_tools_wordcraft',?,1)`, r.a.WorkspaceID)
	r.m.documents.mu.Lock()
	r.m.documents.applications["wordcraft"] = craftNativeApplication{Store: mooring.NativeStoreConfig{
		Application: "wordcraft", EngineRevision: strings.Repeat("a", 40), EngineSHA256: strings.Repeat("b", 64), EditorBundle: strings.Repeat("c", 64),
		Validate: func(context.Context, []byte) error { return nil },
	}}
	if r.m.documents.profiles == nil {
		r.m.documents.profiles = map[string]CraftNativeDocumentProfile{}
	}
	r.m.documents.profiles["wordcraft"] = CraftNativeDocumentProfile{Application: "wordcraft", Engine: craftAgentTestEngine{}}
	r.m.documents.mu.Unlock()
	versions := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: "wordcraft"})
	if _, err := versions.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: r.a.WorkspaceID, PageID: "word-own"}, artifacts.VersionRequest{EntryPoint: "document.json", Files: map[string]artifacts.VersionFile{"document.json": {MediaType: "application/json", Content: []byte(`{"v":1}`)}}}, func(context.Context, *sql.Tx) (string, error) { return "user:" + r.a.HumanUserID, nil }); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/craft-native/agent-tools", nil).WithContext(r.ctx())
	req.Header.Set("Authorization", "Bearer bearer")
	svc, bound, adapter, ctx, refusal := r.m.bindCraftAgent(req, r.a, "")
	if refusal != nil {
		t.Fatalf("bind: %+v", refusal)
	}
	if bound.Document.App != "wordcraft" || bound.Document.Head != 1 {
		t.Fatalf("bound %+v", bound.Document)
	}
	if res, err := svc.Tools(ctx, adapter, bound, craftagent.Query{Text: "read"}); err != nil || res.Total == 0 {
		t.Fatalf("catalog through the bound run: %+v %v", res, err)
	}
	out := svc.Call(ctx, adapter, bound, craftagent.Call{Tool: "read_document"})
	if out.Refusal != nil || out.Status != craftagent.StatusRead || !strings.Contains(string(out.Result), `{\"v\":1}`) {
		t.Fatalf("read through the bound run: %+v %s", out.Refusal, out.Result)
	}
	// The bare request context is not the run: still never uncertain.
	out = svc.Call(req.Context(), adapter, bound, craftagent.Call{Tool: "read_document", RequestID: "r-1"})
	if out.Refusal == nil || out.Refusal.Reason == craftagent.ReasonUncertain {
		t.Fatalf("read without the run's context: %+v", out.Refusal)
	}
}
