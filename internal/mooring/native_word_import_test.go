package mooring

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wordImportEngine stands in for wordcraft-cli: convert reads the input the
// engine sees under /work and writes out what the test gives it.
type wordImportEngine struct {
	app    string
	output string // written to the output path; "" writes nothing
	stdout string // printed instead of the success line when set
	stderr string
	fail   bool
	args   []string
	input  []byte
}

func (e *wordImportEngine) Application() string { return e.app }
func (*wordImportEngine) Runtime() string       { return "wasm" }
func (*wordImportEngine) SHA256() string        { return strings.Repeat("e", 64) }
func (*wordImportEngine) Root(string) string    { return "/work" }

func (e *wordImportEngine) Run(_ context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	e.args = append([]string(nil), args...)
	if len(args) != 3 || args[0] != "convert" {
		return fmt.Errorf("unexpected command %v", args)
	}
	e.input, _ = os.ReadFile(filepath.Join(dir, strings.TrimPrefix(args[1], "/work/")))
	if e.fail {
		return errors.New("engine failed")
	}
	if e.output != "" {
		if err := os.WriteFile(filepath.Join(dir, strings.TrimPrefix(args[2], "/work/")), []byte(e.output), 0o600); err != nil {
			return err
		}
	}
	line := e.stdout
	if line == "" {
		line = "wrote " + args[2] + "\n"
	}
	_, _ = io.WriteString(stdout, line)
	_, _ = io.WriteString(stderr, e.stderr)
	return nil
}

const wordImportPretty = "{\n  \"body\": [\n    {\n      \"kind\": \"para\",\n      \"text\": \"Quarterly notes\"\n    }\n  ]\n}\n"

// The engine's own convert turns the .docx into the native model, which comes
// back compact; the engine saw the file byte for byte under its own root.
func TestImportWordDocumentRunsTheEnginesConvert(t *testing.T) {
	docx := docxOf(t, map[string]string{"word/document.xml": keptBody})
	e := &wordImportEngine{app: "wordcraft", output: wordImportPretty}
	native, err := ImportWordDocument(t.Context(), e, docx, "DOCX")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"body":[{"kind":"para","text":"Quarterly notes"}]}`; string(native) != want {
		t.Fatalf("native %s", native)
	}
	if got := strings.Join(e.args, " "); got != "convert /work/source.docx /work/document.json" {
		t.Fatalf("command %q", got)
	}
	if !bytes.Equal(e.input, docx) {
		t.Fatal("the engine did not get the file as it was")
	}
	// A .doc (OLE compound file) goes through the same command.
	doc := []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1 legacy")
	e = &wordImportEngine{app: "wordcraft", output: wordImportPretty}
	if _, err := ImportWordDocument(t.Context(), e, doc, "doc"); err != nil || e.args[1] != "/work/source.doc" {
		t.Fatalf("doc: %v %v", err, e.args)
	}
}

// Anything but one clean, confirmed native document is refused, and a file
// that is not what its name says never reaches the engine.
func TestImportWordDocumentRefusesWhatItCannotVerify(t *testing.T) {
	docx := []byte("PK\x03\x04 a word document")
	for name, c := range map[string]struct {
		engine *wordImportEngine
		data   []byte
		ext    string
		ran    bool
	}{
		"engine fails":        {&wordImportEngine{app: "wordcraft", fail: true}, docx, "docx", true},
		"warning":             {&wordImportEngine{app: "wordcraft", output: wordImportPretty, stderr: "wordcraft-cli: warning: something was dropped\n"}, docx, "docx", true},
		"other success line":  {&wordImportEngine{app: "wordcraft", output: wordImportPretty, stdout: "wrote /work/elsewhere.json\n"}, docx, "docx", true},
		"no output":           {&wordImportEngine{app: "wordcraft"}, docx, "docx", true},
		"not an object":       {&wordImportEngine{app: "wordcraft", output: "[1,2]"}, docx, "docx", true},
		"not json":            {&wordImportEngine{app: "wordcraft", output: "{not json"}, docx, "docx", true},
		"not a zip":           {&wordImportEngine{app: "wordcraft", output: wordImportPretty}, []byte("plain text"), "docx", false},
		"doc without OLE":     {&wordImportEngine{app: "wordcraft", output: wordImportPretty}, docx, "doc", false},
		"other extension":     {&wordImportEngine{app: "wordcraft", output: wordImportPretty}, docx, "odt", false},
		"empty":               {&wordImportEngine{app: "wordcraft", output: wordImportPretty}, nil, "docx", false},
		"another application": {&wordImportEngine{app: "gridcraft", output: wordImportPretty}, docx, "docx", false},
	} {
		native, err := ImportWordDocument(t.Context(), c.engine, c.data, c.ext)
		if !errors.Is(err, ErrWordImport) || native != nil {
			t.Errorf("%s: %v %s", name, err, native)
		}
		if ran := c.engine.args != nil; ran != c.ran {
			t.Errorf("%s: engine ran=%v", name, ran)
		}
	}
	if _, err := ImportWordDocument(t.Context(), nil, docx, "docx"); !errors.Is(err, ErrWordImport) {
		t.Fatalf("no engine: %v", err)
	}
}

// Markup the file marks ignorable that the document can't keep is recorded on
// the document (importDropped) and warned about: the import goes on only when
// the warnings say exactly what the document records, so the loss is never
// silent and no other warning slips through with it.
func TestImportWordDocumentKeepsARecordedLossAndNothingElse(t *testing.T) {
	docx := []byte("PK\x03\x04 a word document")
	recorded := `{"body":[],"importDropped":[{"part":"word/document.xml","namespaces":["urn:x-zz"]},{"part":"word/styles.xml","namespaces":["urn:a","urn:b"]}]}`
	warned := "wordcraft-cli: warning: word/document.xml: markup in urn:x-zz is not kept\n" +
		"wordcraft-cli: warning: word/styles.xml: markup in urn:a, urn:b is not kept\n"
	native, err := ImportWordDocument(t.Context(), &wordImportEngine{app: "wordcraft", output: recorded, stderr: warned}, docx, "docx")
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := WordImportDropped(native)
	if err != nil || len(dropped) != 2 || dropped[1].Part != "word/styles.xml" || strings.Join(dropped[1].Namespaces, " ") != "urn:a urn:b" {
		t.Fatalf("dropped %+v %v", dropped, err)
	}
	if d, err := WordImportDropped([]byte(wordImportPretty)); err != nil || d != nil {
		t.Fatalf("a whole import records nothing: %+v %v", d, err)
	}
	for name, c := range map[string]struct{ output, stderr string }{
		"warned but not recorded":   {wordImportPretty, warned},
		"one warning missing":       {recorded, strings.SplitAfter(warned, "\n")[0]},
		"another warning with them": {recorded, warned + "wordcraft-cli: warning: something else\n"},
		"other order":               {recorded, strings.SplitAfter(warned, "\n")[1] + strings.SplitAfter(warned, "\n")[0]},
	} {
		if native, err := ImportWordDocument(t.Context(), &wordImportEngine{app: "wordcraft", output: c.output, stderr: c.stderr}, docx, "docx"); !errors.Is(err, ErrWordImport) || native != nil {
			t.Errorf("%s: %v %s", name, err, native)
		}
	}
}

// The export runs the same convert the other way: the native model in, a
// .docx out, confirmed by the one success line; anything else is refused.
func TestExportWordDocumentRunsTheEnginesConvert(t *testing.T) {
	native := []byte(`{"body":[{"kind":"para","text":"Quarterly notes"}]}`)
	docx := "PK\x03\x04 exported"
	e := &wordImportEngine{app: "wordcraft", output: docx}
	got, err := ExportWordDocument(t.Context(), e, native)
	if err != nil || string(got) != docx {
		t.Fatalf("export: %v %q", err, got)
	}
	if cmd := strings.Join(e.args, " "); cmd != "convert /work/document.json /work/document.docx" {
		t.Fatalf("command %q", cmd)
	}
	if !bytes.Equal(e.input, native) {
		t.Fatal("the engine did not get the model as it was")
	}
	for name, c := range map[string]struct {
		engine *wordImportEngine
		native []byte
		ran    bool
	}{
		"engine fails":        {&wordImportEngine{app: "wordcraft", fail: true}, native, true},
		"warning":             {&wordImportEngine{app: "wordcraft", output: docx, stderr: "wordcraft-cli: warning\n"}, native, true},
		"no output":           {&wordImportEngine{app: "wordcraft"}, native, true},
		"not a zip":           {&wordImportEngine{app: "wordcraft", output: "plain"}, native, true},
		"not a model":         {&wordImportEngine{app: "wordcraft", output: docx}, []byte("[1]"), false},
		"another application": {&wordImportEngine{app: "gridcraft", output: docx}, native, false},
	} {
		out, err := ExportWordDocument(t.Context(), c.engine, c.native)
		if !errors.Is(err, ErrWordExport) || out != nil {
			t.Errorf("%s: %v %q", name, err, out)
		}
		if ran := c.engine.args != nil; ran != c.ran {
			t.Errorf("%s: engine ran=%v", name, ran)
		}
	}
}

// largeExportEngine writes a .docx one byte over the export limit.
type largeExportEngine struct{ wordImportEngine }

func (e *largeExportEngine) Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	if err := e.wordImportEngine.Run(ctx, dir, args, stdout, stderr); err != nil {
		return err
	}
	return os.Truncate(filepath.Join(dir, "document.docx"), MaxWordExportBytes+1)
}

func TestExportWordDocumentSaysItIsTooLarge(t *testing.T) {
	engine := &largeExportEngine{wordImportEngine{app: "wordcraft", output: "PK\x03\x04"}}
	out, err := ExportWordDocument(t.Context(), engine, []byte(`{"body":[]}`))
	if !errors.Is(err, ErrWordExportTooLarge) || !errors.Is(err, ErrWordExport) || out != nil {
		t.Fatalf("%v, %d bytes", err, len(out))
	}
}
