//go:build real_craft_engines

package wordcraft

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// What the pinned engine does with each mark of a tracked table row or cell:
// the import either keeps it in the .docx or records it, never neither, and
// says nothing about a file that lost nothing.
func TestImportNamesLostTableMarks(t *testing.T) {
	e := realEngine(t)
	a := &Adapter{Engine: func(context.Context, craftagent.Document) (craftengine.Engine, error) { return e, nil }}
	const attrs = ` w:id="7" w:author="Jan Vzor" w:date="2026-12-01T10:00:00Z"`
	const plain = `<w:r><w:t>Text</w:t></w:r>`
	tracked := `<w:pPr><w:rPr><w:ins` + attrs + `/></w:rPr></w:pPr><w:ins` + attrs + `>` + plain + `</w:ins><w:del` + attrs + `><w:r><w:delText>Old</w:delText></w:r></w:del>`
	row := func(rowMark, cellMark, content string) string {
		tc := `<w:tc><w:tcPr><w:tcW w:w="3000" w:type="dxa"/>` + cellMark + `</w:tcPr><w:p>` + content + `</w:p></w:tc>`
		return `<w:tr><w:trPr><w:cantSplit/>` + rowMark + `</w:trPr>` + tc + tc + `</w:tr>`
	}
	file := func(rows string) []byte {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		for _, p := range [][2]string{
			{"[Content_Types].xml", `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`},
			{"_rels/.rels", `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`},
			{"word/document.xml", `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Before</w:t></w:r></w:p><w:tbl><w:tblPr><w:tblW w:w="6000" w:type="dxa"/></w:tblPr><w:tblGrid><w:gridCol w:w="3000"/><w:gridCol w:w="3000"/></w:tblGrid>` + rows + `</w:tbl><w:p/><w:sectPr/></w:body></w:document>`},
		} {
			w, err := z.Create(p[0])
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.WriteString(w, p[1])
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	load := func(t *testing.T, docx []byte) ([]byte, []mooring.WordDroppedMarkup) {
		t.Helper()
		start := time.Now()
		native, err := mooring.ImportWordDocument(t.Context(), e, docx, "docx")
		if err != nil {
			t.Fatal(err)
		}
		dropped, err := mooring.WordImportDropped(native)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("import took %s, recorded %v", time.Since(start).Round(time.Millisecond), dropped)
		return native, dropped
	}

	for _, c := range []struct{ name, row, mark string }{
		{"inserted row", row(`<w:ins`+attrs+`/>`, "", plain), "trPr/ins"},
		{"deleted row", row(`<w:del`+attrs+`/>`, "", plain), "trPr/del"},
		{"inserted cell", row("", `<w:cellIns`+attrs+`/>`, plain), "tcPr/cellIns"},
		{"deleted cell", row("", `<w:cellDel`+attrs+`/>`, plain), "tcPr/cellDel"},
		// As Word writes a tracked merge of two rows, and of a split.
		{"merged cells", row("", `<w:cellMerge`+attrs+` w:vMerge="rest"/>`, plain) + row("", `<w:cellMerge`+attrs+` w:vMerge="cont"/>`, plain), "tcPr/cellMerge"},
		{"split cells", row("", `<w:cellMerge`+attrs+` w:vMergeOrig="rest"/>`, plain) + row("", `<w:cellMerge`+attrs+` w:vMergeOrig="cont"/>`, plain), "tcPr/cellMerge"},
	} {
		t.Run(c.name, func(t *testing.T) {
			native, dropped := load(t, file(row("", "", plain)+c.row))
			out, err := mooring.ExportWordDocument(t.Context(), e, native)
			if err != nil {
				t.Fatal(err)
			}
			element := "<w:" + c.mark[strings.Index(c.mark, "/")+1:] + " "
			kept := strings.Contains(documentXML(t, out), element)
			recorded := len(dropped) == 1 && slices.Equal(dropped[0].Namespaces, []string{"http://schemas.openxmlformats.org/wordprocessingml/2006/main#" + c.mark})
			if kept == recorded || !recorded && len(dropped) != 0 {
				t.Fatalf("kept %v, recorded %v", kept, dropped)
			}
			t.Logf("kept: %v %v", kept, regexp.MustCompile(`<w:(cellMerge|vMerge)[^>]*>`).FindAllString(documentXML(t, out), -1))
			call := craftagent.Call{Tool: "replace_text", Params: json.RawMessage(`{"replacements":[{"find":"Before","replace":"After"}]}`)}
			_, err = a.Write(t.Context(), craftagent.Document{}, call, native)
			var refused *craftagent.Refusal
			if kept && err != nil || recorded && (!errors.As(err, &refused) || refused.Reason != craftagent.ReasonLostFidelity) {
				t.Fatalf("agent edit: %v", err)
			}
		})
	}
	// The advice in the notice: with the changes accepted or rejected in Word and
	// the file uploaded again, nothing is lost and the agent may write.
	t.Run("changes resolved in Word", func(t *testing.T) {
		native, dropped := load(t, file(row("", "", plain)+row("", "", plain)))
		if len(dropped) != 0 {
			t.Fatalf("recorded %v", dropped)
		}
		call := craftagent.Call{Tool: "replace_text", Params: json.RawMessage(`{"replacements":[{"find":"Before","replace":"After"}]}`)}
		if _, err := a.Write(t.Context(), craftagent.Document{}, call, native); err != nil {
			t.Fatalf("agent edit: %v", err)
		}
	})
	long := strings.Repeat(row("", "", plain), 5000)
	for name, docx := range map[string][]byte{
		"tracked text in a row": file(row("", "", plain) + row("", "", tracked)),
		"no marks":              file(row("", "", plain)),
		"5000 rows, no marks":   file(long),
	} {
		t.Run(name, func(t *testing.T) {
			if _, dropped := load(t, docx); len(dropped) != 0 {
				t.Fatalf("nothing was lost, recorded %v", dropped)
			}
		})
	}
	t.Run("5000 rows, one inserted", func(t *testing.T) { load(t, file(long+row(`<w:ins`+attrs+`/>`, "", plain))) })
	for _, name := range []string{"rich", "formatted-brief", "project-brief"} {
		t.Run(name, func(t *testing.T) {
			docx, err := os.ReadFile("testdata/" + name + ".docx")
			if err != nil {
				t.Fatal(err)
			}
			_, dropped := load(t, docx)
			for _, d := range dropped {
				for _, n := range d.Namespaces {
					if strings.Contains(n, "#") {
						t.Fatalf("recorded %v", dropped)
					}
				}
			}
		})
	}
}

func documentXML(t *testing.T, docx []byte) string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(docx), int64(len(docx)))
	if err != nil {
		t.Fatal(err)
	}
	f, err := z.Open("word/document.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
