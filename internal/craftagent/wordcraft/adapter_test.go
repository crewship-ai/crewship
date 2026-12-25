//go:build real_craft_engines

package wordcraft

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// testdata/rich.docx carries what the
// adapter must keep: styles, character formats, lists, a merged table, a
// picture, header, footer, comment, tracked change, bookmark, content
// control, permission range, field, footnote and custom XML
// (craft-native/zpravy/wordcraft-exp/mkrich.py).

// realEngine is the engine the real-engine tests run: the WASI module named by
// WORDCRAFT_AGENT_TEST_WASM (the build Crewship runs, in wazero as the server
// runs it), else the native wordcraft-cli named by WORDCRAFT_AGENT_TEST_CLI.
func realEngine(t *testing.T) craftengine.Engine {
	t.Helper()
	if path := os.Getenv("WORDCRAFT_AGENT_TEST_WASM"); path != "" {
		module, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		e, err := craftengine.NewWASM(App, module, "", craftengine.Limits{Timeout: 5 * time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	path := os.Getenv("WORDCRAFT_AGENT_TEST_CLI")
	if path == "" {
		t.Fatal("set WORDCRAFT_AGENT_TEST_WASM or WORDCRAFT_AGENT_TEST_CLI")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return execEngine{path: path, sha: hex.EncodeToString(sum[:])}
}

// convert runs the engine's own `convert` (the import and export Crewship uses).
func convert(t *testing.T, e craftengine.Engine, in []byte, from, to string) []byte {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in."+from), in, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	root := e.Root(dir)
	if err := e.Run(context.Background(), dir, []string{"convert", root + "/in." + from, root + "/out." + to}, &out, &errOut); err != nil {
		t.Fatalf("convert: %v %s", err, errOut.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "out."+to))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func native(t *testing.T, e craftengine.Engine, name string, includeExtension bool) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	// The negative test uses the original fixture with an unsupported XML
	// extension. Build the editable fixture before import so every write still
	// sees the engine's full, unmodified loss report.
	if name == "rich.docx" && !includeExtension {
		r, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		for _, f := range r.File {
			if f.Name != "word/document.xml" {
				if err := w.Copy(f); err != nil {
					t.Fatal(err)
				}
				continue
			}
			input, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			doc, err := io.ReadAll(input)
			input.Close()
			if err != nil {
				t.Fatal(err)
			}
			clean := strings.NewReplacer(` xmlns:zz="urn:x-zz"`, "", `mc:Ignorable="w14 wp14 zz"`, `mc:Ignorable="w14 wp14"`, ` zz:mark="ZZATTR-MARK"`, "", `<zz:note>ZZELEM-MARK</zz:note>`, "").Replace(string(doc))
			dst, err := w.Create(f.Name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(dst, clean); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		raw = buf.Bytes()
	}
	// As Crewship imports it: with or without the engine's import-loss record.
	out, err := mooring.ImportWordDocument(context.Background(), e, raw, "docx")
	if err != nil {
		t.Fatalf("import %s: %v", name, err)
	}
	return out
}

type harness struct {
	svc    *craftagent.Service
	store  *craftagenttest.Store
	leases *craftagenttest.Leases
	note   *craftagenttest.Notifier
	a      *Adapter
	b      craftagent.Binding
	e      craftengine.Engine
	n      int
}

func newHarness(t *testing.T, sample string) *harness {
	return newHarnessFrom(t, sample, false)
}

func newHarnessFrom(t *testing.T, sample string, includeExtension bool) *harness {
	e := realEngine(t)
	first := native(t, e, sample, includeExtension)
	svc, st, le, no, _ := craftagenttest.Service(App, first)
	h := &harness{svc: svc, store: st, leases: le, note: no, e: e}
	h.a = &Adapter{
		Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) { return e, nil },
		Load: func(ctx context.Context, _ craftagent.Document) ([]byte, error) {
			_, b, err := st.Head(ctx, craftagent.Binding{})
			return b, err
		},
	}
	h.b = craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "riley", CrewID: "c", RunID: "run", ChatID: "ch", MessageID: "m",
		Source: craftagent.SourceAttached, Write: true, ConsentVersion: 1,
		Document: craftagent.Document{WorkspaceID: "ws", PageID: "p1", App: App, Format: "docx", Name: sample, Head: 1}}
	return h
}

func (h *harness) head() (int64, []byte) {
	v, b, _ := h.store.Head(context.Background(), craftagent.Binding{})
	return v, b
}

func (h *harness) call(tool string, params any) craftagent.Outcome {
	raw, _ := json.Marshal(params)
	v, _ := h.head()
	h.n++
	return h.svc.Call(context.Background(), h.a, h.b, craftagent.Call{Tool: tool, Params: raw, BaseVersion: v, RequestID: "r-" + tool + "-" + string(rune('a'+h.n))})
}

type readBlock struct {
	Index int    `json:"index"`
	Type  string `json:"type"`
	Style string `json:"style"`
	Text  string `json:"text"`
}

func (h *harness) read(t *testing.T) []readBlock {
	t.Helper()
	out := h.svc.Call(context.Background(), h.a, h.b, craftagent.Call{Tool: "read_document"})
	if out.Status != craftagent.StatusRead {
		t.Fatalf("read: %+v", out.Refusal)
	}
	var r struct{ Blocks []readBlock }
	if err := json.Unmarshal(out.Result, &r); err != nil {
		t.Fatal(err)
	}
	return r.Blocks
}

func find(blocks []readBlock, prefix string) int {
	for _, b := range blocks {
		if strings.HasPrefix(b.Text, prefix) {
			return b.Index
		}
	}
	return -1
}

// docxParts exports the head through the engine and returns its parts.
func (h *harness) docxParts(t *testing.T) map[string]string {
	t.Helper()
	_, b := h.head()
	out := convert(t, h.e, b, "json", "docx")
	z, err := zip.NewReader(bytes.NewReader(out), int64(len(out)))
	if err != nil {
		t.Fatal(err)
	}
	parts := map[string]string{}
	for _, f := range z.File {
		r, _ := f.Open()
		data, _ := io.ReadAll(r)
		r.Close()
		parts[f.Name] = string(data)
	}
	return parts
}

func mustSave(t *testing.T, out craftagent.Outcome) {
	t.Helper()
	if out.Status != craftagent.StatusSaved {
		t.Fatalf("%s: %s %+v", out.Tool, out.Status, out.Refusal)
	}
	if out.Editor == nil || out.Editor.Mode != craftagent.HandoffLease || len(out.Editor.Commands) != 0 {
		t.Fatalf("%s: editor hand-off %+v", out.Tool, out.Editor)
	}
}

func TestCatalogOffersEveryWordToolTheEngineHas(t *testing.T) {
	h := newHarness(t, "project-brief.docx")
	c, err := h.svc.Catalog(context.Background(), h.a, h.b)
	if err != nil {
		t.Fatal(err)
	}
	for _, pt := range craftagent.MustPolicy(App).Tools {
		tool, ok := c.Find(pt.Name)
		if !ok {
			t.Errorf("%s not offered: %+v", pt.Name, c.Withheld)
			continue
		}
		if len(tool.InputSchema) == 0 || !json.Valid(tool.InputSchema) {
			t.Errorf("%s has no schema", pt.Name)
		}
	}
	if c.Handoff != craftagent.HandoffLease {
		t.Fatalf("handoff %s", c.Handoff)
	}
	h.b.Document.Format = "doc"
	c, _ = h.svc.Catalog(context.Background(), h.a, h.b)
	for _, tool := range c.Tools {
		if tool.Access == craftagent.AccessWrite {
			t.Fatalf("write tool %s offered for a .doc", tool.Name)
		}
	}
}

// The QA reference scenario: "Přeformuluj druhý odstavec" on project-brief.docx.
func TestRewriteTheSecondParagraphOfTheProjectBrief(t *testing.T) {
	h := newHarness(t, "project-brief.docx")
	blocks := h.read(t)
	if len(blocks) != 5 || blocks[1].Text != "This sample Word document was attached to the chat to try WordCraft." {
		t.Fatalf("blocks %+v", blocks)
	}
	const text = "We attached this sample document to the chat so the team can try WordCraft."
	out := h.call("rewrite_paragraph", map[string]any{"paragraph": 1, "text": text, "expect": blocks[1].Text})
	mustSave(t, out)
	if out.Version != 2 || out.BaseVersion != 1 || len(out.Changes) != 1 || out.Changes[0].Target != "p:1" {
		t.Fatalf("%+v", out)
	}
	after := h.read(t)
	for i := range blocks {
		want := blocks[i]
		if i == 1 {
			want.Text = text
		}
		if after[i] != want {
			t.Fatalf("block %d: %+v, want %+v", i, after[i], want)
		}
	}
	doc := h.docxParts(t)["word/document.xml"]
	if !strings.Contains(doc, text) || strings.Contains(doc, "This sample Word document") || !strings.Contains(doc, `<w:pStyle w:val="Heading1"/>`) {
		t.Fatalf("export: %s", doc)
	}
	if len(h.note.Events) != 1 || h.note.Events[0].Mode != craftagent.HandoffLease {
		t.Fatalf("editor events %+v", h.note.Events)
	}
	// The same request again: the first answer, nothing new written.
	raw, _ := json.Marshal(map[string]any{"paragraph": 1, "text": text})
	again := h.svc.Call(context.Background(), h.a, h.b, craftagent.Call{Tool: "rewrite_paragraph", Params: raw, BaseVersion: 1, RequestID: "fixed"})
	again2 := h.svc.Call(context.Background(), h.a, h.b, craftagent.Call{Tool: "rewrite_paragraph", Params: raw, BaseVersion: 1, RequestID: "fixed"})
	if again.Refusal == nil || again.Refusal.Reason != craftagent.ReasonVersionMoved || again2.Refusal == nil {
		t.Fatalf("a write over an old base: %+v / %+v", again, again2)
	}
}

func TestEveryWriteToolKeepsTheRestOfARichDocument(t *testing.T) {
	h := newHarness(t, "rich.docx")
	blocks := h.read(t)
	second, keep, goals := find(blocks, "Second paragraph"), find(blocks, "Keep chat"), find(blocks, "Goals")
	if second < 0 || keep < 0 || goals < 0 {
		t.Fatalf("blocks %+v", blocks)
	}
	mustSave(t, h.call("replace_text", map[string]any{"find": "Bullet two", "replace": "Bullet 2"}))
	mustSave(t, h.call("set_paragraph_style", map[string]any{"paragraph": keep, "style": "Heading 2"}))
	mustSave(t, h.call("format_text", map[string]any{"paragraph": keep, "text": "chat", "occurrence": 2, "bold": true}))
	mustSave(t, h.call("set_list", map[string]any{"paragraph": goals, "kind": "numbered"}))
	mustSave(t, h.call("insert_paragraph", map[string]any{"after": keep, "text": "INSERTED paragraph", "style": "Normal"}))
	mustSave(t, h.call("insert_table", map[string]any{"after": keep + 1, "rows": [][]string{{"Month", "Cases"}, {"January", "12"}}, "header": true}))
	mustSave(t, h.call("rewrite_paragraph", map[string]any{"paragraph": keep + 1, "text": "REWRITTEN inserted paragraph"}))

	after := h.read(t)
	if after[keep].Style != "Heading2" || after[keep+1].Text != "REWRITTEN inserted paragraph" || after[keep+2].Type != "table" || find(after, "Bullet 2") < 0 {
		t.Fatalf("after %+v", after)
	}
	parts := h.docxParts(t)
	doc := parts["word/document.xml"]
	for name, want := range map[string]string{
		"bold run kept":          "BOLD-RUN",
		"tracked insertion kept": "INSERTED-MARK",
		"bookmark kept":          "BM_MARK",
		"content control kept":   "SDT-ALIAS",
		"permission kept":        "w:permStart",
		"field kept":             "AUTHOR",
		"footnote ref kept":      "w:footnoteReference",
		"merged cell kept":       "w:gridSpan",
		"picture kept":           "a:blip",
		"new table":              "January",
		"new bold":               "<w:b/>",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("%s: %q missing from document.xml", name, want)
		}
	}
	for part, want := range map[string]string{
		"word/header1.xml":    "HEADER-MARK",
		"word/footer1.xml":    "FOOTER-MARK",
		"word/comments.xml":   "COMMENT-MARK",
		"word/footnotes.xml":  "FOOTNOTE-MARK",
		"customXml/item9.xml": "CUSTOMXML-MARK",
	} {
		if !strings.Contains(parts[part], want) {
			t.Errorf("%s lost %s", part, want)
		}
	}
	if _, ok := parts["word/media/image1.png"]; !ok {
		t.Error("picture part lost")
	}
}

// Saved as a .docx and opened again, the document differs from the untouched one
// in the named paragraph's page setting alone. Undo brings the bytes back.
func TestStartOnNewPageSurvivesSavingAndChangesNothingElse(t *testing.T) {
	h := newHarness(t, "rich.docx")
	reopen := func(document []byte) ([]map[string]any, map[string]string) {
		t.Helper()
		file, err := mooring.ExportWordDocument(t.Context(), h.e, document)
		if err != nil {
			t.Fatal(err)
		}
		z, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
		if err != nil {
			t.Fatal(err)
		}
		parts := map[string]string{}
		for _, f := range z.File {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(r)
			r.Close()
			if err != nil {
				t.Fatal(err)
			}
			parts[f.Name] = string(data)
		}
		again, err := mooring.ImportWordDocument(t.Context(), h.e, file, "docx")
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			Body []map[string]any `json:"body"`
		}
		if err := json.Unmarshal(again, &d); err != nil {
			t.Fatal(err)
		}
		return d.Body, parts
	}
	_, original := h.head()
	wantBody, wantParts := reopen(original)
	blocks := h.read(t)
	table := -1
	for _, b := range blocks {
		if b.Type == "table" {
			table = b.Index
		}
	}
	marker := regexp.MustCompile(`<w:pageBreakBefore[^>]*/>`)
	if table < 0 || marker.MatchString(wantParts["word/document.xml"]) {
		t.Fatalf("fixture: table %d", table)
	}

	for name, at := range map[string]int{"the first paragraph": 0, "a heading": find(blocks, "Goals"), "the paragraph after a table": table + 1} {
		if at < 0 {
			t.Fatalf("%s is not in the fixture", name)
		}
		mustSave(t, h.call("start_on_new_page", map[string]any{"paragraph": at}))
		version, changed := h.head()
		if out := h.call("start_on_new_page", map[string]any{"paragraph": at}); out.Status != craftagent.StatusUnchanged {
			t.Errorf("%s, asked twice: %s %+v", name, out.Status, out.Refusal)
		}
		gotBody, gotParts := reopen(changed)
		if len(gotBody) != len(wantBody) {
			t.Fatalf("%s: %d blocks, want %d", name, len(gotBody), len(wantBody))
		}
		props, _ := gotBody[at]["props"].(map[string]any)
		if props["pageBreakBefore"] != true {
			t.Errorf("%s does not start on a new page after opening again: %v", name, props)
		}
		delete(props, "pageBreakBefore")
		if len(props) == 0 {
			delete(gotBody[at], "props")
		}
		for i := range wantBody {
			if want, _ := wantBody[i]["props"].(map[string]any); len(want) == 0 {
				delete(wantBody[i], "props")
			}
			if !equalAny(gotBody[i], wantBody[i]) {
				t.Errorf("%s: block %d changed", name, i)
			}
		}
		if n := len(marker.FindAllString(gotParts["word/document.xml"], -1)); n != 1 {
			t.Errorf("%s: %d page settings in the file, want 1", name, n)
		}
		if len(gotParts) != len(wantParts) {
			t.Errorf("%s: %d parts, want %d", name, len(gotParts), len(wantParts))
		}
		for part, want := range wantParts {
			if part != "word/document.xml" && part != "docProps/core.xml" && part != "docProps/app.xml" && gotParts[part] != want {
				t.Errorf("%s: %s changed", name, part)
			}
		}

		if out := h.svc.Undo(t.Context(), h.a, h.b, version, "undo-"+string(rune('a'+h.n))); out.Status != craftagent.StatusSaved {
			t.Fatalf("undo %s: %s %+v", name, out.Status, out.Refusal)
		}
		if _, now := h.head(); !bytes.Equal(now, original) {
			t.Fatalf("undo of %s did not bring the document back", name)
		}
	}

	// Taking it off is a change of its own and lasts too.
	goals := find(blocks, "Goals")
	mustSave(t, h.call("start_on_new_page", map[string]any{"paragraph": goals}))
	mustSave(t, h.call("start_on_new_page", map[string]any{"paragraph": goals, "enabled": false}))
	version, off := h.head()
	body, _ := reopen(off)
	if props, _ := body[goals]["props"].(map[string]any); props["pageBreakBefore"] == true {
		t.Error("the heading still starts on a new page")
	}

	// A table's paragraphs have no index of their own: nothing is written.
	if out := h.call("start_on_new_page", map[string]any{"paragraph": table}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
		t.Errorf("in a table: %s %+v", out.Status, out.Refusal)
	}
	if now, _ := h.head(); now != version {
		t.Errorf("the refused call saved version %d", now)
	}
}

// One call drafts a section; opened again as a .docx it is there as asked, the
// rest of the document is as it was, and one undo takes all of it back.
func TestInsertBlocksDraftsASectionInOneVersion(t *testing.T) {
	h := newHarness(t, "rich.docx")
	reopen := func(document []byte) []json.RawMessage {
		t.Helper()
		file, err := mooring.ExportWordDocument(t.Context(), h.e, document)
		if err != nil {
			t.Fatal(err)
		}
		again, err := mooring.ImportWordDocument(t.Context(), h.e, file, "docx")
		if err != nil {
			t.Fatal(err)
		}
		m, err := parseModel(again)
		if err != nil {
			t.Fatal(err)
		}
		var body []json.RawMessage
		if err := json.Unmarshal(m.top["body"], &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	_, original := h.head()
	before := reopen(original)
	blocks := h.read(t)
	request := []map[string]any{
		{"text": "teh scope -- \"as is\" (c)", "style": "Nadpis 1", "new_page": true},
		{"text": "první odstavec teh", "align": "center"},
		{"items": []string{"jedna teh", "dvě", "tři"}, "numbered": true},
		{"text": "mezi"},
		{"items": []string{"čtyři", "pět"}, "numbered": true},
		{"items": []string{"odrážka"}},
		{"rows": [][]string{{"Měsíc", "teh"}, {"leden", ""}}, "header": true},
		{"text": "konec"},
	}
	want := []string{"teh scope -- \"as is\" (c)", "první odstavec teh", "jedna teh", "dvě", "tři", "mezi", "čtyři", "pět", "odrážka", "", "konec"}
	for name, after := range map[string]int{
		"the first paragraph": 0,
		"a heading":           find(blocks, "Goals"),
		"a list item":         find(blocks, "Number one"),
		"a commented text":    find(blocks, "Commented paragraph"),
		"the last paragraph":  len(blocks) - 1,
	} {
		out := h.call("insert_blocks", map[string]any{"after": after, "blocks": request})
		if out.Status != craftagent.StatusSaved {
			t.Errorf("after %s: %s %+v", name, out.Status, out.Refusal)
			continue
		}
		version, changed := h.head()
		got := reopen(changed)
		var stored struct{ First, Last int }
		if err := json.Unmarshal(out.Stored, &stored); err != nil || stored.First != after+1 || stored.Last != after+len(want) {
			t.Errorf("after %s: stored %s (%v)", name, out.Stored, err)
		}
		if len(got) != len(before)+len(want) {
			t.Fatalf("after %s: %d blocks, want %d", name, len(got), len(before)+len(want))
		}
		for i := range before {
			j := i
			if i > after {
				j += len(want)
			}
			if !equalJSON(before[i], got[j]) && !sameButMark(before[i], got[j]) {
				t.Errorf("after %s: block %d changed", name, i)
			}
		}
		for i, text := range want {
			var b block
			if err := json.Unmarshal(got[after+1+i], &b); err != nil || b.Text != text {
				t.Errorf("after %s: block %d is %q, want %q (%v)", name, i, b.Text, text, err)
			}
		}
		if out := h.svc.Undo(t.Context(), h.a, h.b, version, "undo-"+string(rune('a'+h.n))); out.Status != craftagent.StatusSaved {
			t.Fatalf("undo: %s %+v", out.Status, out.Refusal)
		}
		if _, now := h.head(); !bytes.Equal(now, original) {
			t.Fatalf("undo after %s did not bring the document back", name)
		}
	}
}

// In an empty document the first block takes the empty paragraph's place.
func TestInsertBlocksFillsAnEmptyDocument(t *testing.T) {
	h := newHarness(t, "project-brief.docx")
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if err := h.e.Run(t.Context(), dir, []string{"run", "--save", h.e.Root(dir) + "/new.docx"}, &out, &errOut); err != nil {
		t.Fatal(err, errOut.String())
	}
	file, err := os.ReadFile(filepath.Join(dir, "new.docx"))
	if err != nil {
		t.Fatal(err)
	}
	empty, err := mooring.ImportWordDocument(t.Context(), h.e, file, "docx")
	if err != nil {
		t.Fatal(err)
	}
	h.b.ConsentVersion = h.store.HumanSave(empty)
	for name, c := range map[string]struct {
		blocks []map[string]any
		types  string
	}{
		"a contract":    {[]map[string]any{{"text": "Smlouva o dílo", "style": "Název"}, {"text": "Úvod"}, {"text": "Předmět", "style": "Heading 1"}, {"text": "Cena", "style": "Heading 1", "new_page": true}}, "Title Normal Heading1 Heading1"},
		"a table first": {[]map[string]any{{"rows": [][]string{{"a", "b"}}}, {"text": "x"}}, "GridTable1Light Normal"},
		"a table alone": {[]map[string]any{{"rows": [][]string{{"a", "b"}}}}, "GridTable1Light Normal"},
		"a list":        {[]map[string]any{{"items": []string{"a", "b"}}}, "ListParagraph ListParagraph"},
	} {
		mustSave(t, h.call("insert_blocks", map[string]any{"after": 0, "blocks": c.blocks}))
		var styles []string
		for _, b := range h.read(t) {
			styles = append(styles, b.Style)
		}
		if got := strings.Join(styles, " "); got != c.types {
			t.Errorf("%s: %s, want %s", name, got, c.types)
		}
		version, _ := h.head()
		if out := h.svc.Undo(t.Context(), h.a, h.b, version, "undo-"+string(rune('a'+h.n))); out.Status != craftagent.StatusSaved {
			t.Fatalf("undo: %s %+v", out.Status, out.Refusal)
		}
	}
}

// The page's header, footer and number, aligned columns and the space below a table, through the engine and
// its own .docx.
func TestInsertBlocksWritesAnInvoiceWithItsPage(t *testing.T) {
	h := newHarness(t, "project-brief.docx")
	_, blank, _ := craftapps.Blank(App)
	empty, err := mooring.ImportWordDocument(t.Context(), h.e, blank, "docx")
	if err != nil {
		t.Fatal(err)
	}
	h.b.ConsentVersion = h.store.HumanSave(empty)
	mustSave(t, h.call("insert_blocks", map[string]any{"after": 0, "page_header": "Příklad s. r. o.", "page_footer": "Děkujeme", "page_number": "right", "blocks": []map[string]any{
		{"text": "Faktura", "style": "Title"},
		{"rows": [][]string{{"Položka", "Cena"}, {"Práce", "1 200 Kč"}, {"Celkem", "1 200 Kč"}}, "header": true, "columns": []string{"left", "right"}},
		{"items": []string{"Převodem", "Do 14 dnů"}},
		{"rows": [][]string{{"x"}}}, {"text": "Konec"}, {"text": "Opravdu"}}}))
	_, saved := h.head()
	var got struct {
		Body []struct {
			Text  string `json:"text"`
			Props struct {
				Before *float64 `json:"spaceBefore"`
			} `json:"props"`
		} `json:"body"`
	}
	if err := json.Unmarshal(saved, &got); err != nil {
		t.Fatal(err)
	}
	for i, want := range map[int]float64{2: 12, 3: 0, 5: 12} {
		if b := got.Body[i].Props.Before; b == nil || *b != want {
			t.Errorf("%q: space before %v, want %v", got.Body[i].Text, b, want)
		}
	}
	parts := h.docxParts(t)
	all := ""
	for name, part := range parts {
		if strings.Contains(name, "header") || strings.Contains(name, "footer") {
			all += part
		}
	}
	if !strings.Contains(all, "Příklad s. r. o.") || !strings.Contains(all, "Děkujeme") || !strings.Contains(all, "PAGE") {
		t.Errorf("the file has no such header and footer: %s", all)
	}
	if out := h.call("insert_blocks", map[string]any{"after": 0, "blocks": []any{}, "page_header": "Jiné"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
		t.Errorf("a second header: %+v", out)
	}
}

// AutoCorrect would rewrite the end of the person's paragraph and what the
// agent sends; an unknown style is refused with the styles there are.
func TestWritesKeepTheTextAndNameTheStyles(t *testing.T) {
	h := newHarness(t, "project-brief.docx")
	mustSave(t, h.call("rewrite_paragraph", map[string]any{"paragraph": 0, "text": "kotva teh"}))
	mustSave(t, h.call("insert_paragraph", map[string]any{"after": 0, "text": "i teh", "style": "Normální"}))
	mustSave(t, h.call("insert_paragraph", map[string]any{"after": 1, "text": "dál"}))
	if b := h.read(t); b[0].Text != "kotva teh" || b[1].Text != "i teh" || b[1].Style != "Normal" {
		t.Errorf("%+v", b[:3])
	}
	version, _ := h.head()
	for tool, params := range map[string]any{
		"set_paragraph_style": map[string]any{"paragraph": 0, "style": "Můj styl"},
		"insert_paragraph":    map[string]any{"after": 0, "text": "x", "style": "Můj styl"},
		"insert_blocks":       map[string]any{"after": 0, "blocks": []any{map[string]any{"text": "x", "style": "Můj styl"}}},
	} {
		out := h.call(tool, params)
		if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
			t.Errorf("%s: %s %+v", tool, out.Status, out.Refusal)
			continue
		}
		if detail, _ := json.Marshal(out.Refusal.Detail); !strings.Contains(string(detail), "Můj styl") || !strings.Contains(string(detail), `"Title"`) {
			t.Errorf("%s: %s", tool, detail)
		}
	}
	if now, _ := h.head(); now != version {
		t.Errorf("a refused call saved version %d", now)
	}
}

// The engine writes "off" out, for a paragraph that never had the setting and for
// one whose style turns it on, and the .docx keeps it.
func TestStartOnNewPageCanBeTurnedOffWhereItWasNeverSet(t *testing.T) {
	for name, byStyle := range map[string]bool{"never set": false, "set by the style": true} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "rich.docx")
			if byStyle {
				_, document := h.head()
				var d map[string]any
				numbers := json.NewDecoder(bytes.NewReader(document))
				numbers.UseNumber() // as the engine writes them
				if err := numbers.Decode(&d); err != nil {
					t.Fatal(err)
				}
				changed := 0
				for _, s := range d["styles"].(map[string]any)["styles"].([]any) {
					if style := s.(map[string]any); style["id"] == "Heading2" {
						style["para"].(map[string]any)["pageBreakBefore"] = true
						changed++
					}
				}
				if changed != 1 {
					t.Fatalf("fixture: %d styles changed", changed)
				}
				h.b.ConsentVersion = h.store.HumanSave(mustJSON(t, d))
			}
			goals := find(h.read(t), "Goals")
			mustSave(t, h.call("start_on_new_page", map[string]any{"paragraph": goals, "enabled": false}))
			_, saved := h.head()
			file, err := mooring.ExportWordDocument(t.Context(), h.e, saved)
			if err != nil {
				t.Fatal(err)
			}
			again, err := mooring.ImportWordDocument(t.Context(), h.e, file, "docx")
			if err != nil {
				t.Fatal(err)
			}
			for state, document := range map[string][]byte{"saved": saved, "opened again": again} {
				var d struct {
					Body []struct{ Props map[string]any }
				}
				if err := json.Unmarshal(document, &d); err != nil {
					t.Fatal(err)
				}
				if got, ok := d.Body[goals].Props["pageBreakBefore"]; !ok || got != false {
					t.Errorf("%s: %v, want an explicit false", state, d.Body[goals].Props)
				}
			}
		})
	}
}

func TestWritesThatWouldLoseOrMisplaceAreRefused(t *testing.T) {
	h := newHarness(t, "rich.docx")
	blocks := h.read(t)
	commented, table := find(blocks, "Commented paragraph"), -1
	for _, b := range blocks {
		if b.Type == "table" {
			table = b.Index
		}
	}
	for name, c := range map[string]struct {
		tool   string
		params any
		reason string
	}{
		"rewrite over a comment":   {"rewrite_paragraph", map[string]any{"paragraph": commented, "text": "x"}, craftagent.ReasonInvalid},
		"rewrite a tracked change": {"rewrite_paragraph", map[string]any{"paragraph": 0, "text": "x"}, craftagent.ReasonInvalid},
		"past the end":             {"set_paragraph_style", map[string]any{"paragraph": 999, "style": "Normal"}, craftagent.ReasonInvalid},
		"a table is no paragraph":  {"insert_paragraph", map[string]any{"after": table, "text": "x"}, craftagent.ReasonInvalid},
		"stale expectation":        {"rewrite_paragraph", map[string]any{"paragraph": 2, "text": "x", "expect": "other"}, craftagent.ReasonVersionMoved},
		"unknown param":            {"replace_text", map[string]any{"find": "a", "replace": "b", "regex": true}, craftagent.ReasonInvalid},
		"a new line":               {"rewrite_paragraph", map[string]any{"paragraph": 2, "text": "a\nb"}, craftagent.ReasonInvalid},
		"no format named":          {"format_text", map[string]any{"paragraph": 2}, craftagent.ReasonInvalid},
		"ragged table":             {"insert_table", map[string]any{"after": 2, "rows": [][]string{{"a", "b"}, {"c"}}}, craftagent.ReasonInvalid},
	} {
		out := h.call(c.tool, c.params)
		if out.Refusal == nil || out.Refusal.Reason != c.reason {
			t.Errorf("%s: %s %+v", name, out.Status, out.Refusal)
		}
	}
	if v, _ := h.head(); v != 1 {
		t.Fatalf("a refused write saved version %d", v)
	}
	// The way the refused rewrite points to works and keeps the comment.
	if out := h.call("replace_text", map[string]any{"find": "Commented", "replace": "Reviewed", "match_case": true}); out.Status != craftagent.StatusSaved {
		t.Fatalf("%s %+v", out.Status, out.Refusal)
	}
	// Nothing matched: no version.
	if out := h.call("replace_text", map[string]any{"find": "no such text anywhere", "replace": "x"}); out.Status != craftagent.StatusUnchanged {
		t.Fatalf("%+v", out)
	}
}

// Lease hand-off: while the person holds the edit lease the agent gets
// holder_human and nothing is written; a version the person saved after the
// agent read is version_moved.
func TestTheAgentNeverWritesOverThePerson(t *testing.T) {
	h := newHarness(t, "project-brief.docx")
	h.leases.HumanHolds = true
	if out := h.call("rewrite_paragraph", map[string]any{"paragraph": 1, "text": "x"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonHolderHuman {
		t.Fatalf("%+v", out)
	}
	h.leases.HumanHolds = false
	_, base := h.head()
	h.store.HumanSave(base)
	raw, _ := json.Marshal(map[string]any{"paragraph": 1, "text": "x"})
	out := h.svc.Call(context.Background(), h.a, h.b, craftagent.Call{Tool: "rewrite_paragraph", Params: raw, BaseVersion: 1, RequestID: "old"})
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonVersionMoved {
		t.Fatalf("%+v", out)
	}
	if out := h.call("rewrite_paragraph", map[string]any{"paragraph": 1, "text": "x"}); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConsentStale {
		t.Fatalf("a write after the person changed the document past the consent: %+v", out)
	}
}

// The engine's own import of rich.docx records the ignorable markup it can't
// keep (urn:x-zz) and warns about it; Crewship's import takes exactly that,
// and the agent then refuses to write the document and says why.
func TestTheImportRecordsIgnorableMarkupAndTheAgentWontWriteIt(t *testing.T) {
	e := realEngine(t)
	raw, err := os.ReadFile(filepath.Join("testdata", "rich.docx"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := mooring.ImportWordDocument(t.Context(), e, raw, "docx")
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	dropped, err := mooring.WordImportDropped(first)
	if err != nil || len(dropped) != 1 || dropped[0].Part != "word/document.xml" || strings.Join(dropped[0].Namespaces, " ") != "urn:x-zz" {
		t.Fatalf("recorded %+v %v", dropped, err)
	}
	// The record passes the store's validation, on an engine that keeps it
	// and on one that does not know it (the stored bytes keep it).
	if err := (mooring.NativeCLIValidator{Application: App, Engine: e}).Validate(t.Context(), first); err != nil {
		t.Fatalf("validation: %v", err)
	}
	// The project brief imports whole: nothing recorded.
	brief, _ := os.ReadFile(filepath.Join("testdata", "project-brief.docx"))
	if n, err := mooring.ImportWordDocument(t.Context(), e, brief, "docx"); err != nil {
		t.Fatal(err)
	} else if d, _ := mooring.WordImportDropped(n); len(d) != 0 {
		t.Fatalf("brief recorded %+v", d)
	}
	h := newHarnessFrom(t, "rich.docx", true)
	out := h.call("replace_text", map[string]any{"find": "Rich", "replace": "Plain"})
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity {
		t.Fatalf("%s %+v", out.Status, out.Refusal)
	}
	if v, _ := h.head(); v != 1 {
		t.Fatalf("saved version %d", v)
	}
	read := h.svc.Call(context.Background(), h.a, h.b, craftagent.Call{Tool: "read_document"})
	if read.Status != craftagent.StatusRead || !strings.Contains(string(read.Result), `"writable":false`) {
		t.Fatalf("read %s %s", read.Status, read.Result)
	}
}

// QA's reference scenario „Přeformuluj druhý odstavec a zachovej jeho
// formátování.“ on testdata/formatted-brief.docx (craft-native/qa-samples):
// the second paragraph mixes plain, bold and italic coloured Georgia runs. The
// agent reads the runs and rewrites each one in place through the full
// craftagent.Service path; every run keeps its formatting, the other
// paragraphs and every other .docx part are unchanged, and the exported file
// reopens with the same runs. With WORDCRAFT_EVIDENCE_DIR set, the before and
// after are written there.
func TestRewriteTheSecondParagraphKeepingItsFormatting(t *testing.T) {
	h := newHarness(t, "formatted-brief.docx")
	_, before := h.head()
	beforeParts := h.docxParts(t)

	read := h.svc.Call(context.Background(), h.a, h.b, craftagent.Call{Tool: "read_document"})
	if read.Status != craftagent.StatusRead {
		t.Fatalf("read %+v", read.Refusal)
	}
	var r struct {
		Blocks []struct {
			Index int
			Text  string
			Runs  []struct {
				Text   string
				Format map[string]any
			}
		}
	}
	if err := json.Unmarshal(read.Result, &r); err != nil {
		t.Fatal(err)
	}
	// "The second paragraph": the first one after the heading.
	second := r.Blocks[1]
	if second.Index != 1 || !strings.HasPrefix(second.Text, "The pilot runs in") || len(second.Runs) != 5 {
		t.Fatalf("second paragraph as read: %+v", second)
	}
	if second.Runs[1].Format["bold"] != true || second.Runs[3].Format["italic"] != true {
		t.Fatalf("runs as read: %+v", second.Runs)
	}
	newRuns := []string{"From March the pilot covers ", "three regional offices", ", and ", "each team lead sends a weekly report", "."}
	out := h.call("rewrite_paragraph", map[string]any{"paragraph": 1, "runs": newRuns, "expect": second.Text})
	mustSave(t, out)
	v, after := h.head()
	if v != 2 {
		t.Fatalf("version %d", v)
	}

	type run struct {
		Len   int            `json:"len"`
		Props map[string]any `json:"props"`
	}
	type para struct {
		Text string `json:"text"`
		Runs []run  `json:"runs"`
	}
	body := func(raw []byte) []json.RawMessage {
		var d struct{ Body []json.RawMessage }
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		return d.Body
	}
	paraOf := func(raw json.RawMessage) para {
		var p para
		_ = json.Unmarshal(raw, &p)
		return p
	}
	b0, b1 := body(before), body(after)
	was, now := paraOf(b0[1]), paraOf(b1[1])
	if now.Text != strings.Join(newRuns, "") || len(now.Runs) != len(was.Runs) {
		t.Fatalf("after: %+v", now)
	}
	for k := range was.Runs {
		if now.Runs[k].Len != len(newRuns[k]) || !equalAny(was.Runs[k].Props, now.Runs[k].Props) {
			t.Fatalf("run %d: before %+v after %+v", k, was.Runs[k], now.Runs[k])
		}
	}
	// Every other paragraph unchanged.
	if len(b0) != len(b1) {
		t.Fatalf("blocks %d -> %d", len(b0), len(b1))
	}
	for i := range b0 {
		if i != 1 && !equalJSON(b0[i], b1[i]) {
			t.Fatalf("block %d changed", i)
		}
	}
	// Every .docx part but the body and the core properties (revision, modified)
	// is byte-equal; the extended properties too, but for the word and character
	// counts the engine recomputes.
	afterParts := h.docxParts(t)
	counts := regexp.MustCompile(`<(Words|Characters|CharactersWithSpaces|Lines|Paragraphs|Pages)>[0-9]+</[A-Za-z]+>`)
	for name, data := range beforeParts {
		if name == "word/document.xml" || name == "docProps/core.xml" {
			continue
		}
		if name == "docProps/app.xml" {
			data, afterParts[name] = counts.ReplaceAllString(data, ""), counts.ReplaceAllString(afterParts[name], "")
		}
		if afterParts[name] != data {
			t.Errorf("part %s changed", name)
		}
	}
	if len(afterParts) != len(beforeParts) {
		t.Errorf("parts %d -> %d", len(beforeParts), len(afterParts))
	}
	// Reopened from the exported .docx: the same text and runs.
	reopened := paraOf(body(convert(t, h.e, convert(t, h.e, after, "json", "docx"), "docx", "json"))[1])
	if reopened.Text != now.Text || len(reopened.Runs) != len(now.Runs) {
		t.Fatalf("reopened %+v", reopened)
	}
	for k := range now.Runs {
		if reopened.Runs[k].Len != now.Runs[k].Len || !equalAny(reopened.Runs[k].Props, now.Runs[k].Props) {
			t.Fatalf("reopened run %d: %+v vs %+v", k, reopened.Runs[k], now.Runs[k])
		}
	}
	if dir := os.Getenv("WORDCRAFT_EVIDENCE_DIR"); dir != "" {
		ev, _ := json.MarshalIndent(map[string]any{
			"sample": "formatted-brief.docx", "engine": h.e.Runtime() + " " + h.e.SHA256(), "tool_call": map[string]any{"tool": "rewrite_paragraph", "paragraph": 1, "runs": newRuns},
			"outcome": map[string]any{"status": out.Status, "version": out.Version, "editor_mode": out.Editor.Mode},
			"before":  was, "after": now, "reopened_after_export": reopened, "other_blocks_equal": true, "docx_parts_equal_except": []string{"word/document.xml", "docProps/core.xml", "docProps/app.xml word/character counts"},
		}, "", "  ")
		_ = os.WriteFile(filepath.Join(dir, "wordcraft-rewrite-keep-formatting-"+h.e.Runtime()+".json"), ev, 0o644)
	}
}

func equalAny(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
