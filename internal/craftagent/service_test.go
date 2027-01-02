package craftagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
)

// textAdapter is a toy "application" over plain text, using the gridcraft
// policy names only as a vehicle: set_cell appends params.input.
type textAdapter struct {
	engine  []craftagent.EngineTool
	savable bool
	lose    bool
	verify  error
	// busy answers engine_busy while it is above zero, counting down.
	busy *int
}

// Start names tools of the policy; a batch tool may come later.
func TestStartToolsAreInTheirPolicies(t *testing.T) {
	for app, want := range craftagent.StartTools() {
		policy := craftagent.MustPolicy(app)
		if tool, ok := policy.Tool(want[0]); !ok || tool.Access != craftagent.AccessRead {
			t.Errorf("%s: %s is not a read of its policy", app, want[0])
		}
		known := 0
		for _, name := range want[1:] {
			if tool, ok := policy.Tool(name); ok && tool.Access == craftagent.AccessWrite {
				known++
			}
		}
		if known == 0 {
			t.Errorf("%s: none of %v can fill a new document", app, want[1:])
		}
	}
}

// A new document's start holds the document, the names of its tools and the
// schemas that fill it, and leaves out what would not fit.
func TestStartIsBounded(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	start, err := svc.Start(t.Context(), textAdapter{engine: engineAll(), savable: true}, binding(true))
	if err != nil || start.Read != "inspect_workbook" || !strings.Contains(string(start.Document), `"text":"a"`) {
		t.Fatalf("%+v %v", start, err)
	}
	if len(start.Schemas) != 2 || start.Schemas["write_range"].InputSchema == nil || start.Schemas["insert_chart"].InputSchema == nil || !slices.Contains(start.Tools, "set_cell") {
		t.Fatalf("schemas %v tools %v", start.Schemas, start.Tools)
	}
	engine := engineAll()
	for i := range engine {
		if engine[i].Name == "write_range" {
			engine[i].InputSchema = json.RawMessage(`{"type":"object","description":"` + strings.Repeat("x", craftagent.MaxStartBytes) + `"}`)
		}
	}
	start, err = svc.Start(t.Context(), textAdapter{engine: engine, savable: true}, binding(true))
	raw, _ := json.Marshal(start)
	if err != nil || len(raw) > craftagent.MaxStartBytes || len(start.Schemas) != 1 || !slices.Contains(start.Tools, "write_range") {
		t.Fatalf("%d bytes, %v", len(raw), err)
	}
}

func (textAdapter) App() string { return "gridcraft" }
func (textAdapter) Handoff(craftagent.Document) craftagent.HandoffMode {
	return craftagent.HandoffAdopt
}
func (a textAdapter) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	return a.engine, nil
}
func (a textAdapter) Savable(context.Context, craftagent.Document, craftagent.PolicyTool) (bool, string) {
	return a.savable, "test"
}
func (textAdapter) Read(_ context.Context, doc craftagent.Document, call craftagent.Call, current []byte) (json.RawMessage, error) {
	out, _ := json.Marshal(map[string]any{"text": string(current), "version": doc.Head})
	return out, nil
}
func (a textAdapter) Write(_ context.Context, _ craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	var p struct {
		Input string `json:"input"`
	}
	if json.Unmarshal(call.Params, &p) != nil || p.Input == "" {
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonInvalid, nil)
	}
	if a.busy != nil && *a.busy > 0 {
		*a.busy--
		return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonBusy, nil)
	}
	c := craftagent.Candidate{Bytes: append(append([]byte{}, base...), p.Input...), Changes: []craftagent.Change{{Kind: "text", Count: len(p.Input)}}}
	if a.lose {
		c.Losses = []craftagent.Loss{{Part: "customXml/item1.xml"}}
	}
	return c, nil
}
func (a textAdapter) Verify(context.Context, craftagent.Document, craftagent.Tool, craftagent.Call, []byte, []byte) error {
	return a.verify
}

func engineAll() []craftagent.EngineTool {
	var out []craftagent.EngineTool
	for _, n := range []string{"read_range", "get_cell", "inspect_workbook", "list_commands", "list_functions", "evaluate_formula", "write_range", "set_cell", "clear_range", "insert_chart"} {
		out = append(out, craftagent.EngineTool{Name: n, Description: "Tool " + n + ". More text.", InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	return out
}

func binding(write bool) craftagent.Binding {
	return craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "a", CrewID: "c", RunID: "r", ChatID: "ch", MessageID: "m", Source: craftagent.SourceAttached, Write: write,
		Document: craftagent.Document{WorkspaceID: "ws", PageID: "p1", App: "gridcraft", Format: "xlsx", Head: 1}}
}

func TestPoliciesLoadForEveryApp(t *testing.T) {
	apps := craftagent.PolicyApps()
	for _, want := range []string{"cadcraft", "deckcraft", "figcraft", "gridcraft", "pdfcraft", "wordcraft"} {
		if !slices.Contains(apps, want) {
			t.Fatalf("no policy for %s: %v", want, apps)
		}
	}
	p := craftagent.MustPolicy("gridcraft")
	if got := p.Names(craftagent.AccessWrite, false); !slices.Equal(got[:4], []string{"write_range", "set_cell", "clear_range", "replace_in_range"}) {
		t.Fatalf("gridcraft writes %v", got)
	}
}

func TestParsePolicyRejectsUnsafeDeclarations(t *testing.T) {
	for name, raw := range map[string]string{
		"unknown field": `{"app":"x","flag":"craft_agent_tools_x","handoff":"replay","tools":[],"extra":1}`,
		"wrong flag":    `{"app":"x","flag":"x","handoff":"replay","tools":[]}`,
		"write no fmt":  `{"app":"x","flag":"craft_agent_tools_x","handoff":"replay","tools":[{"name":"w","access":"write","class":"content"}]}`,
		"read class":    `{"app":"x","flag":"craft_agent_tools_x","handoff":"replay","tools":[{"name":"r","access":"read","class":"content"}]}`,
		"dup":           `{"app":"x","flag":"craft_agent_tools_x","handoff":"replay","tools":[{"name":"r","access":"read","class":"read"},{"name":"r","access":"read","class":"read"}]}`,
		"bad handoff":   `{"app":"x","flag":"craft_agent_tools_x","handoff":"merge","tools":[]}`,
	} {
		if _, err := craftagent.ParsePolicy([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCatalogIsPolicyCutToEngineAndSavable(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	ctx := context.Background()
	c, err := svc.Catalog(ctx, textAdapter{engine: engineAll(), savable: true}, binding(true))
	if err != nil {
		t.Fatal(err)
	}
	offered := map[string]bool{}
	for _, tl := range c.Tools {
		offered[tl.Name] = true
	}
	withheld := map[string]string{}
	for _, tl := range c.Withheld {
		withheld[tl.Name] = tl.Withheld
	}
	// insert_chart is declared (variant C2) and offered when the engine lists it and the
	// adapter can save it; format_range stays blocked in the policy and names the tool that does its work.
	if !offered["set_cell"] || !offered["replace_in_range"] || !offered["insert_chart"] || offered["format_range"] || withheld["format_range"] != craftagent.WithheldUse+"edit_workbook" {
		t.Fatalf("offered %v withheld %v", offered, withheld)
	}
	// Read-only binding: no write tool offered.
	c, _ = svc.Catalog(ctx, textAdapter{engine: engineAll(), savable: true}, binding(false))
	for _, tl := range c.Tools {
		if tl.Access == craftagent.AccessWrite {
			t.Fatalf("write tool %s offered to a read-only binding", tl.Name)
		}
	}
	// Not savable: writes withheld.
	c, _ = svc.Catalog(ctx, textAdapter{engine: engineAll(), savable: false}, binding(true))
	if _, ok := c.Find("set_cell"); ok {
		t.Fatal("unsavable write offered")
	}
	// Engine does not report it: withheld.
	c, _ = svc.Catalog(ctx, textAdapter{engine: engineAll()[:1], savable: true}, binding(true))
	if w, ok := c.FindWithheld("get_cell"); !ok || w.Withheld != craftagent.WithheldNotInEngine {
		t.Fatalf("get_cell %+v", w)
	}
}

func TestFlagOffRefusesEverything(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("wordcraft", []byte("a"))
	out := svc.Call(context.Background(), textAdapter{engine: engineAll(), savable: true}, binding(true), craftagent.Call{Tool: "get_cell"})
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonFeatureOff {
		t.Fatalf("%+v", out)
	}
}

func TestSearchIsCompactAndBounded(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	res, err := svc.Tools(context.Background(), textAdapter{engine: engineAll(), savable: true}, binding(true), craftagent.Query{Text: "cell", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 2 || res.Total < 2 || res.Tools[0].Name != "get_cell" || res.Schemas != nil {
		t.Fatalf("%+v", res)
	}
	res, err = svc.Tools(context.Background(), textAdapter{engine: engineAll(), savable: true}, binding(true), craftagent.Query{Tool: "set_cell"})
	if err != nil || res.Schemas["set_cell"] == nil {
		t.Fatalf("%+v %v", res, err)
	}
	_, err = svc.Tools(context.Background(), textAdapter{engine: engineAll(), savable: true}, binding(true), craftagent.Query{Tool: "format_range"})
	if r := craftagent.AsRefusal(err); r == nil || r.Reason != craftagent.ReasonNotSavable {
		t.Fatalf("%v", err)
	}
}

func TestSearchIgnoresAmounts(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	res, err := svc.Tools(context.Background(), textAdapter{engine: engineAll(), savable: true}, binding(true), craftagent.Query{Text: "cell 20 200"})
	if err != nil || res.Note != "" || len(res.Tools) == 0 || res.Tools[0].Name != "get_cell" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestWritePipeline(t *testing.T) {
	ctx := context.Background()
	a := textAdapter{engine: engineAll(), savable: true}
	svc, st, le, no, au := craftagenttest.Service("gridcraft", []byte("a"))
	b := binding(true)

	read := svc.Call(ctx, a, b, craftagent.Call{Tool: "get_cell", Params: json.RawMessage(`{"cell":"A1"}`)})
	if read.Status != craftagent.StatusRead || len(au.Records) != 1 || string(read.Result) != `{"text":"a","version":1}` {
		t.Fatalf("read %+v", read)
	}
	if out := svc.Call(ctx, a, binding(false), craftagent.Call{Tool: "set_cell", BaseVersion: 1, RequestID: "x"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConsent {
		t.Fatalf("no consent %+v", out)
	}
	if out := svc.Call(ctx, a, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`)}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
		t.Fatalf("missing base %+v", out)
	}
	call := craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "req-1"}
	out := svc.Call(ctx, a, b, call)
	if out.Status != craftagent.StatusSaved || out.Version != 2 || string(st.Versions[1]) != "ab" || out.Editor == nil || out.Editor.Mode != craftagent.HandoffAdopt || len(no.Events) != 1 || le.Held != 0 {
		t.Fatalf("save %+v", out)
	}
	// Same request id: replayed, nothing applied twice.
	again := svc.Call(ctx, a, b, call)
	if !again.Replayed || again.Version != 2 || len(st.Versions) != 2 {
		t.Fatalf("replay %+v", again)
	}
	// Same id, other params: conflict.
	other := call
	other.Params = json.RawMessage(`{"input":"c"}`)
	if out := svc.Call(ctx, a, b, other); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonRequestReused {
		t.Fatalf("reuse %+v", out)
	}
	// Old base: version_moved.
	if out := svc.Call(ctx, a, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"c"}`), BaseVersion: 1, RequestID: "req-2"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonVersionMoved || out.Refusal.Retry != craftagent.RetryAfterRead {
		t.Fatalf("moved %+v", out)
	}
	// Human holds the lease.
	le.HumanHolds = true
	if out := svc.Call(ctx, a, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"c"}`), BaseVersion: 2, RequestID: "req-3"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonHolderHuman {
		t.Fatalf("holder %+v", out)
	}
	le.HumanHolds = false
	// Engine-reported loss and host verification both refuse.
	if out := svc.Call(ctx, textAdapter{engine: engineAll(), savable: true, lose: true}, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"c"}`), BaseVersion: 2, RequestID: "req-4"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity {
		t.Fatalf("loss %+v", out)
	}
	if out := svc.Call(ctx, textAdapter{engine: engineAll(), savable: true, verify: errors.New("part changed")}, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"c"}`), BaseVersion: 2, RequestID: "req-5"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity {
		t.Fatalf("verify %+v", out)
	}
	if out := svc.Call(ctx, a, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"c"}`), BaseVersion: 2, RequestID: "req-copy", CopyAs: "Copy"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
		t.Fatalf("copy_as where nothing makes copies %+v", out)
	}
	if len(st.Versions) != 2 {
		t.Fatalf("a refused write saved: %d versions", len(st.Versions))
	}
	// Consent stale: the person saved after allowing at v2.
	st.HumanSave([]byte("abH"))
	b.ConsentVersion = 2
	if out := svc.Call(ctx, a, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"c"}`), BaseVersion: 3, RequestID: "req-6"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConsentStale {
		t.Fatalf("consent stale %+v", out)
	}
}

type leaseWatcher struct {
	textAdapter
	leases *craftagenttest.Leases
	held   int
}

func (a *leaseWatcher) Write(ctx context.Context, d craftagent.Document, call craftagent.Call, base []byte) (craftagent.Candidate, error) {
	a.held = a.leases.Held
	return a.textAdapter.Write(ctx, d, call, base)
}

// The lease of a write is short and is not renewed: the engine works before it is taken.
func TestTheEngineWorksBeforeTheLease(t *testing.T) {
	svc, _, le, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	a := &leaseWatcher{textAdapter: textAdapter{engine: engineAll(), savable: true}, leases: le, held: -1}
	out := svc.Call(t.Context(), a, binding(true), craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "r"})
	if out.Status != craftagent.StatusSaved || a.held != 0 || le.Held != 0 {
		t.Fatalf("%+v held %d", out, a.held)
	}
}

type copyAdapter struct{ textAdapter }

func (copyAdapter) WriteCopy(_ context.Context, _ craftagent.Document, _ craftagent.Call, base []byte) (craftagent.Candidate, error) {
	return craftagent.Candidate{Bytes: base, Losses: []craftagent.Loss{{Part: "Slide 1", Reason: "would lose 1 animation"}}}, nil
}

type copyMaker struct {
	cancel context.CancelFunc
	made   int
	answer craftagent.Outcome
}

func (c *copyMaker) CreateCopy(ctx context.Context, _ craftagent.Binding, name, _ string, _ []byte, answer craftagent.Outcome) (craftagent.Copy, error) {
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
		return craftagent.Copy{}, ctx.Err()
	}
	c.made++
	c.answer = answer
	return craftagent.Copy{PageID: "p2", Name: name, Version: 1}, nil
}

// A copy that a cancelled call did not make can be asked for again at once, and the maker gets the answer it
// has to store with the copy.
func TestACancelledCopyGivesItsRequestBack(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	ctx, cancel := context.WithCancel(t.Context())
	maker := &copyMaker{cancel: cancel}
	svc.Copies = maker
	a := copyAdapter{textAdapter{engine: engineAll(), savable: true}}
	call := craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "copy", CopyAs: "Copy"}
	if out := svc.Call(ctx, a, binding(true), call); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonBusy {
		t.Fatalf("cancelled: %+v %+v", out, out.Refusal)
	}
	for range 2 {
		if out := svc.Call(t.Context(), a, binding(true), call); out.Status != craftagent.StatusCopied || out.Copy == nil || out.Copy.PageID != "p2" {
			t.Fatalf("again: %+v %+v", out, out.Refusal)
		}
	}
	if maker.made != 1 || maker.answer.Status != craftagent.StatusCopied || maker.answer.RequestID != "copy" || len(maker.answer.Losses) != 1 {
		t.Fatalf("made %d, answer %+v", maker.made, maker.answer)
	}
}

func TestUndoIsANewVersion(t *testing.T) {
	ctx := context.Background()
	a := textAdapter{engine: engineAll(), savable: true}
	svc, st, _, no, _ := craftagenttest.Service("gridcraft", []byte("a"))
	b := binding(true)
	out := svc.Call(ctx, a, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "w1"})
	if out.Version != 2 {
		t.Fatalf("%+v", out)
	}
	undo := svc.Undo(ctx, a, b, 2, "u1")
	if undo.Status != craftagent.StatusSaved || undo.Version != 3 || string(st.Versions[2]) != "a" || undo.Undo == nil || undo.Undo.RestoresVersion != 1 {
		t.Fatalf("undo %+v", undo)
	}
	if ev := no.Events[len(no.Events)-1]; ev.Undo == nil || ev.Mode != craftagent.HandoffAdopt {
		t.Fatalf("event %+v", ev)
	}
	// Undo of a version the person built on: compare.
	out = svc.Call(ctx, a, b, craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"z"}`), BaseVersion: 3, RequestID: "w2"})
	st.HumanSave([]byte("azH"))
	if u := svc.Undo(ctx, a, b, out.Version, "u2"); u.Refusal == nil || u.Refusal.Reason != craftagent.ReasonCompare {
		t.Fatalf("compare %+v", u)
	}
	// A human version is never undone as an agent change.
	if u := svc.Undo(ctx, a, b, 5, "u3"); u.Refusal == nil || u.Refusal.Reason != craftagent.ReasonNotUndoable {
		t.Fatalf("human %+v", u)
	}
}

func TestEveryReasonHasTextAndRetry(t *testing.T) {
	for _, r := range craftagent.Reasons() {
		ref := craftagent.Refuse(r, nil)
		if ref.Message == "" || ref.Retry == "" || strings.TrimSpace(ref.Hint) == "" {
			t.Errorf("%s: %+v", r, ref)
		}
	}
}

// A write that changes original content asks the person first: nothing runs
// until they confirm; the confirmation covers exactly that call, once.
func TestConfirmationGatesOriginalContentWrites(t *testing.T) {
	defer craftagent.WithConfirmForTest("gridcraft", "set_cell")()
	ctx := context.Background()
	busy := 1
	a := textAdapter{engine: engineAll(), savable: true, busy: &busy}
	svc, st, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	b := binding(true)
	call := craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "req-1"}
	if out := svc.Call(ctx, a, b, call); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonProposal {
		t.Fatalf("no confirmations host %+v", out)
	}
	conf := &craftagenttest.Confirmations{}
	svc.Confirmations = conf
	c, _ := svc.Catalog(ctx, a, b)
	if tool, _ := c.Find("set_cell"); !tool.Confirm {
		t.Fatal("catalog does not say confirm")
	}
	asked := svc.Call(ctx, a, b, call)
	if asked.Status != craftagent.StatusNeedsConfirmation || asked.Confirmation == nil || asked.Confirmation.Summary == "" || len(st.Versions) != 1 {
		t.Fatalf("ask %+v", asked)
	}
	call.ConfirmationID = asked.Confirmation.ID
	if out := svc.Call(ctx, a, b, call); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConfirmPending {
		t.Fatalf("pending %+v", out)
	}
	other := call
	other.Params = json.RawMessage(`{"input":"zzz"}`)
	conf.Answer(call.ConfirmationID, true)
	if out := svc.Call(ctx, a, b, other); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConfirmInvalid {
		t.Fatalf("other params %+v", out)
	}
	if out := svc.Call(ctx, a, b, call); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonBusy {
		t.Fatalf("expected retryable busy: %+v", out)
	}
	wrong := call
	wrong.RequestID = "another-request"
	if out := svc.Call(ctx, a, b, wrong); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConfirmInvalid {
		t.Fatalf("confirmation crossed requests: %+v", out)
	}
	if out := svc.Call(ctx, a, b, call); out.Status != craftagent.StatusSaved || string(st.Versions[1]) != "ab" {
		t.Fatalf("confirmed %+v", out)
	}
	// The response is lost and the agent repeats the exact call: the saved
	// answer replays, nothing runs twice and nobody is asked again (review H1).
	if out := svc.Call(ctx, a, b, call); out.Status != craftagent.StatusSaved || !out.Replayed || len(st.Versions) != 2 {
		t.Fatalf("repeat of a confirmed write %+v (%d versions)", out, len(st.Versions))
	}
	call.RequestID = "req-2"
	call.BaseVersion = 2
	if out := svc.Call(ctx, a, b, call); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConfirmInvalid {
		t.Fatalf("reused confirmation %+v", out)
	}
	call.ConfirmationID = ""
	second := svc.Call(ctx, a, b, call)
	conf.Answer(second.Confirmation.ID, false)
	call.ConfirmationID = second.Confirmation.ID
	if out := svc.Call(ctx, a, b, call); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConfirmDeclined || len(st.Versions) != 2 {
		t.Fatalf("declined %+v", out)
	}
}

// Nobody is asked about a document only the agent has worked on, and its tools
// do not say they will ask. From the person's first version on they do.
func TestOwnDocumentNeedsNoConfirmation(t *testing.T) {
	defer craftagent.WithConfirmForTest("gridcraft", "set_cell")()
	ctx := context.Background()
	a := textAdapter{engine: engineAll(), savable: true}
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	svc.Confirmations = &craftagenttest.Confirmations{Own: 2}
	marked := func() bool {
		t.Helper()
		found, err := svc.Tools(ctx, a, binding(true), craftagent.Query{Tool: "set_cell"})
		if err != nil || len(found.Tools) != 1 {
			t.Fatalf("tools: %+v %v", found, err)
		}
		return found.Tools[0].Confirm
	}
	call := craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`)}
	for base := int64(1); base <= 2; base++ {
		if base == 1 && marked() {
			t.Error("an own document's tool says it asks")
		}
		call.BaseVersion, call.RequestID = base, "own-"+strconv.FormatInt(base, 10)
		if out := svc.Call(ctx, a, binding(true), call); out.Status != craftagent.StatusSaved || out.Version != base+1 {
			t.Fatalf("version %d: %+v", base, out)
		}
	}
	call.BaseVersion, call.RequestID = 3, "asked"
	if out := svc.Call(ctx, a, binding(true), call); out.Status != craftagent.StatusNeedsConfirmation {
		t.Fatalf("after the person's version: %+v", out)
	}
	svc.Confirmations = &craftagenttest.Confirmations{}
	if !marked() {
		t.Error("a tool that asks does not say so")
	}
}

// engine_busy and in_flight say "same request_id": the repeat runs, it does
// not replay the refusal (review M2).
func TestSameRequestRefusalIsNotFinal(t *testing.T) {
	ctx := context.Background()
	busy := 1
	a := textAdapter{engine: engineAll(), savable: true, busy: &busy}
	svc, st, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	call := craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "req-busy"}
	if out := svc.Call(ctx, a, binding(true), call); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonBusy {
		t.Fatalf("busy %+v", out)
	}
	if out := svc.Call(ctx, a, binding(true), call); out.Status != craftagent.StatusSaved || out.Replayed || len(st.Versions) != 2 {
		t.Fatalf("repeat after busy %+v", out)
	}
}

// The person's editor saves while it hands the lease over: the agent never
// writes on bytes read before the lease, and may use the request_id again
// after reading the new head (review M1).
func TestHandOverSaveIsVersionMovedAndNotFinal(t *testing.T) {
	ctx := context.Background()
	a := textAdapter{engine: engineAll(), savable: true}
	svc, st, leases, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	once := false
	leases.OnAcquire = func() {
		if !once {
			once = true
			st.HumanSave([]byte("a-person"))
		}
	}
	call := craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "req-hand"}
	out := svc.Call(ctx, a, binding(true), call)
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonVersionMoved || len(st.Versions) != 2 {
		t.Fatalf("hand-over save %+v", out)
	}
	call.BaseVersion = 2
	if out := svc.Call(ctx, a, binding(true), call); out.Status != craftagent.StatusSaved || string(st.Versions[2]) != "a-personb" {
		t.Fatalf("after reading again %+v", out)
	}
}

// A late answer never replaces a saved one (review M3).
func TestMemoryLedgerKeepsTheSavedAnswer(t *testing.T) {
	ctx := context.Background()
	var l craftagent.MemoryLedger
	b := binding(true)
	if _, err := l.Claim(ctx, b, "r", "h"); err != nil {
		t.Fatal(err)
	}
	_ = l.Finish(ctx, b, "r", craftagent.Outcome{Status: craftagent.StatusSaved, Version: 2})
	_ = l.Finish(ctx, b, "r", craftagent.Outcome{Status: craftagent.StatusRefused, Refusal: craftagent.Refuse(craftagent.ReasonVersionMoved, nil)})
	if out, _ := l.Claim(ctx, b, "r", "h"); out == nil || out.Status != craftagent.StatusSaved {
		t.Fatalf("replay %+v", out)
	}
}

type uncertainHead struct{ craftagent.Store }

func (uncertainHead) Head(context.Context, craftagent.Binding) (int64, []byte, error) {
	return 0, nil, craftagent.Refuse(craftagent.ReasonUncertain, nil)
}

func TestDocumentWarningsGoWithEveryAnswer(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	a, b := textAdapter{engine: engineAll(), savable: true}, binding(true)
	b.Warnings = []string{"totals may be wrong"}
	for _, call := range []craftagent.Call{{Tool: "get_cell"}, {Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "req-1"}} {
		if out := svc.Call(context.Background(), a, b, call); out.Refusal != nil || len(out.Warnings) != 1 || out.Warnings[0] != b.Warnings[0] {
			t.Fatalf("%s: %+v", call.Tool, out)
		}
	}
}

// A read changes nothing, so it never answers outcome_uncertain: an
// uncertain store answer is an engine error (QA D11).
func TestReadIsNeverUncertain(t *testing.T) {
	svc, st, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	svc.Store = uncertainHead{st}
	a := textAdapter{engine: engineAll(), savable: true}
	out := svc.Call(context.Background(), a, binding(true), craftagent.Call{Tool: "get_cell", RequestID: "read-1"})
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonEngine {
		t.Fatalf("read on an uncertain store: %+v", out.Refusal)
	}
}

// A search with no hit (CadCraft QA: "posuň dveře") lists every tool, reads
// first, with a note instead of an empty list.
func TestSearchWithoutHitsListsAllToolsWithANote(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	a := textAdapter{engine: engineAll(), savable: true}
	res, err := svc.Tools(context.Background(), a, binding(true), craftagent.Query{Text: "posuň dveře"})
	if err != nil || res.Total == 0 || len(res.Tools) == 0 || res.Note != craftagent.NoHitsNote || res.Tools[0].Access != craftagent.AccessRead {
		t.Fatalf("%+v %v", res, err)
	}
	res, _ = svc.Tools(context.Background(), a, binding(true), craftagent.Query{Text: "cell"})
	if res.Note != "" {
		t.Fatalf("a search with hits has a note: %+v", res)
	}
}

type uncertainEngineTools struct{ textAdapter }

func (uncertainEngineTools) EngineTools(context.Context, craftagent.Document) ([]craftagent.EngineTool, error) {
	return nil, craftagent.Refuse(craftagent.ReasonUncertain, nil)
}

// Listing tools changes nothing, so it never answers outcome_uncertain.
func TestToolsAreNeverUncertain(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	_, err := svc.Tools(context.Background(), uncertainEngineTools{textAdapter{engine: engineAll(), savable: true}}, binding(true), craftagent.Query{Text: "cell"})
	if r := craftagent.AsRefusal(err); r == nil || r.Reason != craftagent.ReasonEngine {
		t.Fatalf("%v", err)
	}
}

// Words that only reads match (CadCraft QA D15: a door move found reads
// only): a session that may write also gets the writes any word names; a
// read-only session does not.
func TestSearchOfOnlyReadsAddsMatchingWrites(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	a := textAdapter{engine: engineAll(), savable: true}
	res, err := svc.Tools(context.Background(), a, binding(true), craftagent.Query{Text: "get cell"})
	if err != nil || len(res.Tools) < 2 || res.Tools[0].Name != "get_cell" || res.Note != craftagent.WritesAddedNote {
		t.Fatalf("%+v %v", res, err)
	}
	if !slices.ContainsFunc(res.Tools, func(c craftagent.Compact) bool { return c.Name == "set_cell" }) {
		t.Fatalf("set_cell not offered: %+v", res.Tools)
	}
	res, _ = svc.Tools(context.Background(), a, binding(false), craftagent.Query{Text: "get cell"})
	if res.Note != "" || len(res.Tools) != 1 {
		t.Fatalf("read-only session got writes: %+v", res)
	}
}

func TestCraftToolPages(t *testing.T) {
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	a := textAdapter{engine: engineAll(), savable: true}
	for _, query := range []string{"", "posuň dveře", "get cell"} {
		for _, write := range []bool{false, true} {
			q := craftagent.Query{Text: query, Limit: 50, Withheld: true}
			all, err := svc.Tools(context.Background(), a, binding(write), q)
			if err != nil || all.NextOffset != 0 || len(all.Tools) != all.Total || all.Total == 0 || all.Withheld[craftagent.WithheldBlocked]+all.Withheld[craftagent.WithheldUse+"edit_workbook"] == 0 {
				t.Fatalf("all: %+v %v", all, err)
			}
			q.Limit = 1
			for i, want := range all.Tools {
				r, err := svc.Tools(context.Background(), a, binding(write), q)
				if err != nil || r.Total != len(all.Tools) || len(r.Tools) != 1 || r.Tools[0] != want || r.Note != all.Note || (!write && want.Access != craftagent.AccessRead) {
					t.Fatalf("page %d: %+v %v", i, r, err)
				}
				next := (i + 1) % all.Total
				if r.NextOffset != next {
					t.Fatalf("next %d want %d", r.NextOffset, next)
				}
				q.Offset = r.NextOffset
			}
			q.Offset = int(^uint(0) >> 1)
			end, err := svc.Tools(context.Background(), a, binding(write), q)
			if err != nil || len(end.Tools) != 0 || end.NextOffset != 0 {
				t.Fatalf("past end: %+v %v", end, err)
			}
		}
	}
	for _, q := range []craftagent.Query{{Offset: -1}, {Offset: 1, Tool: "get_cell"}} {
		if _, err := svc.Tools(context.Background(), a, binding(true), q); err == nil {
			t.Fatalf("accepted %+v", q)
		}
	}
}

// A refusal of the parameters carries the tool's schema; one of the call around
// them, of a tool with a very long schema or for another reason does not.
func TestInvalidParamsCarryTheSchema(t *testing.T) {
	engine := engineAll()
	for i := range engine {
		if engine[i].Name == "clear_range" {
			engine[i].InputSchema = json.RawMessage(`{"type":"object","description":"` + strings.Repeat("x", craftagent.MaxRefusalSchemaBytes) + `"}`)
		}
	}
	a := textAdapter{engine: engine, savable: true}
	svc, _, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
	for _, tc := range []struct {
		name   string
		call   craftagent.Call
		reason string
		schema string
	}{
		{"wrong parameters", craftagent.Call{Tool: "set_cell", BaseVersion: 1, RequestID: "a"}, craftagent.ReasonInvalid, `{"type":"object"}`},
		{"no request_id", craftagent.Call{Tool: "set_cell", BaseVersion: 1}, craftagent.ReasonInvalid, ""},
		{"long schema", craftagent.Call{Tool: "clear_range", BaseVersion: 1, RequestID: "b"}, craftagent.ReasonInvalid, ""},
		{"old version", craftagent.Call{Tool: "set_cell", BaseVersion: 7, RequestID: "c"}, craftagent.ReasonVersionMoved, ""},
	} {
		out := svc.Call(t.Context(), a, binding(true), tc.call)
		if out.Refusal == nil || out.Refusal.Reason != tc.reason || string(out.Refusal.InputSchema) != tc.schema {
			t.Errorf("%s: %+v", tc.name, out.Refusal)
			continue
		}
		if tc.schema != "" && !strings.Contains(out.Refusal.Hint, "new request_id") || tc.schema == "" && strings.Contains(out.Refusal.Hint, "given here") {
			t.Errorf("%s: hint %q", tc.name, out.Refusal.Hint)
		}
	}
}

// refusing answers every change with one error of the adapter.
type refusing struct {
	textAdapter
	err error
}

func (a refusing) Write(context.Context, craftagent.Document, craftagent.Call, []byte) (craftagent.Candidate, error) {
	return craftagent.Candidate{}, a.err
}

// What an adapter writes for the agent reaches it; the cause of a failure it did not explain stays inside.
func TestAnAdaptersOwnAdviceReachesTheAgent(t *testing.T) {
	own := func(reason string) error {
		r := craftagent.Refuse(reason, map[string]string{"error": "/tmp/x: failed"})
		r.Message, r.Hint = "What happened.", "What to do."
		return r
	}
	for name, tc := range map[string]struct {
		err     error
		message string
		hint    string
		detail  bool
	}{
		"parameters":          {own(craftagent.ReasonInvalid), "What happened.", "What to do.", true},
		"engine":              {own(craftagent.ReasonEngine), "What happened.", "What to do.", false},
		"engine, unexplained": {craftagent.Refuse(craftagent.ReasonEngine, "/tmp/x: failed"), craftagent.Refuse(craftagent.ReasonEngine, nil).Message, craftagent.Refuse(craftagent.ReasonEngine, nil).Hint, false},
		"any other error":     {errors.New("/tmp/x: failed"), craftagent.Refuse(craftagent.ReasonEngine, nil).Message, craftagent.Refuse(craftagent.ReasonEngine, nil).Hint, false},
	} {
		t.Run(name, func(t *testing.T) {
			svc, st, _, _, _ := craftagenttest.Service("gridcraft", []byte("a"))
			out := svc.Call(t.Context(), refusing{textAdapter{engine: engineAll(), savable: true}, tc.err}, binding(true),
				craftagent.Call{Tool: "set_cell", Params: json.RawMessage(`{"input":"b"}`), BaseVersion: 1, RequestID: "r"})
			r := out.Refusal
			if r == nil || r.Message != tc.message || r.Hint != tc.hint || (r.Detail != nil) != tc.detail || len(st.Versions) != 1 {
				t.Fatalf("%+v", r)
			}
		})
	}
}
