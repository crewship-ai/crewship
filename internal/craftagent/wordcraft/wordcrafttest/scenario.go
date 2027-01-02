// Package wordcrafttest runs the WordCraft agent tools' reference scenario on a
// real WordCraft engine through the shared craftagent.Service, importing and
// exporting the .docx the way Crewship does (mooring.ImportWordDocument and
// ExportWordDocument). The wordcraft package's tests run it on
// WORDCRAFT_AGENT_TEST_WASM or _CLI; the release package gate runs it on the
// engine of a .craftpkg (internal/server, -tags craftpackages).
package wordcrafttest

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftagent/wordcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// Run is one formatting run of a paragraph in the native document.
type Run struct {
	Len   int            `json:"len"`
	Props map[string]any `json:"props,omitempty"`
}

// Paragraph is a paragraph's text and runs.
type Paragraph struct {
	Text string `json:"text"`
	Runs []Run  `json:"runs"`
}

// Evidence is what the scenario saw, for QA.
type Evidence struct {
	Engine        string    `json:"engine"`
	Tool          string    `json:"tool"`
	Runs          []string  `json:"runs"`
	Status        string    `json:"status"`
	Version       int64     `json:"version"`
	Before        Paragraph `json:"before"`
	After         Paragraph `json:"after"`
	Reopened      Paragraph `json:"reopened_after_export"`
	PartsEqual    bool      `json:"docx_parts_equal"`
	PartsExcepted []string  `json:"docx_parts_excepted"`
	Saved         []byte    `json:"-"`
}

// NewRuns is the rewrite the scenario sends, one text per run of the second
// paragraph of formatted-brief.docx.
var NewRuns = []string{"From March the pilot covers ", "three regional offices", ", and ", "each team lead sends a weekly report", "."}

// KeepFormatting is QA's reference „Přeformuluj druhý odstavec a zachovej jeho
// formátování.“ on formatted-brief.docx (craft-native/qa-samples/
// word-formatted-brief.docx): the agent reads the second paragraph's runs
// (plain, bold, plain, italic coloured, plain Georgia 12) and rewrites each
// in place. Every run keeps its formatting, every other paragraph and .docx
// part is unchanged (but the body, the core properties and the recomputed
// counts in app.xml), and the export reopens with the same runs.
func KeepFormatting(t *testing.T, e craftengine.Engine, sample []byte) Evidence {
	t.Helper()
	ctx := context.Background()
	first, err := mooring.ImportWordDocument(ctx, e, sample, "docx")
	if err != nil {
		t.Fatalf("import: %v (engine said: %s)", err, engineSays(e, sample))
	}
	svc, store, _, _, _ := craftagenttest.Service(wordcraft.App, first)
	ad := &wordcraft.Adapter{
		Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) { return e, nil },
		Load: func(ctx context.Context, _ craftagent.Document) ([]byte, error) {
			_, b, err := store.Head(ctx, craftagent.Binding{})
			return b, err
		},
	}
	binding := craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "riley", CrewID: "c", RunID: "run", ChatID: "ch", MessageID: "m",
		Source: craftagent.SourceAttached, Write: true, ConsentVersion: 1,
		Document: craftagent.Document{WorkspaceID: "ws", PageID: "p1", App: wordcraft.App, Format: "docx", Name: "formatted-brief.docx", Head: 1}}
	head := func() []byte { _, b, _ := store.Head(ctx, craftagent.Binding{}); return b }
	before := head()
	beforeParts := parts(t, export(t, e, before))

	read := svc.Call(ctx, ad, binding, craftagent.Call{Tool: "read_document"})
	if read.Status != craftagent.StatusRead {
		t.Fatalf("read %+v", read.Refusal)
	}
	var r struct {
		Writable *bool `json:"writable"`
		Blocks   []struct {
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
	if r.Writable != nil && !*r.Writable {
		t.Fatalf("a clean sample reads as not writable: %s", read.Result)
	}
	second := r.Blocks[1]
	if second.Index != 1 || !strings.HasPrefix(second.Text, "The pilot runs in") || len(second.Runs) != 5 ||
		second.Runs[1].Format["bold"] != true || second.Runs[3].Format["italic"] != true {
		t.Fatalf("second paragraph as read: %+v", second)
	}
	params, _ := json.Marshal(map[string]any{"paragraph": 1, "runs": NewRuns, "expect": second.Text})
	out := svc.Call(ctx, ad, binding, craftagent.Call{Tool: "rewrite_paragraph", Params: params, BaseVersion: 1, RequestID: "r-rewrite"})
	if out.Status != craftagent.StatusSaved {
		t.Fatalf("rewrite: %s %+v", out.Status, out.Refusal)
	}
	after := head()

	b0, b1 := body(t, before), body(t, after)
	ev := Evidence{Engine: e.Runtime() + " " + e.SHA256(), Tool: "rewrite_paragraph", Runs: NewRuns, Status: string(out.Status), Version: out.Version,
		Before: paragraph(b0[1]), After: paragraph(b1[1]), PartsExcepted: []string{"word/document.xml", "docProps/core.xml", "docProps/app.xml counts"}}
	if ev.After.Text != strings.Join(NewRuns, "") || len(ev.After.Runs) != len(ev.Before.Runs) {
		t.Fatalf("after: %+v", ev.After)
	}
	for k := range ev.Before.Runs {
		if ev.After.Runs[k].Len != len(NewRuns[k]) || !same(ev.Before.Runs[k].Props, ev.After.Runs[k].Props) {
			t.Fatalf("run %d: before %+v after %+v", k, ev.Before.Runs[k], ev.After.Runs[k])
		}
	}
	if len(b0) != len(b1) {
		t.Fatalf("blocks %d -> %d", len(b0), len(b1))
	}
	for i := range b0 {
		if i != 1 && !same(b0[i], b1[i]) {
			t.Fatalf("block %d changed", i)
		}
	}
	ev.Saved = export(t, e, after)
	afterParts := parts(t, ev.Saved)
	counts := regexp.MustCompile(`<(Words|Characters|CharactersWithSpaces|Lines|Paragraphs|Pages)>[0-9]+</[A-Za-z]+>`)
	ev.PartsEqual = len(afterParts) == len(beforeParts)
	for name, data := range beforeParts {
		if name == "word/document.xml" || name == "docProps/core.xml" {
			continue
		}
		a := afterParts[name]
		if name == "docProps/app.xml" {
			data, a = counts.ReplaceAllString(data, ""), counts.ReplaceAllString(a, "")
		}
		if a != data {
			t.Errorf("part %s changed", name)
			ev.PartsEqual = false
		}
	}
	reopened, err := mooring.ImportWordDocument(ctx, e, ev.Saved, "docx")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	ev.Reopened = paragraph(body(t, reopened)[1])
	if ev.Reopened.Text != ev.After.Text || !same(ev.Reopened.Runs, ev.After.Runs) {
		t.Fatalf("reopened %+v, saved %+v", ev.Reopened, ev.After)
	}
	return ev
}

// engineSays runs the engine's convert itself, for a failure message.
func engineSays(e craftengine.Engine, docx []byte) string {
	dir, err := os.MkdirTemp("", "wordcrafttest-")
	if err != nil {
		return err.Error()
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "in.docx"), docx, 0o600); err != nil {
		return err.Error()
	}
	var out, errOut bytes.Buffer
	root := e.Root(dir)
	err = e.Run(context.Background(), dir, []string{"convert", root + "/in.docx", root + "/out.json"}, &out, &errOut)
	return fmt.Sprintf("err=%v stdout=%q stderr=%q", err, out.String(), errOut.String())
}

// RefusesIgnorableLoss: rich.docx carries markup in a namespace it marks
// ignorable (urn:x-zz) that WordCraft does not keep. Imported as Crewship
// imports it, the document records that loss, whether the engine records it
// itself or the server finds it (an engine before the record, such as the
// signed v0.1.0-rc.5); it passes the store's validation, reads as not
// writable, and every write is refused lost_fidelity with nothing saved.
// formatted-brief.docx, clean, records nothing.
func RefusesIgnorableLoss(t *testing.T, e craftengine.Engine, rich, clean []byte) []mooring.WordDroppedMarkup {
	t.Helper()
	ctx := context.Background()
	first, err := mooring.ImportWordDocument(ctx, e, rich, "docx")
	if err != nil {
		t.Fatalf("import: %v (engine said: %s)", err, engineSays(e, rich))
	}
	dropped, err := mooring.WordImportDropped(first)
	if err != nil || len(dropped) != 1 || dropped[0].Part != "word/document.xml" || strings.Join(dropped[0].Namespaces, " ") != "urn:x-zz" {
		t.Fatalf("recorded %+v %v", dropped, err)
	}
	if err := (mooring.NativeCLIValidator{Application: wordcraft.App, Engine: e}).Validate(ctx, first); err != nil {
		t.Fatalf("validation: %v", err)
	}
	if n, err := mooring.ImportWordDocument(ctx, e, clean, "docx"); err != nil {
		t.Fatal(err)
	} else if d, _ := mooring.WordImportDropped(n); len(d) != 0 {
		t.Fatalf("clean sample recorded %+v", d)
	}
	svc, store, _, _, _ := craftagenttest.Service(wordcraft.App, first)
	ad := &wordcraft.Adapter{
		Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) { return e, nil },
		Load: func(ctx context.Context, _ craftagent.Document) ([]byte, error) {
			_, b, err := store.Head(ctx, craftagent.Binding{})
			return b, err
		},
	}
	b := craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "riley", CrewID: "c", RunID: "run", ChatID: "ch", MessageID: "m",
		Source: craftagent.SourceAttached, Write: true, ConsentVersion: 1,
		Document: craftagent.Document{WorkspaceID: "ws", PageID: "p1", App: wordcraft.App, Format: "docx", Name: "rich.docx", Head: 1}}
	read := svc.Call(ctx, ad, b, craftagent.Call{Tool: "read_document"})
	if read.Status != craftagent.StatusRead || !strings.Contains(string(read.Result), `"writable":false`) {
		t.Fatalf("read %s %s", read.Status, read.Result)
	}
	out := svc.Call(ctx, ad, b, craftagent.Call{Tool: "replace_text", Params: json.RawMessage(`{"find":"Rich","replace":"Plain"}`), BaseVersion: 1, RequestID: "r-1"})
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity {
		t.Fatalf("%s %+v", out.Status, out.Refusal)
	}
	if v, _, _ := store.Head(ctx, craftagent.Binding{}); v != 1 {
		t.Fatalf("saved version %d", v)
	}
	return dropped
}

func export(t *testing.T, e craftengine.Engine, native []byte) []byte {
	t.Helper()
	out, err := mooring.ExportWordDocument(context.Background(), e, native)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	return out
}

func parts(t *testing.T, docx []byte) map[string]string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(docx), int64(len(docx)))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, f := range z.File {
		r, _ := f.Open()
		data, _ := io.ReadAll(r)
		r.Close()
		m[f.Name] = string(data)
	}
	return m
}

func body(t *testing.T, native []byte) []json.RawMessage {
	t.Helper()
	var d struct{ Body []json.RawMessage }
	if err := json.Unmarshal(native, &d); err != nil {
		t.Fatal(err)
	}
	return d.Body
}

func paragraph(raw json.RawMessage) Paragraph {
	var p Paragraph
	_ = json.Unmarshal(raw, &p)
	return p
}

func same(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
