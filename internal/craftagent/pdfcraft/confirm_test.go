package pdfcraft_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft"
)

func reasons(losses []craftagent.Loss) string {
	var r []string
	for _, l := range losses {
		r = append(r, l.Part+"/"+l.Reason)
	}
	return strings.Join(r, ",")
}

// A page deletion the person confirmed is the one write PdfCraft may save as
// a whole new file; the host still checks the new file on its own.
func TestAConfirmedPageDeletionMayRewriteTheFile(t *testing.T) {
	base := fixture(t, "invoice.pdf")
	_, st, _, _, _ := craftagenttest.Service("pdfcraft", base)
	e := &scripted{tools: engineTools(), out: fixture(t, "invoice-page-deleted.pdf"), results: map[string]string{
		"doc_save": `{"incremental":false}`, "sign_list": `{"signatures":[]}`,
	}}
	a := adapterOver(e, st)
	doc := pdfBinding(true, 1).Document
	cand, err := a.Write(context.Background(), doc, craftagent.Call{Tool: "page_delete", Params: json.RawMessage(`{"pages":[2]}`)}, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(cand.Losses) != 0 {
		t.Fatalf("losses %s", reasons(cand.Losses))
	}
	if len(cand.Changes) != 1 || cand.Changes[0].Kind != "page" || cand.Changes[0].Target != "delete" || cand.Changes[0].Count != 1 {
		t.Fatalf("changes %+v", cand.Changes)
	}
	if err := a.Verify(context.Background(), doc, craftagent.Tool{Name: "page_delete", Access: craftagent.AccessWrite, Confirm: true}, craftagent.Call{}, base, cand.Bytes); err != nil {
		t.Fatalf("confirmed rewrite refused: %v", err)
	}
	// The same bytes without the person's confirmation are a lost original.
	if err := a.Verify(context.Background(), doc, craftagent.Tool{Name: "page_rotate", Access: craftagent.AccessWrite}, craftagent.Call{}, base, cand.Bytes); err == nil {
		t.Fatal("an unconfirmed rewrite passed")
	}
}

func TestVerifyRewrite(t *testing.T) {
	base, rewritten := fixture(t, "invoice.pdf"), fixture(t, "invoice-page-deleted.pdf")
	if loss := pdfcraft.VerifyRewrite(base, rewritten); loss != nil {
		t.Fatalf("clean rewrite: %+v", loss)
	}
	header := bytes.IndexByte(rewritten, '\n') + 1
	for name, cand := range map[string][]byte{
		"adds JavaScript": append(append(append([]byte{}, rewritten[:header]...), "1 0 obj << /S /JavaScript /JS (app.alert(1)) >> endobj\n"...), rewritten[header:]...),
		"not_a_pdf":       []byte("<html>%%EOF"),
		"no_xref":         []byte("%PDF-1.7\n%%EOF\n"),
	} {
		loss := pdfcraft.VerifyRewrite(base, cand)
		if loss == nil || !strings.HasPrefix(loss.Reason, name) {
			t.Errorf("%s: got %+v", name, loss)
		}
	}
}

// Confirmation does not lift the signature check: a confirmed text change
// that invalidates a signature is still refused.
func TestAConfirmedChangeMayNotBreakASignature(t *testing.T) {
	base := fixture(t, "signed.pdf")
	_, st, _, _, _ := craftagenttest.Service("pdfcraft", base)
	e := &scripted{tools: engineTools(), out: fixture(t, "signed-text-replaced.pdf"), results: map[string]string{
		"doc_save":  `{"incremental":true}`,
		"sign_list": `{"signatures":[{"field":"Signature1","signed":true,"status":"valid","modification":"none"}]}`,
	}}
	a := adapterOver(&afterSign{scripted: e, after: `{"signatures":[{"field":"Signature1","signed":true,"status":"invalid","modification":"disallowed"}]}`}, st)
	cand, err := a.Write(context.Background(), pdfBinding(true, 1).Document, craftagent.Call{Tool: "text_replace", Params: json.RawMessage(`{"find":"30 dní","replace":"60 dní"}`)}, base)
	if err != nil {
		t.Fatal(err)
	}
	if got := reasons(cand.Losses); !strings.Contains(got, "change_not_permitted_by_signature") {
		t.Fatalf("losses %q", got)
	}
}

func TestRedactionWarnsWhatStillHoldsTheText(t *testing.T) {
	base := fixture(t, "invoice.pdf")
	_, st, _, _, _ := craftagenttest.Service("pdfcraft", base)
	e := &scripted{tools: engineTools(), out: fixture(t, "invoice-page-deleted.pdf"), results: map[string]string{
		"doc_save":     `{"incremental":false}`,
		"sign_list":    `{"signatures":[]}`,
		"redact_apply": `{"applied":1,"still_holding":{"bookmarks":1,"total":1}}`,
	}}
	cand, err := adapterOver(e, st).Write(context.Background(), pdfBinding(true, 1).Document, craftagent.Call{Tool: "redact_apply", Params: json.RawMessage(`{}`)}, base)
	if err != nil {
		t.Fatal(err)
	}
	if len(cand.Losses) != 0 || len(cand.Warnings) != 1 || !strings.Contains(cand.Warnings[0], "still hold the removed text") {
		t.Fatalf("losses %s warnings %q", reasons(cand.Losses), cand.Warnings)
	}
}

func TestSummaryNamesWhatChanges(t *testing.T) {
	a := &pdfcraft.Adapter{}
	doc := pdfBinding(true, 1).Document
	for tool, want := range map[string]struct{ params, summary string }{
		"page_delete":    {`{"pages":[3,4]}`, "Delete pages 3, 4 of invoice.pdf. PdfCraft saves the file anew, so its earlier revisions are not kept."},
		"redact_apply":   {`{}`, "Apply the redaction marks on every page of invoice.pdf: the marked content is removed for good and the file is saved anew."},
		"text_replace":   {`{"find":"30 dní","replace":"60 dní","all":false}`, `Replace "30 dní" with "60 dní" (the first match) in the page text of invoice.pdf.`},
		"text_edit":      {`{"page":1,"paragraph":2,"text":"x"}`, "Rewrite paragraph 2 on page 1 of invoice.pdf."},
		"comment_delete": {`{"page":1,"index":3}`, "Delete comment 3 on page 1 from invoice.pdf."},
	} {
		got, err := a.Summarize(context.Background(), doc, craftagent.Tool{Name: tool}, craftagent.Call{Tool: tool, Params: json.RawMessage(want.params)})
		if err != nil || got != want.summary {
			t.Errorf("%s: %q, %v", tool, got, err)
		}
	}
	long, _ := json.Marshal(map[string]string{"find": strings.Repeat("ž", 400), "replace": "y"})
	got, _ := a.Summarize(context.Background(), doc, craftagent.Tool{Name: "text_replace"}, craftagent.Call{Params: long})
	if len(got) > craftagent.MaxSummaryBytes || !strings.Contains(got, "…") {
		t.Fatalf("long summary %d bytes", len(got))
	}
}

// "Smaž stranu 2": nothing runs until the person confirms in the chat; the
// same call then runs once, as a checked rewrite.
func TestPageDeletionWaitsForThePersonsConfirmation(t *testing.T) {
	base := fixture(t, "invoice.pdf")
	svc, st, _, _, _ := craftagenttest.Service("pdfcraft", base)
	conf := &craftagenttest.Confirmations{}
	svc.Confirmations = conf
	e := &scripted{tools: engineTools(), out: fixture(t, "invoice-page-deleted.pdf"), results: map[string]string{
		"doc_save": `{"incremental":false}`, "sign_list": `{"signatures":[]}`,
	}}
	a, b := adapterOver(e, st), pdfBinding(true, 1)
	call := craftagent.Call{Tool: "page_delete", Params: json.RawMessage(`{"pages":[2]}`), BaseVersion: 1, RequestID: "r-1"}

	out := svc.Call(context.Background(), a, b, call)
	if out.Status != craftagent.StatusNeedsConfirmation || out.Confirmation == nil || out.Confirmation.Summary != "Delete page 2 of invoice.pdf. PdfCraft saves the file anew, so its earlier revisions are not kept." {
		t.Fatalf("first call %+v", out)
	}
	if e.steps != nil || len(st.Versions) != 1 {
		t.Fatal("the engine ran before the person answered")
	}
	call.ConfirmationID = out.Confirmation.ID
	refusal(t, svc.Call(context.Background(), a, b, call), craftagent.ReasonConfirmPending)

	conf.Answer(call.ConfirmationID, true)
	other := call
	other.RequestID = "r-2"
	refusal(t, svc.Call(t.Context(), a, b, other), craftagent.ReasonConfirmInvalid)
	if e.steps != nil || len(st.Versions) != 1 {
		t.Fatal("a different request ran with the original confirmation")
	}
	out = svc.Call(t.Context(), a, b, call)
	if out.Status != craftagent.StatusSaved || out.Replayed || out.Version != 2 || len(st.Versions) != 2 {
		t.Fatalf("confirmed call %+v", out)
	}
	// One confirmation, one change.
	e.steps = nil
	replay := svc.Call(t.Context(), a, b, call)
	if replay.Status != craftagent.StatusSaved || !replay.Replayed || replay.Version != out.Version || e.steps != nil || len(st.Versions) != 2 {
		t.Fatalf("replayed deletion: %+v", replay)
	}

	// A declined redaction never reaches the engine.
	e.steps = nil
	red := craftagent.Call{Tool: "redact_apply", Params: json.RawMessage(`{}`), BaseVersion: 2, RequestID: "r-4"}
	out = svc.Call(context.Background(), a, pdfBinding(true, 2), red)
	conf.Answer(out.Confirmation.ID, false)
	red.ConfirmationID = out.Confirmation.ID
	refusal(t, svc.Call(context.Background(), a, pdfBinding(true, 2), red), craftagent.ReasonConfirmDeclined)
	if e.steps != nil {
		t.Fatal("a declined change ran")
	}
}

// A replacement the engine left alone came back as "unchanged" and nothing
// else, so the agent could only guess why.
func TestReplaceSaysWhatItLeftAlone(t *testing.T) {
	base := fixture(t, "invoice.pdf")
	for name, c := range map[string]struct {
		result string
		saved  bool
		want   []string
	}{
		"not on the page": {`{"replaced":0,"skipped":0,"skipped_by":{}}`, false, []string{"No text on these pages matches"}},
		"the same text":   {`{"replaced":1,"skipped":0,"skipped_by":{}}`, false, nil},
		"some of them":    {`{"replaced":2,"skipped":4,"skipped_by":{"not_editable":3,"new_reason":1}}`, true, []string{"Not replaced (3): it is outside", "Not replaced (1): PdfCraft gave no reason"}},
		"all of them":     {`{"replaced":2,"skipped":0,"skipped_by":{}}`, true, nil},
	} {
		_, st, _, _, _ := craftagenttest.Service("pdfcraft", base)
		out := base
		if c.saved {
			out = fixture(t, "invoice-page-deleted.pdf")
		}
		e := &scripted{tools: engineTools(), out: out, results: map[string]string{
			"doc_save": `{"incremental":false}`, "sign_list": `{"signatures":[]}`, "text_replace": c.result,
		}}
		cand, err := adapterOver(e, st).Write(t.Context(), pdfBinding(true, 1).Document, craftagent.Call{Tool: "text_replace", Params: json.RawMessage(`{"find":"Kc","replace":"Kč"}`)}, base)
		if err != nil || cand.Unchanged == c.saved || len(cand.Warnings) != len(c.want) {
			t.Errorf("%s: unchanged %v %q %v", name, cand.Unchanged, cand.Warnings, err)
			continue
		}
		for i, w := range c.want {
			if !strings.Contains(cand.Warnings[i], w) {
				t.Errorf("%s: %q", name, cand.Warnings[i])
			}
		}
	}
}

// A font without č left the text as it was, and the agent wrote "Kc". The
// refusal names the character, saves nothing and says what to do.
func TestReplaceNamesTheCharactersTheFontLacks(t *testing.T) {
	base := fixture(t, "invoice.pdf")
	for name, c := range map[string]struct {
		replace, lacks string // lacks: what the font of the PDF has not
		detail         string
		out            []byte
	}{
		"one":                  {"52 000 Kč", "č", `{"missing":["č"],"problem":"missing_characters"}`, nil},
		"two, one of them new": {"Kč ř ř", "čř", `{"missing":["č","ř"],"problem":"missing_characters"}`, nil},
		"some matches could":   {"Kč", "č", `{"missing":["č"],"problem":"missing_characters"}`, fixture(t, "invoice-page-deleted.pdf")},
		"not told":             {"Kč", "", `{"missing_among":["č"],"problem":"missing_characters"}`, nil},
	} {
		_, st, _, _, _ := craftagenttest.Service("pdfcraft", base)
		opened := 0
		e := &scripted{tools: engineTools(), out: c.out, results: map[string]string{"sign_list": `{"signatures":[]}`, "doc_save": `{"incremental":true}`}}
		e.answer = func(tool string, args map[string]any) string {
			switch tool {
			case "js_enabled":
				opened = 0
			case "doc_open":
				opened++
			case "text_replace":
				if args["doc"] != float64(opened) || args["find"] != "Kc" {
					t.Errorf("%s: asks %v in document %d", name, args, opened)
				}
				if with, _ := args["replace"].(string); with == c.replace || strings.Contains(c.lacks, with) {
					return `{"replaced":0,"skipped":1,"skipped_by":{"missing_glyphs":1}}`
				}
				return `{"replaced":1,"skipped":0,"skipped_by":{}}`
			}
			return ""
		}
		params, _ := json.Marshal(map[string]any{"find": "Kc", "replace": c.replace})
		_, err := adapterOver(e, st).Write(t.Context(), pdfBinding(true, 1).Document, craftagent.Call{Tool: "text_replace", Params: params}, base)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		r := craftagent.AsRefusal(err)
		if got, _ := json.Marshal(r.Detail); r.Reason != craftagent.ReasonInvalid || string(got) != c.detail || !strings.Contains(r.Hint, "text_edit") || !strings.Contains(r.Hint, "tell the person") {
			t.Errorf("%s: %s %+v", name, got, r)
		}
	}
}
