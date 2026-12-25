package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// craftPDFWord stands in for the Word engine's export: the PDF's text is the
// document's, unless a test says otherwise.
type craftPDFWord struct {
	craftCreateWord
	drawn    *craftagent.PDFExport
	exported *[]string // the documents drawn
}

func (w craftPDFWord) ExportPDF(_ context.Context, _ craftagent.Document, saved []byte) (craftagent.PDFExport, error) {
	*w.exported = append(*w.exported, string(saved))
	return *w.drawn, nil
}

// craftPDFReader stands in for the PDF engine's text_extract.
type craftPDFReader struct {
	craftCreateFileApp
	text *string
}

func (r craftPDFReader) Read(context.Context, craftagent.Document, craftagent.Call, []byte) (json.RawMessage, error) {
	return json.Marshal(map[string]any{"pages": []any{map[string]any{"text": *r.text}, map[string]any{"text": ""}}})
}

type craftPDFRig struct {
	*craftCreateRig
	drawn    craftagent.PDFExport
	text     string
	exported []string
}

func newCraftPDFRig(t *testing.T) *craftPDFRig {
	t.Helper()
	r := &craftPDFRig{craftCreateRig: newCraftCreateRig(t, nil), text: "Nabídka 12"}
	_, blank, _ := craftapps.Blank(craftapps.PDF)
	r.drawn = craftagent.PDFExport{PDF: blank, Text: []string{"Nabídka 12"}}
	reader := craftPDFReader{craftCreateFileApp{app: craftapps.PDF, tool: "page_rotate"}, &r.text}
	r.fileApp(t, reader)
	reg := &craftagent.Registry{}
	for _, a := range []craftagent.Adapter{reader, craftPDFWord{drawn: &r.drawn, exported: &r.exported}} {
		if err := reg.Register(a); err != nil {
			t.Fatal(err)
		}
	}
	r.m.config.CraftAgents = reg
	return r
}

func (r *craftPDFRig) pdf(t *testing.T, doc, request string) craftCreated {
	t.Helper()
	w := r.tools(r.a.RunID, r.ask(doc, request))
	var out craftCreated
	if json.Unmarshal(w.Body.Bytes(), &out) != nil || out.PageID == "" {
		t.Fatalf("pdf: %d %s", w.Code, w.Body)
	}
	return out
}

func (r *craftPDFRig) ask(doc, request string) map[string]any {
	return map[string]any{"op": "create", "app": "pdf", "name": "Nabídka", "from_doc": doc, "request_id": request}
}

func TestCraftAgentMakesAPDFFromASavedWordVersion(t *testing.T) {
	r := newCraftPDFRig(t)
	word := r.create(t, "word", "Tajná nabídka", "", "word")
	if w := r.write(r.a.RunID, word.PageID, 1, "text"); w.Code != 200 {
		t.Fatalf("write: %d %s", w.Code, w.Body)
	}
	r.drawn.Comments, r.drawn.Changes = 2, 1
	made := r.pdf(t, word.PageID, "pdf")
	if made.App != craftapps.PDF || made.Version != 1 || made.MadeFrom == nil || made.MadeFrom.PageID != word.PageID || made.MadeFrom.Version != 2 {
		t.Fatalf("%+v", made)
	}
	if len(r.exported) != 1 || !strings.Contains(r.exported[0], `"was"`) {
		t.Fatalf("drawn from %q, want version 2", r.exported)
	}
	for _, want := range []string{`"pages":2`, "Each of 1 pieces of text", "not_compared", "comments (2)", "tracked changes", "saved version 2"} {
		if !strings.Contains(string(made.Stored), want) {
			t.Errorf("stored lacks %q: %s", want, made.Stored)
		}
	}
	if strings.Contains(string(made.Stored), "page header") {
		t.Errorf("claims a header nobody compared: %s", made.Stored)
	}
	if n := r.count(t, `SELECT count(*) FROM pages WHERE id=? AND owner_user_id=? AND private_audience=1 AND folder_id IS NULL AND owner_crew_id IS NULL`, made.PageID, r.a.HumanUserID); n != 1 {
		t.Error("the PDF is not the person's private document")
	}
	if n := r.count(t, `SELECT count(*) FROM page_grants WHERE page_id=?`, made.PageID); n != 0 {
		t.Error("the PDF was shared")
	}
	if n := r.count(t, `SELECT count(*) FROM audit_logs WHERE entity_id=? AND json_extract(metadata,'$.made_from_page_id')=? AND json_extract(metadata,'$.made_from_version')='2' AND metadata NOT LIKE '%Tajná%'`, made.PageID, word.PageID); n != 1 {
		t.Error("the audit does not name the version")
	}
	if n := r.count(t, `SELECT count(*) FROM pages WHERE id=? AND description='Made from version 2 of a Word document.' AND json_extract(spec_json,'$.metadata.description')=description`, made.PageID); n != 1 {
		t.Error("the document does not say what it was made from")
	}

	// Word goes on. The same request is still the PDF of version 2, the list says so.
	if w := r.write(r.a.RunID, word.PageID, 2, "more"); w.Code != 200 {
		t.Fatalf("write: %d %s", w.Code, w.Body)
	}
	again := r.pdf(t, word.PageID, "pdf")
	if !again.Existing || again.PageID != made.PageID || again.MadeFrom == nil || again.MadeFrom.Version != 2 {
		t.Fatalf("again: %+v", again)
	}
	var first, second map[string]any
	if json.Unmarshal(made.Stored, &first) != nil || json.Unmarshal(again.Stored, &second) != nil {
		t.Fatalf("%s\n%s", made.Stored, again.Stored)
	}
	for _, key := range []string{"pages", "checked", "not_compared", "source"} {
		if first[key] == nil || first[key] != second[key] {
			t.Errorf("%s: %v, first %v", key, second[key], first[key])
		}
	}
	if second["comments"] != nil || second["tracked_changes"] != nil || second["repeated"] == nil {
		t.Errorf("a repeat claims to know the comments: %s", again.Stored)
	}
	if n := r.count(t, `SELECT count(*) FROM audit_logs WHERE entity_id=? AND (json_extract(metadata,'$.made_from_check') LIKE '%comments%' OR json_extract(metadata,'$.made_from_check') LIKE '%changes%' OR json_extract(metadata,'$.made_from_check') LIKE '%editing%')`, made.PageID); n != 0 {
		t.Error("the audit says something of the Word document's comments or editor")
	}
	if w := r.tools(r.a.RunID, map[string]any{"op": "documents"}); !strings.Contains(w.Body.String(), `"made_from":{"page_id":"`+word.PageID+`","version":2}`) {
		t.Errorf("documents: %s", w.Body)
	}
	if next := r.pdf(t, word.PageID, "pdf-2"); next.Existing || next.MadeFrom.Version != 3 {
		t.Errorf("a new request: %+v", next)
	}
}

func TestCraftAgentPDFSaysWhatIsMissing(t *testing.T) {
	r := newCraftPDFRig(t)
	word := r.create(t, "word", "Nabídka", "", "word")
	r.text = "Nabídka 1"
	if made := r.pdf(t, word.PageID, "short"); !strings.Contains(string(made.Stored), "1 of 1 pieces") || !strings.Contains(string(made.Stored), "does not mean they are missing") || strings.Contains(string(made.Stored), `"checked"`) {
		t.Errorf("%s", made.Stored)
	}
	before := r.count(t, `SELECT count(*) FROM pages`)
	r.text = ""
	r.refused(t, r.tools(r.a.RunID, r.ask(word.PageID, "empty")), craftagent.ReasonEngine, "")
	if n := r.count(t, `SELECT count(*) FROM pages`); n != before {
		t.Error("an empty PDF was kept")
	}

	r.text = ""
	r.drawn.Text = nil
	if made := r.pdf(t, word.PageID, "no-text"); !strings.Contains(string(made.Stored), "nothing was compared") || strings.Contains(string(made.Stored), `"checked"`) {
		t.Errorf("%s", made.Stored)
	}
	r.text, r.drawn.Text, r.drawn.Pages, r.drawn.Rest = "Nabídka 12", []string{"Nabídka 12"}, true, true
	if made := r.pdf(t, word.PageID, "pages"); !strings.Contains(string(made.Stored), "the page header and the page footer") || !strings.Contains(string(made.Stored), "Other headers and footers") {
		t.Errorf("%s", made.Stored)
	}
	boot, now, err := r.m.human.clock.Now()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, r.db, `INSERT INTO mooring_edit_leases(page_id,workspace_id,actor_id,session_id,generation,boot_id,expires_ns) VALUES(?,?,?,'tab',50,?,?)
 ON CONFLICT(page_id) DO UPDATE SET actor_id=excluded.actor_id,session_id='tab',generation=generation+1,boot_id=excluded.boot_id,expires_ns=excluded.expires_ns`, word.PageID, r.a.WorkspaceID, "user:"+r.a.HumanUserID, boot, int64(now)+int64(time.Hour))
	r.m.human.mu.Lock()
	r.m.human.live = map[string]bool{"tab": true}
	r.m.human.mu.Unlock()
	if made := r.pdf(t, word.PageID, "open"); !strings.Contains(string(made.Stored), "open for editing at that time") {
		t.Errorf("%s", made.Stored)
	}
}

// A repeated request answers with what it made only while both documents may
// still be read.
func TestCraftAgentPDFRepeatNeedsBothDocuments(t *testing.T) {
	for _, lost := range []string{"word", "pdf"} {
		t.Run(lost, func(t *testing.T) {
			r := newCraftPDFRig(t)
			word := r.create(t, "word", "Tajná nabídka", "", "word")
			made := r.pdf(t, word.PageID, "pdf")
			if again := r.pdf(t, word.PageID, "pdf"); !again.Existing || again.PageID != made.PageID {
				t.Fatalf("the repeat does not work at all: %+v", again)
			}
			page := map[string]string{"word": word.PageID, "pdf": made.PageID}[lost]
			mustExec(t, r.db, `UPDATE pages SET owner_user_id=? WHERE id=?`, r.f.rig.adminID, page)
			w := r.tools(r.a.RunID, r.ask(word.PageID, "pdf"))
			r.refused(t, w, craftagent.ReasonNotBound, "")
			for _, told := range []string{made.PageID, "stored", "made_from", "pieces"} {
				if strings.Contains(w.Body.String(), told) {
					t.Errorf("the refusal tells %q: %s", told, w.Body)
				}
			}
			if lost == "word" {
				if w := r.tools(r.a.RunID, map[string]any{"op": "documents"}); !strings.Contains(w.Body.String(), made.PageID) || strings.Contains(w.Body.String(), word.PageID) || strings.Contains(w.Body.String(), "made_from") {
					t.Errorf("documents: %s", w.Body)
				}
			}
		})
	}
}

// Who may see the PDF's row in the audit log, but not the Word document, does
// not learn from it what the PDF was made from.
func TestAuditHidesWhatAPDFWasMadeFrom(t *testing.T) {
	r := newCraftPDFRig(t)
	word := r.create(t, "word", "Tajná nabídka", "", "word")
	made := r.pdf(t, word.PageID, "pdf")
	reader := r.f.rig.adminID
	list := func(role string) string {
		t.Helper()
		mustExec(t, r.db, `UPDATE workspace_members SET role=? WHERE workspace_id=? AND user_id=?`, role, r.a.WorkspaceID, reader)
		w := httptest.NewRecorder()
		NewAuditHandler(r.db, newTestLogger()).List(w, withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/audit?entity_id="+made.PageID, nil), reader, r.a.WorkspaceID, role))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", role, w.Code, w.Body)
		}
		return w.Body.String()
	}
	mustExec(t, r.db, `UPDATE pages SET private_audience=0 WHERE id=?`, made.PageID)
	if got := list("ADMIN"); !strings.Contains(got, made.PageID) || !strings.Contains(got, "sha256") || strings.Contains(got, "made_from") || strings.Contains(got, word.PageID) {
		t.Errorf("a reader without the Word document: %s", got)
	}
	if got := list("OWNER"); !strings.Contains(got, "made_from_check") || !strings.Contains(got, word.PageID) {
		t.Errorf("the workspace owner: %s", got)
	}
	mustExec(t, r.db, `UPDATE pages SET private_audience=0 WHERE id=?`, word.PageID)
	if got := list("ADMIN"); !strings.Contains(got, word.PageID) {
		t.Errorf("a reader of both: %s", got)
	}
	mustExec(t, r.db, `UPDATE audit_logs SET metadata=json_set(metadata,'$.made_from_page_id','gone') WHERE entity_id=?`, made.PageID)
	if got := list("OWNER"); !strings.Contains(got, "sha256") || strings.Contains(got, "made_from") {
		t.Errorf("a Word document that is gone: %s", got)
	}
}

func TestCraftPDFCheckThatFinishedNothing(t *testing.T) {
	for pieces, want := range map[int]string{0: "no text that could be looked for", 7: "did not finish for any of its 7 pieces"} {
		got := string((&craftPDFCheck{Pages: 3, Pieces: pieces}).stored(1))
		if !strings.Contains(got, want) || strings.Contains(got, `"checked"`) || strings.Contains(got, "not_verified") || strings.Contains(got, "not_compared") {
			t.Errorf("%d pieces: %s", pieces, got)
		}
	}
}

func TestCraftAgentPDFNeedsADocumentOfTheRun(t *testing.T) {
	r := newCraftPDFRig(t)
	word := r.create(t, "word", "Nabídka", "", "word")
	other := r.create(t, "pdf", "Leták", "", "other")
	before := r.count(t, `SELECT count(*) FROM pages`)

	// A document that exists but is not the run's answers like one that does not.
	if n := r.count(t, `SELECT count(*) FROM pages WHERE id='word-own'`); n != 1 {
		t.Fatal("no other document, so this proves nothing")
	}
	foreign, missing := r.tools(r.a.RunID, r.ask("word-own", "foreign")), r.tools(r.a.RunID, r.ask("no-such", "missing"))
	r.refused(t, foreign, craftagent.ReasonNotBound, "")
	if foreign.Code != missing.Code || foreign.Body.String() != missing.Body.String() {
		t.Errorf("%d %s\n%d %s", foreign.Code, foreign.Body, missing.Code, missing.Body)
	}
	r.refused(t, r.tools(r.a.RunID, r.ask(other.PageID, "pdf-pdf")), craftagent.ReasonInvalid, "Word document")
	for name, change := range map[string]func(map[string]any){
		"a source too":  func(b map[string]any) { b["source"] = "/crew/shared/a.pdf" },
		"not for a pdf": func(b map[string]any) { b["app"] = "word" },
	} {
		body := r.ask(word.PageID, "bad")
		change(body)
		if w := r.tools(r.a.RunID, body); !strings.Contains(w.Body.String(), craftagent.ReasonInvalid) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if len(r.exported) != 0 {
		t.Errorf("%d documents were drawn for refused requests", len(r.exported))
	}

	// The right to read ends while the PDF is on its way into the store.
	lost := false
	r.saving = func() {
		if !lost {
			lost = true
			mustExec(t, r.db, `UPDATE pages SET owner_user_id=? WHERE id=?`, r.f.rig.adminID, word.PageID)
		}
	}
	r.refused(t, r.tools(r.a.RunID, r.ask(word.PageID, "lost")), craftagent.ReasonNotBound, "")
	if !lost || len(r.exported) != 1 {
		t.Fatal("the right did not end during the save, so this proves nothing")
	}
	if n := r.count(t, `SELECT count(*) FROM pages`); n != before {
		t.Errorf("%d pages, want %d", n, before)
	}
}
