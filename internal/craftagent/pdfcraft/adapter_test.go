package pdfcraft_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft/pdfcrafttest"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

func fixture(t *testing.T, name string) []byte { return pdfcrafttest.Fixture(t, name) }

// scripted stands in for the engine: it lists tools, records the step script
// it was given and answers with canned step results and output bytes.
type scripted struct {
	tools   string
	results map[string]string // tool → its first result value
	fail    map[string]string // tool → its step error
	out     []byte            // document.pdf after the run (nil: unchanged)
	steps   []map[string]any
	args    []string
	// answer is the result of one step, in place of results.
	answer func(tool string, args map[string]any) string
}

func (s *scripted) Application() string { return "pdfcraft" }
func (s *scripted) Runtime() string     { return craftengine.RuntimeWASM }
func (s *scripted) SHA256() string      { return strings.Repeat("a", 64) }
func (s *scripted) Root(string) string  { return craftengine.GuestRoot }
func (s *scripted) Run(_ context.Context, dir string, args []string, stdout, _ io.Writer) error {
	s.args = args
	if args[0] == "tools" {
		_, err := io.WriteString(stdout, s.tools)
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "steps.json"))
	if err != nil {
		return err
	}
	s.steps = nil
	if err := json.Unmarshal(raw, &s.steps); err != nil {
		return err
	}
	type rs struct {
		Step   int               `json:"step"`
		Tool   string            `json:"tool"`
		Status string            `json:"status"`
		Error  string            `json:"error,omitempty"`
		Result []json.RawMessage `json:"result,omitempty"`
	}
	report := struct {
		OK    bool `json:"ok"`
		Steps []rs `json:"steps"`
	}{OK: true}
	failed := false
	for i, st := range s.steps {
		tool := st["tool"].(string)
		r := rs{Step: i + 1, Tool: tool, Status: "ok"}
		switch {
		case failed:
			r.Status = "skipped"
		case s.fail[tool] != "":
			r.Status, r.Error, failed, report.OK = "error", s.fail[tool], true, false
		default:
			res := s.results[tool]
			if s.answer != nil {
				args, _ := st["args"].(map[string]any)
				if own := s.answer(tool, args); own != "" {
					res = own
				}
			}
			if res == "" {
				res = `{"doc":1,"path":"/work/document.pdf"}`
			}
			r.Result = []json.RawMessage{json.RawMessage(res)}
		}
		report.Steps = append(report.Steps, r)
	}
	if s.out != nil && !failed {
		if err := os.WriteFile(filepath.Join(dir, "document.pdf"), s.out, 0o600); err != nil {
			return err
		}
	}
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		return err
	}
	if failed {
		return craftengine.ErrFailed
	}
	return nil
}

// engineTools is a cut of `pdfcraft-cli tools` with the engine's own read-only flags.
func engineTools(extra ...string) string {
	type t struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
		ReadOnly    bool            `json:"read_only"`
	}
	var out []t
	for _, n := range []string{"doc_info", "text_find", "text_extract", "form_fields", "comment_list", "sign_list"} {
		out = append(out, t{n, "Read " + n + ".", json.RawMessage(`{"type":"object"}`), true})
	}
	for _, n := range append([]string{"comment_add", "comment_reply", "form_fill", "page_rotate", "page_insert_blank", "page_move", "page_duplicate", "redact_mark", "comment_edit", "comment_delete", "page_delete", "text_replace", "text_edit", "redact_apply", "js_run"}, extra...) {
		out = append(out, t{n, "Change " + n + ".", json.RawMessage(`{"type":"object"}`), false})
	}
	raw, _ := json.Marshal(out)
	return string(raw)
}

func pdfBinding(write bool, head int64) craftagent.Binding { return pdfcrafttest.Binding(write, head) }

func adapterOver(e craftengine.Engine, st *craftagenttest.Store) *pdfcraft.Adapter {
	return pdfcrafttest.Adapter(e, st)
}

func TestPolicyIsTheCatalogCutToTheEngine(t *testing.T) {
	base := fixture(t, "invoice.pdf")
	svc, st, _, _, _ := craftagenttest.Service("pdfcraft", base)
	e := &scripted{tools: engineTools()}
	a := adapterOver(e, st)
	c, err := svc.Catalog(context.Background(), a, pdfBinding(true, 1))
	if err != nil {
		t.Fatal(err)
	}
	var offered []string
	for _, tool := range c.Tools {
		offered = append(offered, tool.Name)
	}
	want := []string{"doc_info", "text_find", "text_extract", "form_fields", "comment_list", "sign_list", "comment_add", "comment_reply", "form_fill", "page_rotate", "page_insert_blank", "page_move", "page_duplicate", "redact_mark", "comment_edit", "comment_delete", "page_delete", "text_replace", "text_edit", "redact_apply"}
	if !slices.Equal(offered, want) {
		t.Fatalf("offered %v, want %v", offered, want)
	}
	if c.Handoff != craftagent.HandoffLease {
		t.Fatalf("handoff %s", c.Handoff)
	}
	// Changes of original content are offered, but each one waits for the
	// person's confirmation; the agent sees that before it calls.
	for _, tool := range c.Tools {
		want := slices.Contains([]string{"comment_edit", "comment_delete", "page_delete", "text_replace", "text_edit", "redact_apply"}, tool.Name)
		if tool.Confirm != want {
			t.Errorf("%s confirm %v, want %v", tool.Name, tool.Confirm, want)
		}
	}
	withheld := map[string]string{}
	for _, tool := range c.Withheld {
		withheld[tool.Name] = tool.Withheld
	}
	// Signing needs the person's own digital ID: never offered, not even with confirmation.
	if withheld["sign_document"] != craftagent.WithheldBlocked {
		t.Errorf("sign_document withheld as %q, want blocked", withheld["sign_document"])
	}
	// js_run is in the engine but not in the policy: never offered, never listed.
	if _, ok := c.Find("js_run"); ok {
		t.Fatal("js_run offered")
	}
	// Reading only: every write is withheld for want of consent.
	c, _ = svc.Catalog(context.Background(), a, pdfBinding(false, 1))
	for _, tool := range c.Tools {
		if tool.Access != craftagent.AccessRead {
			t.Fatalf("write %s offered without consent", tool.Name)
		}
	}
}

func TestEngineReadOnlyFlagMustAgreeWithThePolicy(t *testing.T) {
	// An engine that reports form_fill as read-only (or text_find as a write)
	// gets neither offered: the catalog withholds it as not in the engine.
	tools := strings.Replace(engineTools(), `"form_fill","description":"Change form_fill.","input_schema":{"type":"object"},"read_only":false`, `"form_fill","description":"x","input_schema":{"type":"object"},"read_only":true`, 1)
	tools = strings.Replace(tools, `"text_find","description":"Read text_find.","input_schema":{"type":"object"},"read_only":true`, `"text_find","description":"x","input_schema":{"type":"object"},"read_only":false`, 1)
	svc, st, _, _, _ := craftagenttest.Service("pdfcraft", fixture(t, "invoice.pdf"))
	c, err := svc.Catalog(context.Background(), adapterOver(&scripted{tools: tools}, st), pdfBinding(true, 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"form_fill", "text_find"} {
		if w, ok := c.FindWithheld(name); !ok || w.Withheld != craftagent.WithheldNotInEngine {
			t.Fatalf("%s: %+v %v", name, w, ok)
		}
	}
}

func TestReadRunsWithScriptsOffAndHidesTheWorkingCopy(t *testing.T) {
	svc, st, _, _, au := craftagenttest.Service("pdfcraft", fixture(t, "invoice.pdf"))
	e := &scripted{tools: engineTools(), results: map[string]string{
		"text_find": `{"count":1,"matches":[{"page":2,"rects":[[50,68,100,80]],"text":"Splatnost"}],"path":"/work/document.pdf","document":{"path":"/work/document.pdf"}}`,
	}}
	out := svc.Call(context.Background(), adapterOver(e, st), pdfBinding(false, 1), craftagent.Call{Tool: "text_find", Params: json.RawMessage(`{"query":"splatnost"}`)})
	if out.Status != craftagent.StatusRead {
		t.Fatalf("%+v %+v", out, out.Refusal)
	}
	if strings.Contains(string(out.Result), "/work") || !strings.Contains(string(out.Result), "Splatnost") {
		t.Fatalf("result %s", out.Result)
	}
	if e.steps[0]["tool"] != "js_enabled" || e.steps[0]["args"].(map[string]any)["enabled"] != false || e.steps[1]["tool"] != "doc_open" {
		t.Fatalf("steps %v", e.steps)
	}
	if got := e.steps[1]["args"].(map[string]any)["path"]; got != "/work/document.pdf" {
		t.Fatalf("opened %v", got)
	}
	if args := strings.Join(e.args, " "); args != "run --script /work/steps.json --root /work --report" {
		t.Fatalf("args %s", args)
	}
	if len(au.Records) != 1 || au.Records[0].Status != craftagent.StatusRead {
		t.Fatalf("audit %+v", au.Records)
	}
}

func TestHighlightIsSavedAsAnIncrementalUpdate(t *testing.T) {
	base, highlighted := fixture(t, "invoice.pdf"), fixture(t, "invoice-highlight.pdf")
	svc, st, le, no, _ := craftagenttest.Service("pdfcraft", base)
	e := &scripted{tools: engineTools(), out: highlighted, results: map[string]string{
		"doc_save":  `{"bytes":3223,"incremental":true,"path":"/work/document.pdf"}`,
		"sign_list": `{"all_valid":true,"count":0,"signatures":[]}`,
	}}
	call := craftagent.Call{Tool: "comment_add", Params: json.RawMessage(`{"page":2,"type":"highlight","find":"Datum splatnosti: 31. 12. 2026","doc":7}`), BaseVersion: 1, RequestID: "r-1"}
	out := svc.Call(context.Background(), adapterOver(e, st), pdfBinding(true, 1), call)
	if out.Status != craftagent.StatusSaved || out.Version != 2 {
		t.Fatalf("%+v %+v", out, out.Refusal)
	}
	if !bytes.Equal(st.Versions[1], highlighted) || le.Held != 0 {
		t.Fatalf("stored %d bytes, lease held %d", len(st.Versions[1]), le.Held)
	}
	if tool := e.steps[3]; tool["tool"] != "comment_add" || tool["args"].(map[string]any)["doc"] != float64(1) {
		t.Fatalf("tool step %v", tool)
	}
	if e.steps[4]["tool"] != "doc_save" || len(e.steps[4]["args"].(map[string]any)) != 1 {
		t.Fatalf("save step %v (saving in place takes only doc)", e.steps[4])
	}
	if len(out.Changes) != 1 || out.Changes[0].Kind != "annotation" || out.Changes[0].Target != "page:2 highlight" {
		t.Fatalf("changes %+v", out.Changes)
	}
	if len(no.Events) != 1 || no.Events[0].Mode != craftagent.HandoffLease || no.Events[0].Version != "2" {
		t.Fatalf("events %+v", no.Events)
	}
	// Undo is a new version with the bytes before the agent's.
	undo := svc.Undo(context.Background(), adapterOver(e, st), pdfBinding(true, 2), 2, "r-2")
	if undo.Status != craftagent.StatusSaved || !bytes.Equal(st.Versions[2], base) {
		t.Fatalf("undo %+v %+v", undo, undo.Refusal)
	}
}

func refusal(t *testing.T, out craftagent.Outcome, reason string) {
	t.Helper()
	if out.Status != craftagent.StatusRefused || out.Refusal == nil || out.Refusal.Reason != reason {
		t.Fatalf("want %s, got %+v %+v", reason, out, out.Refusal)
	}
}

func TestFullRewriteIsNeverSaved(t *testing.T) {
	svc, st, _, _, _ := craftagenttest.Service("pdfcraft", fixture(t, "invoice.pdf"))
	e := &scripted{tools: engineTools(), out: fixture(t, "invoice-page-deleted.pdf"), results: map[string]string{
		"doc_save": `{"incremental":false}`, "sign_list": `{"signatures":[]}`,
	}}
	out := svc.Call(context.Background(), adapterOver(e, st), pdfBinding(true, 1), craftagent.Call{Tool: "page_rotate", Params: json.RawMessage(`{"pages":[2],"degrees":90}`), BaseVersion: 1, RequestID: "r-1"})
	refusal(t, out, craftagent.ReasonLostFidelity)
	if len(st.Versions) != 1 {
		t.Fatal("a rewrite was stored")
	}
	// Even an engine that claims incremental is held to the bytes.
	e.results["doc_save"] = `{"incremental":true}`
	out = svc.Call(context.Background(), adapterOver(e, st), pdfBinding(true, 1), craftagent.Call{Tool: "page_rotate", Params: json.RawMessage(`{"pages":[2],"degrees":90}`), BaseVersion: 1, RequestID: "r-2"})
	refusal(t, out, craftagent.ReasonLostFidelity)
	if d, _ := json.Marshal(out.Refusal.Detail); !strings.Contains(string(d), "original_not_prefix") {
		t.Fatalf("detail %s", d)
	}
}

// A form value replaces the earlier one, so PdfCraft writes an unsigned form
// anew; a signed file must keep its signed bytes.
func TestAFormValueMayRewriteOnlyAnUnsignedFile(t *testing.T) {
	for name, saved := range map[string]bool{"invoice.pdf": true, "signed.pdf": false} {
		svc, st, _, _, _ := craftagenttest.Service("pdfcraft", fixture(t, name))
		e := &scripted{tools: engineTools(), out: fixture(t, "invoice-page-deleted.pdf"), results: map[string]string{
			"doc_save": `{"incremental":false}`, "sign_list": `{"signatures":[]}`, "form_fields": `{"fields":[{"name":"name","type":"text","value":"x"}]}`,
		}}
		out := svc.Call(context.Background(), adapterOver(e, st), pdfBinding(true, 1), craftagent.Call{Tool: "form_fill", Params: json.RawMessage(`{"values":{"name":"x"}}`), BaseVersion: 1, RequestID: "r-1"})
		if (out.Status == craftagent.StatusSaved) != saved || (len(st.Versions) == 2) != saved {
			t.Errorf("%s: %+v %+v", name, out, out.Refusal)
		}
	}
}

func TestFormFillComparesWhatIsStored(t *testing.T) {
	const values = `{"values":{"name":"Tajné jméno","agree":true,"size":"S"}}`
	const sizeS = `"value":"S","on_widgets":[1]`
	fields := func(name, agree, size string) string {
		return `{"fields":[{"name":"name","type":"text","value":` + name + `},{"name":"agree","type":"checkbox","value":` + agree + `},{"name":"size","type":"radio","export_values":["S","M"],` + size + `}]}`
	}
	for name, c := range map[string]struct{ params, fields, reason, contains string }{
		"stored":            {values, fields(`"Tajné jméno"`, "true", sizeS), "", `"filled":3,"fields":["agree","name","size"]`},
		"option kept":       {values, fields(`"Tajné jméno"`, "true", `"value":"M","on_widgets":[2]`), craftagent.ReasonLostFidelity, `"size"`},
		"cut":               {values, fields(`"Tajné"`, "true", sizeS), craftagent.ReasonLostFidelity, `"name"`},
		"not checked":       {values, fields(`"Tajné jméno"`, "false", sizeS), craftagent.ReasonLostFidelity, `"agree"`},
		"no option":         {values, fields(`"Tajné jméno"`, "true", `"value":null,"on_widgets":[]`), craftagent.ReasonLostFidelity, `"size"`},
		"field gone":        {values, `{"fields":[]}`, craftagent.ReasonLostFidelity, `"count":3`},
		"nothing to fill":   {`{"values":{}}`, "", craftagent.ReasonInvalid, "form_fields"},
		"a value too long":  {`{"values":{"name":"` + strings.Repeat("x", 10001) + `"}}`, "", craftagent.ReasonInvalid, "10000"},
		"no values at all":  {`{}`, "", craftagent.ReasonInvalid, "form_fields"},
		"values not a map ": {`{"values":["x"]}`, "", craftagent.ReasonInvalid, "form_fields"},
	} {
		svc, st, _, _, _ := craftagenttest.Service("pdfcraft", fixture(t, "invoice.pdf"))
		e := &scripted{tools: engineTools(), out: fixture(t, "invoice-highlight.pdf"), results: map[string]string{"doc_save": `{"incremental":true}`, "sign_list": `{"signatures":[]}`, "form_fields": c.fields}}
		out := svc.Call(context.Background(), adapterOver(e, st), pdfBinding(true, 1), craftagent.Call{Tool: "form_fill", Params: json.RawMessage(c.params), BaseVersion: 1, RequestID: "r-1"})
		answer, _ := json.Marshal(out)
		if c.reason != "" {
			refusal(t, out, c.reason)
			if len(st.Versions) != 1 {
				t.Errorf("%s: saved", name)
			}
		} else if out.Status != craftagent.StatusSaved {
			t.Errorf("%s: %s", name, answer)
		}
		if !strings.Contains(string(answer), c.contains) || strings.Contains(string(answer), "Tajné") {
			t.Errorf("%s: %s", name, answer)
		}
	}
}

func TestAChangeTheSignatureDoesNotPermitIsRefused(t *testing.T) {
	signed := fixture(t, "signed.pdf")
	svc, st, _, _, _ := craftagenttest.Service("pdfcraft", signed)
	before := `{"signatures":[{"field":"Signature1","signed":true,"status":"unknown","modification":"none"}]}`
	e := &scripted{tools: engineTools(), out: fixture(t, "signed-text-replaced.pdf"), results: map[string]string{"doc_save": `{"incremental":true}`, "sign_list": before}}
	// The scripted engine answers both sign_list steps alike, so give the
	// "after" verdict through a second engine run's results.
	a := adapterOver(&afterSign{scripted: e, after: `{"signatures":[{"field":"Signature1","signed":true,"status":"invalid","modification":"disallowed"}]}`}, st)
	out := svc.Call(context.Background(), a, pdfBinding(true, 1), craftagent.Call{Tool: "form_fill", Params: json.RawMessage(`{"values":{"name":"x"}}`), BaseVersion: 1, RequestID: "r-1"})
	refusal(t, out, craftagent.ReasonLostFidelity)
	if d, _ := json.Marshal(out.Refusal.Detail); !strings.Contains(string(d), "signature:1") {
		t.Fatalf("detail %s", d)
	}
	// A highlight keeps the signature: comments are a permitted change.
	e.out = fixture(t, "signed-highlight.pdf")
	a = adapterOver(&afterSign{scripted: e, after: `{"signatures":[{"field":"Signature1","signed":true,"status":"unknown","modification":"allowed"}]}`}, st)
	out = svc.Call(context.Background(), a, pdfBinding(true, 1), craftagent.Call{Tool: "comment_add", Params: json.RawMessage(`{"page":2,"type":"highlight","find":"Datum"}`), BaseVersion: 1, RequestID: "r-2"})
	if out.Status != craftagent.StatusSaved {
		t.Fatalf("%+v %+v", out, out.Refusal)
	}
}

// afterSign answers the second sign_list (after the save) differently.
type afterSign struct {
	*scripted
	after string
}

func (a *afterSign) Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	var buf bytes.Buffer
	if err := a.scripted.Run(ctx, dir, args, &buf, stderr); err != nil && !errors.Is(err, craftengine.ErrFailed) {
		return err
	}
	if args[0] != "run" {
		_, err := stdout.Write(buf.Bytes())
		return err
	}
	var report map[string]any
	if err := json.Unmarshal(buf.Bytes(), &report); err != nil {
		return err
	}
	steps := report["steps"].([]any)
	last := steps[len(steps)-1].(map[string]any)
	last["result"] = []json.RawMessage{json.RawMessage(a.after)}
	return json.NewEncoder(stdout).Encode(report)
}

func TestCallsNeverNameAFile(t *testing.T) {
	svc, st, _, _, _ := craftagenttest.Service("pdfcraft", fixture(t, "invoice.pdf"))
	e := &scripted{tools: engineTools()}
	a := adapterOver(e, st)
	for i, params := range []string{
		`{"page":1,"type":"attachment","at":[10,10]}`,
		`{"page":1,"type":"note","at":[10,10],"path":"/etc/passwd"}`,
		`{"values":{},"out":"x.pdf"}`,
		`[1]`,
		`{"page":1,"type":"note","at":[10,10],"URI":"https://example.com"}`,
		`{"page":1,"type":"textbox","rect":[1,1,9,9],"style":{"action":{"js":"app.alert(1)"}}}`,
		`{"values":{"name":"x"},"options":[{"url":"https://example.com"}]}`,
	} {
		tool := "comment_add"
		if strings.Contains(params, "values") {
			tool = "form_fill"
		}
		out := svc.Call(context.Background(), a, pdfBinding(true, 1), craftagent.Call{Tool: tool, Params: json.RawMessage(params), BaseVersion: 1, RequestID: "r-" + string(rune('a'+i))})
		refusal(t, out, craftagent.ReasonInvalid)
	}
	if e.steps != nil {
		t.Fatal("the engine ran")
	}
	// A form field may be called url: form_fill's values are the document's own field names.
	e.out = nil
	out := svc.Call(context.Background(), a, pdfBinding(true, 1), craftagent.Call{Tool: "form_fill", Params: json.RawMessage(`{"values":{"url":"https://example.com"}}`), BaseVersion: 1, RequestID: "r-url"})
	if out.Refusal != nil && out.Refusal.Reason == craftagent.ReasonInvalid {
		t.Fatalf("a field named url refused: %+v", out.Refusal)
	}
}

func TestEngineRefusalIsTheAgentsToFix(t *testing.T) {
	svc, st, _, _, _ := craftagenttest.Service("pdfcraft", fixture(t, "invoice.pdf"))
	e := &scripted{tools: engineTools(), fail: map[string]string{"comment_add": `step 4 (comment_add): "nothing" was not found on page 2 in /work/document.pdf`}}
	out := svc.Call(context.Background(), adapterOver(e, st), pdfBinding(true, 1), craftagent.Call{Tool: "comment_add", Params: json.RawMessage(`{"page":2,"type":"highlight","find":"nothing"}`), BaseVersion: 1, RequestID: "r-1"})
	refusal(t, out, craftagent.ReasonInvalid)
	if d, _ := json.Marshal(out.Refusal.Detail); strings.Contains(string(d), "/work") || !strings.Contains(string(d), "not found") {
		t.Fatalf("detail %s", d)
	}
}

func TestVerifyIncremental(t *testing.T) {
	base := fixture(t, "invoice.pdf")
	if loss := pdfcraft.VerifyIncremental(base, fixture(t, "invoice-highlight.pdf")); loss != nil {
		t.Fatalf("highlight: %+v", loss)
	}
	if loss := pdfcraft.VerifyIncremental(fixture(t, "signed.pdf"), fixture(t, "signed-highlight.pdf")); loss != nil {
		t.Fatalf("signed highlight: %+v", loss)
	}
	if loss := pdfcraft.VerifyIncremental(base, fixture(t, "invoice-page-deleted.pdf")); loss == nil || loss.Reason != "original_not_prefix" {
		t.Fatalf("rewrite: %+v", loss)
	}
	hl := fixture(t, "invoice-highlight.pdf")
	for name, cand := range map[string][]byte{
		"truncated":   hl[:len(hl)-10],
		"no chain":    bytes.Replace(hl, []byte("/Prev 1049"), []byte("/Prev 1048"), 1),
		"adds script": append(append([]byte(nil), base...), []byte("13 0 obj\n<</S /JavaScript /JS (app.alert(1))>>\nendobj\n"+string(hl[len(base):]))...),
		"junk tail":   append(append([]byte(nil), base...), []byte("garbage")...),
	} {
		if loss := pdfcraft.VerifyIncremental(base, cand); loss == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPdfCraftToolsAreOffWithoutTheirFlag(t *testing.T) {
	svc, st, _, _, _ := craftagenttest.Service("pdfcraft", fixture(t, "invoice.pdf"))
	svc.Flags = craftagent.StaticFlags{"gridcraft": true}
	e := &scripted{tools: engineTools()}
	out := svc.Call(context.Background(), adapterOver(e, st), pdfBinding(true, 1), craftagent.Call{Tool: "text_find", Params: json.RawMessage(`{"query":"x"}`)})
	refusal(t, out, craftagent.ReasonFeatureOff)
	if e.args != nil {
		t.Fatal("the engine ran with the flag off")
	}
	if craftagent.MustPolicy("pdfcraft").Flag != "craft_agent_tools_pdfcraft" {
		t.Fatal("flag key")
	}
}
