// Package pdfcrafttest holds the PdfCraft adapter's fixtures and the scenario
// that runs the pinned PdfCraft engine through the Craft agent tools Service.
// The adapter's own tests run it with a local engine (PDFCRAFT_CLI,
// PDFCRAFT_WASM); the release package test in internal/server runs it with
// the engine of the built PdfCraft package, so CI checks the real engine
// wherever it builds the Craft packages.
package pdfcrafttest

import (
	"bytes"
	"compress/zlib"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

//go:embed testdata/*.pdf
var fixtures embed.FS

// Fixture returns one PDF of testdata (see testdata/SOURCE.md).
func Fixture(t testing.TB, name string) []byte {
	t.Helper()
	b, err := fixtures.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Binding is a run bound to the PDF page p1, writing when write is set.
func Binding(write bool, head int64) craftagent.Binding {
	return craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "a", CrewID: "c", RunID: "r", ChatID: "ch", MessageID: "m", Source: craftagent.SourceAttached, Write: write,
		Document: craftagent.Document{WorkspaceID: "ws", PageID: "p1", App: "pdfcraft", Format: "pdf", Name: "invoice.pdf", Head: head}}
}

// Adapter runs e and loads the store's head.
func Adapter(e craftengine.Engine, st *craftagenttest.Store) *pdfcraft.Adapter {
	return pdfcraft.New(func(context.Context, craftagent.Document) (craftengine.Engine, error) { return e, nil },
		func(ctx context.Context, _ craftagent.Document) ([]byte, error) {
			_, b, err := st.Head(ctx, craftagent.Binding{})
			return b, err
		})
}

// The subtests run serially against one pinned engine. Count actual service
// results so a newly offered command needs a successful scenario in CI.
type scenarios struct {
	engine craftengine.Engine
	passed map[string]bool
}

type scenarioService struct {
	*craftagent.Service
	passed map[string]bool
}

func (s scenarioService) Call(ctx context.Context, a craftagent.Adapter, b craftagent.Binding, c craftagent.Call) craftagent.Outcome {
	out := s.Service.Call(ctx, a, b, c)
	if out.Status == craftagent.StatusRead || out.Status == craftagent.StatusSaved {
		s.passed[c.Tool] = true
	}
	return out
}

func setup(t *testing.T, e *scenarios, first string) (scenarioService, *craftagenttest.Store, *craftagenttest.Notifier, *pdfcraft.Adapter) {
	t.Helper()
	return setupBytes(t, e, Fixture(t, first))
}

func setupBytes(t *testing.T, e *scenarios, first []byte) (scenarioService, *craftagenttest.Store, *craftagenttest.Notifier, *pdfcraft.Adapter) {
	t.Helper()
	svc, st, _, no, _ := craftagenttest.Service("pdfcraft", first)
	svc.Confirmations = &craftagenttest.Confirmations{}
	a := Adapter(e.engine, st)
	a.Timeout = 3 * time.Minute
	return scenarioService{svc, e.passed}, st, no, a
}

// RunEngineScenarios runs the scenarios against the pinned engine e.
func RunEngineScenarios(t *testing.T, engine craftengine.Engine) {
	e := &scenarios{engine: engine, passed: map[string]bool{}}
	t.Run("DocumentEdits", func(t *testing.T) { documentEdits(t, e) })
	t.Run("DocumentQueries", func(t *testing.T) { documentQueries(t, e) })
	t.Run("NativeOperations", func(t *testing.T) { nativeOperations(t, e) })
	t.Run("HighlightsThePaymentTerms", func(t *testing.T) { highlightsThePaymentTerms(t, e) })
	t.Run("HighlightsTheContractParagraphAndAddsANote", func(t *testing.T) { highlightsTheContractParagraphAndAddsANote(t, e) })
	t.Run("FillsAFormAndTurnsAPage", func(t *testing.T) { fillsAFormAndTurnsAPage(t, e) })
	t.Run("KeepsASignature", func(t *testing.T) { keepsASignature(t, e) })
	t.Run("DeletesAPageOnceConfirmed", func(t *testing.T) { deletesAPageOnceConfirmed(t, e) })
	t.Run("RedactsOnceConfirmed", func(t *testing.T) { redactsOnceConfirmed(t, e) })
	t.Run("RemovedTextLeavesTheFile", func(t *testing.T) { removedTextLeavesTheFile(t, e) })
	t.Run("ReplacedAddedTextLeavesTheFile", func(t *testing.T) { replacedAddedTextLeavesTheFile(t, e) })
	t.Run("AnEarlierCopyOfAddedTextLeavesTheFile", func(t *testing.T) { anEarlierCopyOfAddedTextLeavesTheFile(t, e) })
	t.Run("RefusesAConfirmedEditThatBreaksASignature", func(t *testing.T) { refusesAConfirmedEditThatBreaksASignature(t, e) })
	t.Run("ASignedFormTakesValuesAndNotes", func(t *testing.T) { aSignedFormTakesValuesAndNotes(t, e) })
	for _, tool := range craftagent.MustPolicy(pdfcraft.App).Tools {
		if tool.Blocked == "" && !e.passed[tool.Name] {
			t.Errorf("no successful read or save for %s", tool.Name)
		}
	}
	t.Logf("%d PdfCraft tools returned a successful read or save", len(e.passed))
}

// confirmed asks, answers yes as the person, and runs the same call again.
func confirmed(t *testing.T, svc scenarioService, a *pdfcraft.Adapter, b craftagent.Binding, call craftagent.Call) craftagent.Outcome {
	t.Helper()
	ctx := context.Background()
	ask := svc.Call(ctx, a, b, call)
	if ask.Status != craftagent.StatusNeedsConfirmation || ask.Confirmation == nil || ask.Confirmation.Summary == "" {
		t.Fatalf("%s did not ask: %+v %+v", call.Tool, ask, ask.Refusal)
	}
	svc.Confirmations.(*craftagenttest.Confirmations).Answer(ask.Confirmation.ID, true)
	call.ConfirmationID = ask.Confirmation.ID
	return svc.Call(ctx, a, b, call)
}

func deletesAPageOnceConfirmed(t *testing.T, e *scenarios) {
	svc, st, _, a := setup(t, e, "invoice.pdf")
	out := confirmed(t, svc, a, Binding(true, 1), craftagent.Call{Tool: "page_delete", Params: json.RawMessage(`{"pages":[1]}`), BaseVersion: 1, RequestID: "d-1"})
	if out.Status != craftagent.StatusSaved || len(st.Versions) != 2 {
		t.Fatalf("delete %+v %+v", out, out.Refusal)
	}
	if loss := pdfcraft.VerifyRewrite(st.Versions[0], st.Versions[1]); loss != nil {
		t.Fatalf("stored rewrite: %+v", loss)
	}
	info := svc.Call(context.Background(), a, Binding(true, 2), craftagent.Call{Tool: "doc_info"})
	if !strings.Contains(string(info.Result), `"pages":1`) {
		t.Fatalf("info %s", info.Result)
	}
}

func redactsOnceConfirmed(t *testing.T, e *scenarios) {
	svc, st, _, a := setup(t, e, "invoice.pdf")
	ctx := context.Background()
	// Marking is reversible and saved incrementally without asking.
	out := svc.Call(ctx, a, Binding(true, 1), craftagent.Call{Tool: "redact_mark", Params: json.RawMessage(`{"find":"48 400 Kc"}`), BaseVersion: 1, RequestID: "m-1"})
	if out.Status != craftagent.StatusSaved || pdfcraft.VerifyIncremental(st.Versions[0], st.Versions[1]) != nil {
		t.Fatalf("mark %+v %+v", out, out.Refusal)
	}
	out = confirmed(t, svc, a, Binding(true, 2), craftagent.Call{Tool: "redact_apply", Params: json.RawMessage(`{}`), BaseVersion: 2, RequestID: "a-1"})
	if out.Status != craftagent.StatusSaved || len(st.Versions) != 3 {
		t.Fatalf("apply %+v %+v %s", out, out.Refusal, refusalDetail(out))
	}
	found := svc.Call(ctx, a, Binding(true, 3), craftagent.Call{Tool: "text_find", Params: json.RawMessage(`{"query":"48 400"}`)})
	if !strings.Contains(string(found.Result), `"count":0`) {
		t.Fatalf("redacted text still found: %s", found.Result)
	}
}

// holds looks for text in the bytes of a PDF and in each of its streams once
// decompressed, reachable or not: what anyone who gets the file could find.
func holds(t *testing.T, pdf []byte, text string) bool {
	t.Helper()
	if bytes.Contains(pdf, []byte(text)) {
		return true
	}
	for rest := pdf; ; {
		i := bytes.Index(rest, []byte("stream"))
		if i < 0 {
			return false
		}
		rest = rest[i+len("stream"):]
		z, err := zlib.NewReader(bytes.NewReader(bytes.TrimLeft(rest, "\r\n")))
		if err != nil {
			continue // not compressed, so already searched
		}
		data, _ := io.ReadAll(io.LimitReader(z, 64<<20))
		if bytes.Contains(data, []byte(text)) {
			return true
		}
	}
}

// What a change removes or replaces is in no byte of the new version, so a
// download, a preview and a shared version cannot give it away. The earlier
// version in the history keeps it.
func removedTextLeavesTheFile(t *testing.T, e *scenarios) {
	type change struct {
		tool, params string
		ask          bool
	}
	for name, c := range map[string]struct {
		fixture, gone, stays string
		changes              []change
	}{
		"replaced text":   {"invoice.pdf", "14 dni", "30 dni", []change{{"text_replace", `{"find":"14 dni","replace":"30 dni"}`, true}}},
		"redacted text":   {"invoice.pdf", "48 400", "14 dni", []change{{"redact_mark", `{"find":"48 400 Kc"}`, false}, {"redact_apply", `{}`, true}}},
		"changed field":   {"form.pdf", "Alfa Novak", "Beta Novak", []change{{"form_fill", `{"values":{"name":"Alfa Novak"}}`, false}, {"form_fill", `{"values":{"name":"Beta Novak"}}`, false}}},
		"deleted comment": {"invoice.pdf", "Alfa note", "14 dni", []change{{"comment_add", `{"page":1,"type":"note","at":[60,165],"contents":"Alfa note"}`, false}, {"comment_delete", `{"page":1,"index":0}`, true}}},
		"changed comment": {"invoice.pdf", "Alfa note", "Beta note", []change{{"comment_add", `{"page":1,"type":"note","at":[60,165],"contents":"Alfa note"}`, false}, {"comment_edit", `{"page":1,"index":0,"contents":"Beta note"}`, true}}},
		"changed title":   {"invoice.pdf", "Alfa title", "Beta title", []change{{"doc_set_info", `{"key":"Title","value":"Alfa title"}`, true}, {"doc_set_info", `{"key":"Title","value":"Beta title"}`, true}}},
		// An addition is appended to a file that no longer has the text.
		"then a rotation": {"invoice.pdf", "14 dni", "30 dni", []change{{"text_replace", `{"find":"14 dni","replace":"30 dni"}`, true}, {"page_rotate", `{"pages":[1],"degrees":90}`, false}}},
	} {
		t.Run(name, func(t *testing.T) {
			svc, st, _, a := setup(t, e, c.fixture)
			for i, x := range c.changes {
				n := int64(i + 1)
				call := craftagent.Call{Tool: x.tool, Params: json.RawMessage(x.params), BaseVersion: n, RequestID: fmt.Sprintf("gone-%d", i)}
				var out craftagent.Outcome
				if x.ask {
					out = confirmed(t, svc, a, Binding(true, n), call)
				} else {
					out = svc.Call(t.Context(), a, Binding(true, n), call)
				}
				if out.Status != craftagent.StatusSaved {
					t.Fatalf("%s: %+v %s", x.tool, out, refusalDetail(out))
				}
			}
			held := false
			for _, earlier := range st.Versions[:len(st.Versions)-1] {
				held = held || holds(t, earlier, c.gone)
			}
			if !held {
				t.Fatalf("no earlier version holds %q in a form this test can find", c.gone)
			}
			last := st.Versions[len(st.Versions)-1]
			if holds(t, last, c.gone) {
				t.Errorf("the saved file still holds %q", c.gone)
			}
			if !holds(t, last, c.stays) {
				t.Errorf("the saved file lost %q", c.stays)
			}
		})
	}
}

// textForms are the ways a PDF writes text: one byte a letter, or UTF-16, raw
// or in hexadecimal.
func textForms(text string) []string {
	var wide strings.Builder
	for _, u := range utf16.Encode([]rune(text)) {
		wide.WriteByte(byte(u >> 8))
		wide.WriteByte(byte(u))
	}
	return []string{text, wide.String(), fmt.Sprintf("%X", text), fmt.Sprintf("%X", wide.String())}
}

func holdsAnyForm(t *testing.T, pdf []byte, text string) bool {
	t.Helper()
	for _, form := range textForms(text) {
		if holds(t, pdf, form) {
			return true
		}
	}
	return false
}

type confirmedStep struct {
	tool, params string
	ask          bool
}

// runSteps saves one version for each step.
func runSteps(t *testing.T, svc scenarioService, a *pdfcraft.Adapter, steps []confirmedStep) {
	t.Helper()
	for i, x := range steps {
		n := int64(i + 1)
		call := craftagent.Call{Tool: x.tool, Params: json.RawMessage(x.params), BaseVersion: n, RequestID: fmt.Sprintf("step-%d", i)}
		var out craftagent.Outcome
		if x.ask {
			out = confirmed(t, svc, a, Binding(true, n), call)
		} else {
			out = svc.Call(t.Context(), a, Binding(true, n), call)
		}
		if out.Status != craftagent.StatusSaved {
			t.Fatalf("%s: %+v %s", x.tool, out, refusalDetail(out))
		}
	}
}

// found opens the saved version and searches its pages for the text.
func found(t *testing.T, svc scenarioService, a *pdfcraft.Adapter, version int64, text string) int {
	t.Helper()
	query, _ := json.Marshal(map[string]string{"query": text})
	out := svc.Call(t.Context(), a, Binding(true, version), craftagent.Call{Tool: "text_find", Params: query})
	var got struct {
		Count *int `json:"count"`
	}
	if err := json.Unmarshal(out.Result, &got); err != nil || got.Count == nil {
		t.Fatalf("search: %v %s %s", err, out.Result, refusalDetail(out))
	}
	return *got.Count
}

// PdfCraft records the text it adds to a page beside what the page draws, to
// keep it editable. Changing the text as page text changes the record too.
func replacedAddedTextLeavesTheFile(t *testing.T, e *scenarios) {
	add := func(text string) confirmedStep {
		return confirmedStep{"page_add_text", `{"page":1,"text":"` + text + `","at":[70,60]}`, true}
	}
	replace := func(find, with string) confirmedStep {
		return confirmedStep{"text_replace", `{"find":"` + find + `","replace":"` + with + `"}`, true}
	}
	for name, c := range map[string]struct {
		gone, stays string
		steps       []confirmedStep
	}{
		"replaced":              {"ALFA-1", "BETA-2", []confirmedStep{add("ALFA-1 is ready."), replace("ALFA-1 is ready.", "BETA-2 is ready.")}},
		"part replaced":         {"ALFA-1", "BETA-2", []confirmedStep{add("ALFA-1 is ready."), replace("ALFA-1", "BETA-2")}},
		"rewritten":             {"ALFA-1", "BETA-2", []confirmedStep{add("ALFA-1 is ready."), {"text_edit", "", true}}},
		"redacted":              {"ALFA-1", "14 dni", []confirmedStep{add("ALFA-1 is ready."), {"redact_mark", `{"find":"ALFA-1 is ready."}`, false}, {"redact_apply", `{}`, true}}},
		"deleted":               {"ALFA-1", "14 dni", []confirmedStep{add("ALFA-1 is ready."), replace("ALFA-1 is ready.", "")}},
		"outside WinAnsi":       {"řeka ALFA", "BETA-2", []confirmedStep{add("řeka ALFA"), {"text_edit", "", true}}},
		"beside an added text":  {"ALFA-1", "GAMA-3", []confirmedStep{add("ALFA-1 is ready."), {"page_add_text", `{"page":1,"text":"GAMA-3 is new","at":[70,90]}`, true}, replace("ALFA-1", "BETA-2")}},
		"and then a rotation":   {"ALFA-1", "BETA-2", []confirmedStep{add("ALFA-1 is ready."), replace("ALFA-1", "BETA-2"), {"page_rotate", `{"pages":[1],"degrees":90}`, false}}},
		"changed text box note": {"ALFA-1", "BETA-2", []confirmedStep{{"comment_add", `{"page":1,"type":"textbox","rect":[60,60,260,100],"contents":"ALFA-1 is ready."}`, false}, {"comment_edit", `{"page":1,"index":0,"contents":"BETA-2 is ready."}`, true}}},
	} {
		t.Run(name, func(t *testing.T) {
			svc, st, _, a := setup(t, e, "invoice.pdf")
			if c.steps[1].tool == "text_edit" {
				c.steps[1].params = rewriteAddedText(t, e, c.steps[0])
			}
			runSteps(t, svc, a, c.steps)
			if !holdsAnyForm(t, st.Versions[1], c.gone) {
				t.Fatalf("the first version does not hold %q in a form this test can find", c.gone)
			}
			last := st.Versions[len(st.Versions)-1]
			if holdsAnyForm(t, last, c.gone) {
				t.Errorf("the saved file still holds %q", c.gone)
			}
			if !holdsAnyForm(t, last, c.stays) {
				t.Errorf("the saved file lost %q", c.stays)
			}
			if n := found(t, svc, a, int64(len(st.Versions)), c.gone); n != 0 {
				t.Errorf("a search of the reopened file finds %q %d times", c.gone, n)
			}
		})
	}
}

// rewriteAddedText finds the paragraph the step adds, in a file of its own.
func rewriteAddedText(t *testing.T, e *scenarios, add confirmedStep) string {
	t.Helper()
	svc, _, _, a := setup(t, e, "invoice.pdf")
	runSteps(t, svc, a, []confirmedStep{add})
	out := svc.Call(t.Context(), a, Binding(true, 2), craftagent.Call{Tool: "text_paragraphs", Params: json.RawMessage(`{"page":1}`)})
	var got struct {
		Paragraphs []struct {
			Text string `json:"text"`
		} `json:"paragraphs"`
	}
	if err := json.Unmarshal(out.Result, &got); err != nil {
		t.Fatalf("paragraphs: %v %s", err, out.Result)
	}
	for i, p := range got.Paragraphs {
		if strings.Contains(p.Text, "ALFA") {
			return fmt.Sprintf(`{"page":1,"paragraph":%d,"text":"BETA-2 is ready."}`, i+1)
		}
	}
	t.Fatalf("no paragraph with the added text: %s", out.Result)
	return ""
}

// A file saved before may record an earlier text. The next change that writes
// the file anew takes the record out and keeps those that are right.
func anEarlierCopyOfAddedTextLeavesTheFile(t *testing.T, e *scenarios) {
	svc, st, _, a := setup(t, e, "invoice.pdf")
	runSteps(t, svc, a, []confirmedStep{
		{"page_add_text", `{"page":1,"text":"BETA-2 is ready.","at":[70,60]}`, true},
		{"page_add_text", `{"page":1,"text":"GAMA-3 is new","at":[70,90]}`, true},
	})
	record := []byte("/Text (BETA-2 is ready.)")
	saved := st.Versions[2]
	if bytes.Count(saved, record) != 1 {
		t.Fatalf("the saved file has %d records of the text", bytes.Count(saved, record))
	}
	earlier := bytes.Replace(saved, record, []byte("/Text (ALFA-1 is ready.)"), 1)
	svc, st, _, a = setupBytes(t, e, earlier)
	runSteps(t, svc, a, []confirmedStep{{"doc_set_info", `{"key":"Title","value":"Offer"}`, true}})
	last := st.Versions[1]
	if holdsAnyForm(t, last, "ALFA-1") {
		t.Error("the saved file still holds the earlier text")
	}
	if !holdsAnyForm(t, last, "BETA-2") || !bytes.Contains(last, []byte("/Text (GAMA-3 is new)")) {
		t.Error("the saved file lost what the page shows or a record that is right")
	}
	if gone, stays := found(t, svc, a, 2, "ALFA-1"), found(t, svc, a, 2, "BETA-2"); gone != 0 || stays != 1 {
		t.Errorf("a search of the reopened file finds the earlier text %d times and the present one %d times", gone, stays)
	}
}

func refusesAConfirmedEditThatBreaksASignature(t *testing.T, e *scenarios) {
	svc, st, _, a := setup(t, e, "signed.pdf")
	out := confirmed(t, svc, a, Binding(true, 1), craftagent.Call{Tool: "text_replace", Params: json.RawMessage(`{"find":"14 dni","replace":"30 dni"}`), BaseVersion: 1, RequestID: "t-1"})
	// The engine refuses it itself, or the broken signature does.
	refused := out.Refusal != nil && (out.Refusal.Reason == craftagent.ReasonLostFidelity ||
		out.Refusal.Reason == craftagent.ReasonInvalid && strings.Contains(refusalDetail(out), "signed document"))
	if !refused || len(st.Versions) != 1 {
		t.Fatalf("a confirmed edit broke the signature: %+v %+v %s", out, out.Refusal, refusalDetail(out))
	}
}

// Filling in a field and adding a note leave the signed bytes and the
// signature as they were.
func aSignedFormTakesValuesAndNotes(t *testing.T, e *scenarios) {
	svc, st, _, a := setup(t, e, "signed-form.pdf")
	base := Fixture(t, "signed-form.pdf")
	for i, c := range []craftagent.Call{
		{Tool: "form_fill", Params: json.RawMessage(`{"values":{"name":"Alfa Novak"}}`)},
		{Tool: "comment_add", Params: json.RawMessage(`{"page":1,"type":"note","at":[60,165],"contents":"Alfa note"}`)},
	} {
		n := int64(i + 1)
		c.BaseVersion, c.RequestID = n, fmt.Sprintf("sf-%d", i)
		out := svc.Call(t.Context(), a, Binding(true, n), c)
		if out.Status != craftagent.StatusSaved || !bytes.HasPrefix(st.Versions[n], base) {
			t.Fatalf("%s on a signed form: %+v %s", c.Tool, out, refusalDetail(out))
		}
		sigs := svc.Call(t.Context(), a, Binding(true, n+1), craftagent.Call{Tool: "sign_list"})
		if !strings.Contains(string(sigs.Result), `"modification":"allowed"`) || strings.Contains(string(sigs.Result), `"status":"invalid"`) {
			t.Fatalf("signature after %s: %s", c.Tool, sigs.Result)
		}
	}
}

// The reference scenario: "Zvýrazni část dokumentu o splatnosti".
func highlightsThePaymentTerms(t *testing.T, e *scenarios) {
	svc, st, no, a := setup(t, e, "invoice.pdf")
	base := Fixture(t, "invoice.pdf")
	ctx := context.Background()
	found := svc.Call(ctx, a, Binding(true, 1), craftagent.Call{Tool: "text_find", Params: json.RawMessage(`{"query":"splatnost"}`)})
	if found.Status != craftagent.StatusRead || !strings.Contains(string(found.Result), `"count":2`) || strings.Contains(string(found.Result), "document.pdf\"") {
		t.Fatalf("find %+v %+v %s", found, found.Refusal, found.Result)
	}
	params := json.RawMessage(`{"page":2,"type":"highlight","find":"Splatnost faktury je 14 dni od data vystaveni.","contents":"Splatnost","author":"Agent"}`)
	out := svc.Call(ctx, a, Binding(true, 1), craftagent.Call{Tool: "comment_add", Params: params, BaseVersion: 1, RequestID: "hl-1"})
	if out.Status != craftagent.StatusSaved || out.Version != 2 {
		t.Fatalf("highlight %+v %+v", out, out.Refusal)
	}
	if loss := pdfcraft.VerifyIncremental(base, st.Versions[1]); loss != nil {
		t.Fatalf("stored version is not an incremental update: %+v", loss)
	}
	if len(no.Events) != 1 || no.Events[0].Mode != craftagent.HandoffLease {
		t.Fatalf("events %+v", no.Events)
	}
	// Reopened from the stored bytes, the highlight is there.
	listed := svc.Call(ctx, a, Binding(true, 2), craftagent.Call{Tool: "comment_list", Params: json.RawMessage(`{"page":2}`)})
	if listed.Status != craftagent.StatusRead || !strings.Contains(string(listed.Result), `"type":"Highlight"`) || !strings.Contains(string(listed.Result), `"author":"Agent"`) {
		t.Fatalf("list %+v %s", listed.Refusal, listed.Result)
	}
	// The same request again answers the first outcome and writes nothing.
	again := svc.Call(ctx, a, Binding(true, 2), craftagent.Call{Tool: "comment_add", Params: params, BaseVersion: 1, RequestID: "hl-1"})
	if !again.Replayed || len(st.Versions) != 2 {
		t.Fatalf("replay %+v, %d versions", again, len(st.Versions))
	}
}

// The QA scenario: "Zvýrazni odstavec o splatnosti a přidej poznámku." on
// the sample contract. The agent finds the section, highlights its paragraph
// and adds a note beside it: two incremental updates on top of the original,
// which reopened lists both annotations. PDFCRAFT_SCENARIO_OUT, when set,
// keeps the final file for an independent reader.
func highlightsTheContractParagraphAndAddsANote(t *testing.T, e *scenarios) {
	svc, st, no, a := setup(t, e, "smlouva-splatnost.pdf")
	ctx := context.Background()
	found := svc.Call(ctx, a, Binding(true, 1), craftagent.Call{Tool: "text_find", Params: json.RawMessage(`{"query":"splatnost"}`)})
	if found.Status != craftagent.StatusRead || !strings.Contains(string(found.Result), `"count":1`) {
		t.Fatalf("find %+v %s", found.Refusal, found.Result)
	}
	hl := svc.Call(ctx, a, Binding(true, 1), craftagent.Call{Tool: "comment_add", BaseVersion: 1, RequestID: "qa-hl",
		Params: json.RawMessage(`{"page":1,"type":"highlight","find":"Faktury jsou splatne do 14 dnu od data vystaveni.","author":"Agent"}`)})
	if hl.Status != craftagent.StatusSaved || hl.Version != 2 {
		t.Fatalf("highlight %+v %s", hl, refusalDetail(hl))
	}
	note := svc.Call(ctx, a, Binding(true, 2), craftagent.Call{Tool: "comment_add", BaseVersion: 2, RequestID: "qa-note",
		Params: json.RawMessage(`{"page":1,"type":"note","at":[60,165],"contents":"Splatnost 14 dní od vystavení; při prodlení úrok 0,05 % denně.","author":"Agent"}`)})
	if note.Status != craftagent.StatusSaved || note.Version != 3 {
		t.Fatalf("note %+v %s", note, refusalDetail(note))
	}
	for i := 1; i < len(st.Versions); i++ {
		if loss := pdfcraft.VerifyIncremental(st.Versions[i-1], st.Versions[i]); loss != nil {
			t.Fatalf("version %d is not an incremental update: %+v", i+1, loss)
		}
	}
	if len(no.Events) != 2 {
		t.Fatalf("hand-off events %d", len(no.Events))
	}
	listed := svc.Call(ctx, a, Binding(true, 3), craftagent.Call{Tool: "comment_list", Params: json.RawMessage(`{"page":1}`)})
	for _, want := range []string{`"type":"Highlight"`, `"type":"Text"`, `"contents":"Splatnost 14 dní`} {
		if !strings.Contains(string(listed.Result), want) {
			t.Fatalf("reopened comments lack %s: %s", want, listed.Result)
		}
	}
	if out := os.Getenv("PDFCRAFT_SCENARIO_OUT"); out != "" {
		if err := os.WriteFile(out, st.Versions[len(st.Versions)-1], 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func fillsAFormAndTurnsAPage(t *testing.T, e *scenarios) {
	svc, st, _, a := setup(t, e, "form.pdf")
	ctx := context.Background()
	out := svc.Call(ctx, a, Binding(true, 1), craftagent.Call{Tool: "form_fill", Params: json.RawMessage(`{"values":{"name":"Jan Novák","agree":true,"size":"S","country":"fr","city":"Praha"}}`), BaseVersion: 1, RequestID: "f-1"})
	if out.Status != craftagent.StatusSaved {
		t.Fatalf("fill %+v %+v", out, out.Refusal)
	}
	if stored := string(out.Stored); !strings.Contains(stored, `"filled":5`) || strings.Contains(stored, "other_name") || strings.Contains(stored, "Novák") {
		t.Fatalf("stored %s", stored)
	}
	fields := svc.Call(ctx, a, Binding(true, 2), craftagent.Call{Tool: "form_fields"})
	if !strings.Contains(string(fields.Result), `"value":"Jan Novák"`) {
		t.Fatalf("fields %s", fields.Result)
	}
	out = svc.Call(ctx, a, Binding(true, 2), craftagent.Call{Tool: "page_rotate", Params: json.RawMessage(`{"pages":[1],"degrees":90}`), BaseVersion: 2, RequestID: "p-1"})
	if out.Status != craftagent.StatusSaved || pdfcraft.VerifyIncremental(st.Versions[1], st.Versions[2]) != nil {
		t.Fatalf("rotate %+v %+v", out, out.Refusal)
	}
	// One button by its place, and an option by its label, over the earlier choices.
	out = svc.Call(ctx, a, Binding(true, 3), craftagent.Call{Tool: "form_fill", Params: json.RawMessage(`{"values":{"size":{"widget":2},"country":"Canada","agree":{"widget":1}}}`), BaseVersion: 3, RequestID: "f-2"})
	if out.Status != craftagent.StatusSaved || !strings.Contains(string(out.Stored), `"other_name":["country"]`) {
		t.Fatalf("refill %+v %+v %s", out, out.Refusal, out.Stored)
	}
	fields = svc.Call(ctx, a, Binding(true, 4), craftagent.Call{Tool: "form_fields"})
	if !strings.Contains(string(fields.Result), `"value":"L"`) || !strings.Contains(string(fields.Result), `"value":"ca"`) {
		t.Fatalf("fields %s", fields.Result)
	}
}

func keepsASignature(t *testing.T, e *scenarios) {
	svc, _, _, a := setup(t, e, "signed.pdf")
	ctx := context.Background()
	out := svc.Call(ctx, a, Binding(true, 1), craftagent.Call{Tool: "comment_add", Params: json.RawMessage(`{"page":2,"type":"highlight","find":"Datum splatnosti: 31. 12. 2026"}`), BaseVersion: 1, RequestID: "s-1"})
	if out.Status != craftagent.StatusSaved {
		t.Fatalf("highlight on a signed PDF %+v %+v", out, out.Refusal)
	}
	sigs := svc.Call(ctx, a, Binding(true, 2), craftagent.Call{Tool: "sign_list"})
	if !strings.Contains(string(sigs.Result), `"modification":"allowed"`) {
		t.Fatalf("signature after the highlight: %s", sigs.Result)
	}
}

func refusalDetail(o craftagent.Outcome) string {
	if o.Refusal == nil {
		return ""
	}
	d, _ := json.Marshal(o.Refusal)
	return string(d)
}

// Every operation runs through the service. Check the persisted version by
// reading it back through a fresh engine invocation after each write.
func nativeOperations(t *testing.T, e *scenarios) {
	for _, name := range []string{"pages", "comments", "text_replace", "text_edit"} {
		t.Run(name, func(t *testing.T) {
			svc, st, _, a := setup(t, e, "invoice.pdf")
			read := func(tool, params string) string {
				t.Helper()
				n := int64(len(st.Versions))
				out := svc.Call(t.Context(), a, Binding(true, n), craftagent.Call{Tool: tool, Params: json.RawMessage(params)})
				if out.Status != craftagent.StatusRead {
					t.Fatalf("%s: %s", tool, refusalDetail(out))
				}
				return string(out.Result)
			}
			write := func(tool, params string, ask bool) {
				t.Helper()
				n := int64(len(st.Versions))
				c := craftagent.Call{Tool: tool, Params: json.RawMessage(params), BaseVersion: n, RequestID: "native-" + tool}
				var out craftagent.Outcome
				if ask {
					out = confirmed(t, svc, a, Binding(true, n), c)
				} else {
					out = svc.Call(t.Context(), a, Binding(true, n), c)
				}
				if out.Status != craftagent.StatusSaved || out.Version != n+1 || int64(len(st.Versions)) != n+1 {
					t.Fatalf("%s: %s %s", tool, out.Status, refusalDetail(out))
				}
			}
			check := func(got, want string) {
				t.Helper()
				if !strings.Contains(got, want) {
					t.Fatalf("missing %q in %.600s", want, got)
				}
			}
			switch name {
			case "pages":
				write("page_insert_blank", `{"at":1}`, false)
				check(read("doc_info", "{}"), `"pages":3`)
				write("page_move", `{"pages":[3],"to":1}`, false)
				check(read("text_extract", `{"pages":[1]}`), "splatnosti")
				write("page_duplicate", `{"pages":[1],"at":2}`, false)
				check(read("doc_info", "{}"), `"pages":4`)
				check(read("text_extract", `{"pages":[2]}`), "splatnosti")
			case "comments":
				write("comment_add", `{"page":1,"type":"note","at":[60,165],"contents":"Original","author":"Agent"}`, false)
				list := func() string { return read("comment_list", `{"page":1}`) }
				var comments struct {
					Comments []struct {
						ID          string
						Page, Index int
					}
				}
				raw := list()
				if json.Unmarshal([]byte(raw), &comments) != nil || len(comments.Comments) != 1 || comments.Comments[0].ID == "" {
					t.Fatalf("comments %.500s", raw)
				}
				params := func(k, v string) string {
					p := map[string]any{"page": comments.Comments[0].Page, "index": comments.Comments[0].Index}
					if k != "" {
						p[k] = v
					}
					b, _ := json.Marshal(p)
					return string(b)
				}
				write("comment_reply", params("text", "Reply"), false)
				check(list(), "Reply")
				write("comment_edit", params("contents", "Updated"), true)
				check(list(), "Updated")
				write("comment_delete", params("", ""), true)
				check(list(), `"comments":[]`)
			case "text_replace":
				write(name, `{"find":"14 dni","replace":"30 dni"}`, true)
				check(read("text_extract", "{}"), "30 dni")
			case "text_edit":
				write(name, `{"page":1,"line":1,"text":"Invoice"}`, true)
				check(read("text_extract", `{"pages":[1]}`), "Invoice")
			}
		})
	}
}

// Run queries without edit consent. A query may inspect only the bound PDF.
func documentQueries(t *testing.T, e *scenarios) {
	svc, st, _, a := setup(t, e, "invoice.pdf")
	catalog, err := svc.Catalog(t.Context(), a, Binding(false, 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range catalog.Tools {
		if item.Access != craftagent.AccessRead || strings.Contains(string(item.InputSchema), `"doc"`) {
			t.Fatalf("unbound read schema for %s", item.Name)
		}
	}
	params := map[string]string{
		"measure_info":     `{"page":1,"points":[[12,12],[32,42]]}`,
		"measure_snap":     `{"page":1,"at":[30,30]}`,
		"image_hit":        `{"page":1,"point":[30,30]}`,
		"text_edit_layout": `{"page":1,"paragraph":1}`,
	}
	for _, tool := range []string{"object_list", "accessibility_autotag_preview", "text_lines", "page_images", "text_fonts", "text_paragraphs"} {
		params[tool] = `{"page":1}`
	}
	for _, name := range []string{"object_list", "text_word_count", "bookmark_list", "bookmark_suggest", "text_styles", "doc_hidden_info", "doc_audit_redactions", "content_list", "link_list", "measure_info", "measure_list", "measure_snap", "page_templates", "doc_backdrops", "accessibility_autotag_preview", "accessibility_check", "accessibility_find_untagged", "accessibility_figures", "accessibility_tags", "pdfa_verify", "print_readiness", "doc_audit_space", "text_lines", "image_hit", "page_images", "text_fonts", "text_paragraphs", "text_edit_layout"} {
		raw := params[name]
		if raw == "" {
			raw = "{}"
		}
		out := svc.Call(t.Context(), a, Binding(false, 1), craftagent.Call{Tool: name, Params: json.RawMessage(raw)})
		if out.Status != craftagent.StatusRead || !json.Valid(out.Result) {
			t.Errorf("%s: %s %s", name, out.Status, refusalDetail(out))
		}
	}
	if len(st.Versions) != 1 {
		t.Fatal("read changed the document")
	}
}

func documentEdits(t *testing.T, e *scenarios) {
	inputs := map[string]string{
		"page_reverse":         `{"pages":[1,2]}`,
		"page_number":          `{"from":1,"to":2,"prefix":"QA-","style":"decimal","start":1}`,
		"page_add_text":        `{"page":1,"text":"QA title","at":[70,100]}`,
		"doc_set_info":         `{"key":"Title","value":"QA invoice"}`,
		"bookmark_add":         `{"title":"QA entry","page":1}`,
		"bookmark_rename":      `{"path":[1],"title":"New name"}`,
		"bookmark_set_page":    `{"path":[1],"page":2}`,
		"bookmark_set_style":   `{"path":[1],"bold":true}`,
		"bookmark_delete":      `{"path":[1]}`,
		"form_add_field":       `{"page":1,"type":"text","name":"customer","rect":[20,30,100,24]}`,
		"form_add_field_table": `{"page":1,"rows":2,"rect":[30,50,180,60]}`,
		"measure_distance":     `{"page":1,"points":[[50,50],[100,100]]}`,
		"measure_perimeter":    `{"page":1,"points":[[50,50],[100,100],[50,100]]}`,
		"measure_area":         `{"page":1,"points":[[50,50],[100,100],[50,100]]}`,
	}
	for name, params := range inputs {
		t.Run(name, func(t *testing.T) {
			svc, st, _, a := setup(t, e, "invoice.pdf")
			n := int64(1)
			if strings.HasPrefix(name, "bookmark_") && name != "bookmark_add" {
				added := svc.Call(t.Context(), a, Binding(true, n), craftagent.Call{Tool: "bookmark_add", Params: json.RawMessage(inputs["bookmark_add"]), RequestID: "prepare", BaseVersion: n})
				if added.Status != craftagent.StatusSaved {
					t.Fatalf("bookmark setup %s", refusalDetail(added))
				}
				n++
			}
			call := craftagent.Call{Tool: name, Params: json.RawMessage(params), BaseVersion: n, RequestID: "change"}
			var result craftagent.Outcome
			tool, _ := craftagent.MustPolicy(pdfcraft.App).Tool(name)
			if tool.Confirm {
				result = confirmed(t, svc, a, Binding(true, n), call)
			} else {
				result = svc.Call(t.Context(), a, Binding(true, n), call)
			}
			if result.Status != craftagent.StatusSaved || result.Version != n+1 || int64(len(st.Versions)) != n+1 {
				t.Fatalf("%s: %s %s", name, result.Status, refusalDetail(result))
			}
			read := "doc_info"
			switch {
			case strings.HasPrefix(name, "bookmark_"):
				read = "bookmark_list"
			case strings.HasPrefix(name, "measure_"):
				read = "measure_list"
			case strings.HasPrefix(name, "form_"):
				read = "form_fields"
			case name == "page_add_text":
				read = "content_list"
			}
			var args json.RawMessage
			if name == "page_reverse" {
				read = "text_extract"
				args = json.RawMessage(`{"pages":[1]}`)
			}
			check := svc.Call(t.Context(), a, Binding(false, n+1), craftagent.Call{Tool: read, Params: args})
			if check.Status != craftagent.StatusRead {
				t.Fatalf("reopen %s %s", read, refusalDetail(check))
			}
			marker := map[string]string{
				"page_reverse": "splatnosti", "page_add_text": "QA title", "doc_set_info": "QA invoice",
				"bookmark_add": "QA entry", "bookmark_rename": "New name", "bookmark_delete": `"bookmarks":[]`,
				"bookmark_set_page": `"page":2`, "bookmark_set_style": `"bold":true`,
				"form_add_field": "customer", "form_add_field_table": "Table1_1",
				"measure_distance": "distance", "measure_perimeter": "perimeter", "measure_area": "area",
			}[name]
			if name == "page_number" {
				if !bytes.Contains(st.Versions[n], []byte("QA-")) {
					t.Fatal("missing page prefix")
				}
			} else if marker == "" || !strings.Contains(string(check.Result), marker) {
				t.Fatalf("%s missing %s in %s", name, marker, check.Result)
			}
		})
	}
}
