package mooring

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

func docxOf(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for name, data := range parts {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, data)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

const (
	ignorableBody = `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:mc="http://schemas.openxmlformats.org/markup-compatibility/2006" xmlns:zz="urn:x-zz" xmlns:w16cid="http://schemas.microsoft.com/office/word/2016/wordml/cid" xmlns:unused="urn:x-unused" mc:Ignorable="zz w16cid unused"><w:body><w:p w16cid:durableId="1"><zz:mark/><w:r><w:t>Hi</w:t></w:r></w:p></w:body></w:document>`
	keptBody      = `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Hi</w:t></w:r></w:p></w:body></w:document>`
)

// The rule is the engine's: ignorable and used in the source part, not
// declared in the written one; durable ids and an unused prefix are no loss.
func TestWordIgnoredMarkupFollowsTheEnginesRule(t *testing.T) {
	source := docxOf(t, map[string]string{"word/document.xml": ignorableBody, "word/styles.xml": keptBody, "[Content_Types].xml": "<Types/>"})
	got := wordIgnoredMarkup(t.Context(), source, docxOf(t, map[string]string{"word/document.xml": keptBody}))
	if len(got) != 1 || got[0].Part != "word/document.xml" || strings.Join(got[0].Namespaces, ",") != "urn:x-zz" {
		t.Fatalf("lost %+v", got)
	}
	keeps := strings.Replace(keptBody, `<w:document `, `<w:document xmlns:zz="urn:x-zz" `, 1)
	if got := wordIgnoredMarkup(t.Context(), source, docxOf(t, map[string]string{"word/document.xml": keeps})); got != nil {
		t.Fatalf("a written part declaring it lost nothing: %+v", got)
	}
	if got := wordIgnoredMarkup(t.Context(), source, nil); len(got) != 1 {
		t.Fatalf("nothing written: all at risk is lost, got %+v", got)
	}
	if got := wordIgnoredMarkup(t.Context(), docxOf(t, map[string]string{"word/document.xml": keptBody}), nil); got != nil {
		t.Fatalf("a clean file: %+v", got)
	}
	if got := wordIgnoredMarkup(t.Context(), []byte("not a zip"), nil); got != nil {
		t.Fatalf("not a package: %+v", got)
	}
}

// An engine that converts the .docx to JSON and back the way the old
// engine does: no importDropped, no warning.
type roundTripEngine struct {
	wordImportEngine
	native, written string
	exports         int
}

func (e *roundTripEngine) Run(_ context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	out := e.native
	if strings.HasSuffix(args[2], ".docx") {
		out, e.exports = e.written, e.exports+1
	}
	if err := os.WriteFile(filepath.Join(dir, strings.TrimPrefix(args[2], "/work/")), []byte(out), 0o600); err != nil {
		return err
	}
	_, _ = io.WriteString(stdout, "wrote "+args[2]+"\n")
	return nil
}

// An engine without the import-loss record: the server finds the loss itself
// and records it on the document; a clean file is not written back at all.
func TestImportWordDocumentRecordsALossTheEngineDidNotReport(t *testing.T) {
	native := `{"body":[{"kind":"para","text":"Hi"}]}`
	written := string(docxOf(t, map[string]string{"word/document.xml": keptBody}))
	e := &roundTripEngine{wordImportEngine: wordImportEngine{app: "wordcraft"}, native: native, written: written}
	got, err := ImportWordDocument(t.Context(), e, docxOf(t, map[string]string{"word/document.xml": ignorableBody}), "docx")
	if err != nil {
		t.Fatal(err)
	}
	dropped, _ := WordImportDropped(got)
	if len(dropped) != 1 || dropped[0].Part != "word/document.xml" || dropped[0].Namespaces[0] != "urn:x-zz" || e.exports != 1 {
		t.Fatalf("recorded %+v after %d exports: %s", dropped, e.exports, got)
	}
	if !strings.Contains(string(got), `"body":[{"kind":"para","text":"Hi"}]`) {
		t.Fatalf("document changed: %s", got)
	}
	e.exports = 0
	clean, err := ImportWordDocument(t.Context(), e, docxOf(t, map[string]string{"word/document.xml": keptBody}), "docx")
	if err != nil || string(clean) != native || e.exports != 0 {
		t.Fatalf("clean import %v %s, %d exports", err, clean, e.exports)
	}
}

// What the import left out is the page's record from the document's
// creation: a save whose document no longer names it (an editor or engine
// that drops the unknown field) keeps it, and reads see it again.
func TestImportLossOutlivesASaveThatDropsIt(t *testing.T) {
	s, _, db, _, scope, p := nativeStoreFixture(t)
	first := []byte(`{"body":[{"text":"Rich"}],"importDropped":[{"part":"word/document.xml","namespaces":["urn:x-zz"]}]}`)
	l, _, err := s.Initialize(t.Context(), scope, p, first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Save(t.Context(), l, 1, []byte(`{"body":[{"text":"Rich, edited"}]}`)); err != nil {
		t.Fatal(err)
	}
	var createdAt string
	if err := db.QueryRowContext(t.Context(), `SELECT created_at FROM craft_native_import_losses WHERE page_id=? AND workspace_id=?`, scope.ArtifactID, scope.WorkspaceID).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	if stamp, err := time.Parse(tsformat.Layout, createdAt); err != nil || tsformat.Format(stamp) != createdAt {
		t.Fatalf("import loss created_at = %q, want fixed-width UTC timestamp", createdAt)
	}
	recorded, err := s.ImportLoss(t.Context(), scope)
	if err != nil || len(recorded) != 1 || recorded[0].Part != "word/document.xml" || recorded[0].Namespaces[0] != "urn:x-zz" {
		t.Fatalf("recorded %+v %v", recorded, err)
	}
	state, _ := s.Read(t.Context(), scope)
	seen, err := WithImportLoss(state.Manifest.Files["document.json"].Content, recorded)
	if d, _ := WordImportDropped(seen); err != nil || len(d) != 1 || !strings.Contains(string(seen), `"Rich, edited"`) {
		t.Fatalf("read as %s (%v)", seen, err)
	}
	// A document that still names its own record is read as it is.
	if same, _ := WithImportLoss(first, recorded); string(same) != string(first) {
		t.Fatalf("rewritten: %s", same)
	}

	// A document imported whole records nothing.
	clean, _, _, _, cleanScope, cp := nativeStoreFixture(t)
	if _, _, err := clean.Initialize(t.Context(), cleanScope, cp, []byte(`{"body":[]}`)); err != nil {
		t.Fatal(err)
	}
	if r, err := clean.ImportLoss(t.Context(), cleanScope); err != nil || r != nil {
		t.Fatalf("clean %+v %v", r, err)
	}
}
