package mooring

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const markAttrs = `w:id="7" w:author="Jan Vzor" w:date="2026-12-01T10:00:00Z"`

func markedDocument(rows string) string {
	return `<w:document xmlns:w="` + wordMainNamespace + `" xmlns:mc="` + mcNamespace + `"><w:body><w:tbl>` + rows + `</w:tbl></w:body></w:document>`
}

func markedRow(rowMark, cellMark, content string) string {
	return `<w:tr><w:trPr><w:cantSplit/>` + rowMark + `</w:trPr><w:tc><w:tcPr><w:tcW w:w="3000" w:type="dxa"/>` + cellMark + `</w:tcPr><w:p>` + content + `</w:p></w:tc></w:tr>`
}

func TestImportWordDocumentRecordsLostTableMarks(t *testing.T) {
	const plain = `<w:r><w:t>Text</w:t></w:r>`
	trackedText := `<w:pPr><w:rPr><w:ins ` + markAttrs + `/></w:rPr></w:pPr><w:ins ` + markAttrs + `>` + plain + `</w:ins><w:del ` + markAttrs + `><w:r><w:delText>Old</w:delText></w:r></w:del>`
	mark := func(name string) string { return `<w:` + name + ` ` + markAttrs + `/>` }
	clean := markedDocument(markedRow("", "", plain))
	native := `{"body":[]}`
	for _, c := range []struct {
		name, source, written string
		want                  []string
		exports               int
	}{
		{"inserted row", markedDocument(markedRow(mark("ins"), "", plain)), clean, []string{"trPr/ins"}, 1},
		{"deleted row", markedDocument(markedRow(mark("del"), "", plain)), clean, []string{"trPr/del"}, 1},
		{"inserted cell", markedDocument(markedRow("", mark("cellIns"), plain)), clean, []string{"tcPr/cellIns"}, 1},
		{"deleted cell", markedDocument(markedRow("", mark("cellDel"), plain)), clean, []string{"tcPr/cellDel"}, 1},
		{"merged cell", markedDocument(markedRow("", mark("cellMerge"), plain)), clean, []string{"tcPr/cellMerge"}, 1},
		{"one of two rows", markedDocument(markedRow(mark("ins"), "", plain) + markedRow(mark("ins"), "", plain)), markedDocument(markedRow(mark("ins"), "", plain)), []string{"trPr/ins"}, 1},
		{"all kept", markedDocument(markedRow(mark("ins"), mark("cellDel"), plain)), markedDocument(markedRow(mark("ins"), mark("cellDel"), plain)), nil, 1},
		{"no marks", clean, clean, nil, 0},
		{"tracked text in a row", markedDocument(markedRow("", "", trackedText)), clean, nil, 0},
		{"properties before a format change", markedDocument(markedRow(`<w:trPrChange `+markAttrs+`><w:trPr>`+mark("ins")+`</w:trPr></w:trPrChange>`, "", plain)), clean, nil, 0},
		{"a repeat in mc:Fallback", markedDocument(markedRow(mark("ins"), "", `<w:r><mc:AlternateContent><mc:Fallback><w:tbl>`+markedRow(mark("ins"), "", plain)+`</w:tbl></mc:Fallback></mc:AlternateContent></w:r>`)), markedDocument(markedRow(mark("ins"), "", plain)), nil, 1},
		{"another prefix", strings.NewReplacer("w:", "x:", "xmlns:w=", "xmlns:x=").Replace(markedDocument(markedRow(mark("ins"), "", plain))), clean, []string{"trPr/ins"}, 1},
		{"nothing written back", markedDocument(markedRow(mark("ins"), "", plain)), "", []string{"unchecked"}, 1},
		{"malformed", strings.TrimSuffix(markedDocument(markedRow(mark("ins"), "", plain)), "</w:document>"), clean, []string{"unchecked"}, 0},
		{"UTF-16", "\xff\xfe<\x00w\x00", clean, []string{"unchecked"}, 0},
		{"nested too deep", markedDocument(markedRow(mark("ins"), "", strings.Repeat("<w:sdt>", ignorableMaxDepth)+strings.Repeat("</w:sdt>", ignorableMaxDepth))), clean, []string{"unchecked"}, 0},
		{"too deep in what is left out", markedDocument(markedRow(mark("ins"), "", `<mc:Fallback>`+strings.Repeat("<w:sdt>", ignorableMaxDepth)+strings.Repeat("</w:sdt>", ignorableMaxDepth)+`</mc:Fallback>`)), clean, []string{"unchecked"}, 0},
		{"deep and allowed", markedDocument(markedRow(mark("ins"), "", strings.Repeat("<w:sdt>", 200)+strings.Repeat("</w:sdt>", 200))), clean, []string{"trPr/ins"}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := &roundTripEngine{wordImportEngine: wordImportEngine{app: "wordcraft"}, native: native}
			if c.written != "" {
				e.written = string(docxOf(t, map[string]string{"word/document.xml": c.written}))
			}
			got, err := ImportWordDocument(t.Context(), e, docxOf(t, map[string]string{"word/document.xml": c.source}), "docx")
			if err != nil {
				t.Fatal(err)
			}
			dropped, err := WordImportDropped(got)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, d := range dropped {
				if d.Part != "word/document.xml" {
					t.Errorf("part %q", d.Part)
				}
				for _, n := range d.Namespaces {
					names = append(names, strings.TrimPrefix(n, wordMainNamespace+"#"))
				}
			}
			if !slices.Equal(names, c.want) || e.exports != c.exports {
				t.Fatalf("recorded %v after %d exports, want %v after %d", names, e.exports, c.want, c.exports)
			}
			if c.want == nil && string(got) != native {
				t.Fatalf("document changed: %s", got)
			}
		})
	}
}

// A header may come back under another name, and a part with both losses has one entry.
func TestLostTableMarksAcrossParts(t *testing.T) {
	row := markedRow(`<w:ins `+markAttrs+`/>`, "", "")
	marks := func(parts map[string]string) tableMarkScan { return scanTableMarks(t.Context(), docxOf(t, parts)) }
	source := marks(map[string]string{"word/header7.xml": markedDocument(row), "word/document.xml": markedDocument(row)})
	if got := lostTableMarks(source, marks(map[string]string{"word/header1.xml": markedDocument(row), "word/document.xml": markedDocument(row)})); got != nil {
		t.Fatalf("a renamed header: %+v", got)
	}
	lost := lostTableMarks(source, tableMarkScan{})
	if len(lost) != 2 || lost[0].Part != "word/document.xml" || lost[1].Part != "word/header7.xml" {
		t.Fatalf("lost %+v", lost)
	}
	joined := joinDropped([]WordDroppedMarkup{{Part: "word/document.xml", Namespaces: []string{"urn:x-zz"}}}, lost)
	if len(joined) != 2 || !slices.Equal(joined[0].Namespaces, []string{"urn:x-zz", wordMainNamespace + "#trPr/ins"}) {
		t.Fatalf("joined %+v", joined)
	}
}

// One limit of unpacked bytes holds for the whole file: two parts that would
// each fit are too much together, and what was found before still counts.
func TestTableMarksOverTheLimitAreUnchecked(t *testing.T) {
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	part := func(name, head string, size int) {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, head)
		_, _ = w.Write(bytes.Repeat([]byte(" "), size))
	}
	part("word/document.xml", markedDocument(markedRow(`<w:ins `+markAttrs+`/>`, "", "")), ignorableMaxPartBytes*3/4)
	part("word/header1.xml", markedDocument(""), ignorableMaxPartBytes/2)
	part("word/header2.xml", markedDocument(""), 0)
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	scan := scanTableMarks(t.Context(), b.Bytes())
	if !slices.Equal(scan.unchecked, []string{"word/header1.xml"}) || scan.marks["word/document.xml"]["trPr/ins"] != 1 {
		t.Fatalf("scan %+v", scan)
	}
	lost := lostTableMarks(scan, tableMarkScan{})
	if len(lost) != 2 || !slices.Equal(lost[0].Namespaces, []string{wordMainNamespace + "#trPr/ins"}) || !slices.Equal(lost[1].Namespaces, []string{UncheckedTableMark}) {
		t.Fatalf("lost %+v", lost)
	}
	// What was written back and not read to the end proves no loss.
	if lost := lostTableMarks(tableMarkScan{marks: scan.marks}, scan); len(lost) != 1 || !slices.Equal(lost[0].Namespaces, []string{UncheckedTableMark}) {
		t.Fatalf("lost %+v", lost)
	}
}

const wordContentTypes = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/>`

func contentTypesOf(parts map[string]string) string {
	out := wordContentTypes
	for part, contentType := range parts {
		out += `<Override PartName="/` + part + `" ContentType="application/vnd.` + contentType + `+xml"/>`
	}
	return out + `</Types>`
}

// Only parts that can hold a table are read: what a template or a document
// system keeps beside the text never closes a clean document to agents.
func TestTableMarksAreReadOnlyWhereATableCanBe(t *testing.T) {
	const openXML = "openxmlformats-officedocument.wordprocessingml."
	marked := markedDocument(markedRow(`<w:ins `+markAttrs+`/>`, "", ""))
	utf16 := "\xff\xfe<\x00w\x00"
	deep := strings.Repeat("<a>", ignorableMaxDepth+1) + "<cellIns/>" + strings.Repeat("</a>", ignorableMaxDepth+1)
	big := strings.Repeat(" ", ignorableMaxPartBytes+1)
	main := map[string]string{"word/document.xml": openXML + "document.main"}
	for _, c := range []struct {
		name      string
		types     string // "" for none
		parts     map[string]string
		marks     []string
		unchecked []string
	}{
		{"UTF-16 custom data", contentTypesOf(main), map[string]string{"word/document.xml": markedDocument(""), "customXml/item1.xml": utf16}, nil, nil},
		{"custom data over the limit", contentTypesOf(main), map[string]string{"word/document.xml": markedDocument(""), "customXml/item1.xml": big}, nil, nil},
		{"deep custom data, damaged properties", contentTypesOf(main), map[string]string{"word/document.xml": markedDocument(""), "customXml/item1.xml": deep, "docProps/custom.xml": "<cellIns"}, nil, nil},
		{"UTF-16 styles, settings and theme", contentTypesOf(map[string]string{"word/document.xml": openXML + "document.main", "word/styles.xml": openXML + "styles", "word/settings.xml": openXML + "settings", "word/theme/theme1.xml": "openxmlformats-officedocument.theme"}),
			map[string]string{"word/document.xml": markedDocument(""), "word/styles.xml": utf16, "word/settings.xml": utf16, "word/theme/theme1.xml": utf16}, nil, nil},
		{"UTF-16 text", contentTypesOf(main), map[string]string{"word/document.xml": utf16}, nil, []string{"word/document.xml"}},
		{"UTF-16 header", contentTypesOf(map[string]string{"word/document.xml": openXML + "document.main", "word/header1.xml": openXML + "header"}), map[string]string{"word/document.xml": marked, "word/header1.xml": utf16}, []string{"word/document.xml"}, []string{"word/header1.xml"}},
		{"every kind of part", contentTypesOf(map[string]string{"a/1.xml": openXML + "document.main", "a/2.xml": openXML + "template.main", "a/3.xml": "ms-word.document.macroEnabled.main", "a/4.xml": "ms-word.template.macroEnabledTemplate.main", "a/5.xml": openXML + "document.glossary",
			"a/6.xml": openXML + "header", "a/7.xml": openXML + "footer", "a/8.xml": openXML + "footnotes", "a/9.xml": openXML + "endnotes", "b/1.part": openXML + "comments"}),
			map[string]string{"a/1.xml": marked, "a/2.xml": marked, "a/3.xml": marked, "a/4.xml": marked, "a/5.xml": marked, "a/6.xml": marked, "a/7.xml": marked, "a/8.xml": marked, "a/9.xml": marked, "b/1.part": marked},
			[]string{"a/1.xml", "a/2.xml", "a/3.xml", "a/4.xml", "a/5.xml", "a/6.xml", "a/7.xml", "a/8.xml", "a/9.xml", "b/1.part"}, nil},
		{"named in another case", contentTypesOf(map[string]string{"Word/Document.XML": openXML + "Document.Main"}), map[string]string{"word/document.xml": marked}, []string{"word/document.xml"}, nil},
		{"text by its extension", `<Types><Default Extension="xml" ContentType="application/vnd.` + openXML + `document.main+xml; charset=utf-8"/></Types>`, map[string]string{"body.xml": marked}, []string{"body.xml"}, nil},
		{"no content types", "", map[string]string{"word/document.xml": markedDocument(""), "word/header1.xml": marked, "customXml/item1.xml": utf16}, []string{"word/header1.xml"}, nil},
		{"damaged content types", strings.TrimSuffix(contentTypesOf(main), "</Types>"), map[string]string{"word/document.xml": markedDocument(""), "word/header1.xml": marked, "customXml/item1.xml": utf16}, []string{"word/header1.xml"}, nil},
		{"content types without the text", contentTypesOf(nil), map[string]string{"word/document.xml": utf16}, nil, []string{"word/document.xml"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.types != "" {
				c.parts["[Content_Types].xml"] = c.types
			}
			source := docxOf(t, c.parts)
			scan := scanTableMarks(t.Context(), source)
			marks := slices.Sorted(maps.Keys(scan.marks))
			if !slices.Equal(marks, c.marks) || !slices.Equal(scan.unchecked, c.unchecked) {
				t.Fatalf("marks in %v, unchecked %v; want %v, %v", marks, scan.unchecked, c.marks, c.unchecked)
			}
			if c.marks != nil || c.unchecked != nil {
				return
			}
			native := `{"body":[]}`
			got, err := ImportWordDocument(t.Context(), &roundTripEngine{wordImportEngine: wordImportEngine{app: "wordcraft"}, native: native}, source, "docx")
			if err != nil || string(got) != native {
				t.Fatalf("a clean document changed: %s, %v", got, err)
			}
		})
	}
}

// cancelAfter is a context cancelled once it was asked for its error n times:
// between two reads of one part.
type cancelAfter struct {
	context.Context
	left atomic.Int64
}

func (c *cancelAfter) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func TestTableMarkCheckStopsWithTheRequest(t *testing.T) {
	row := markedRow(`<w:ins `+markAttrs+`/>`, "", "")
	big := markedDocument(strings.Repeat(row, (8<<20)/len(row)))
	for _, reads := range []int64{0, 3, 200} { // before, while unpacking, while parsing
		ctx := &cancelAfter{Context: context.Background()}
		ctx.left.Store(reads)
		if reads == 200 {
			marks, err := countTableMarks(ctx, []byte(big))
			if marks != nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("parsing: %d marks, %v", len(marks), err)
			}
			continue
		}
		scan := scanTableMarks(ctx, docxOf(t, map[string]string{"word/document.xml": big}))
		if len(scan.marks) != 0 || !slices.Equal(scan.unchecked, []string{"word/document.xml"}) {
			t.Fatalf("after %d reads: %d parts with marks, unchecked %v", reads, len(scan.marks), scan.unchecked)
		}
	}
}

// cancelEngine cancels the request while the engine works on its nth command.
type cancelEngine struct {
	roundTripEngine
	cancel context.CancelFunc
	on     string
}

func (e *cancelEngine) Run(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) error {
	err := e.roundTripEngine.Run(ctx, dir, args, stdout, stderr)
	if strings.HasSuffix(args[2], e.on) {
		e.cancel()
	}
	return err
}

// A cancelled request never ends as an import, with marks or without, and
// gives its validation slot back.
func TestCancelledImportFailsAndFreesItsSlot(t *testing.T) {
	marked := markedDocument(markedRow(`<w:ins `+markAttrs+`/>`, "", ""))
	for _, c := range []struct{ name, source, on string }{
		{"after the import, no marks", markedDocument(""), ".json"},
		{"after the import, marks", marked, ".json"},
		{"during the write back", marked, ".docx"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e := &cancelEngine{roundTripEngine: roundTripEngine{wordImportEngine: wordImportEngine{app: "wordcraft"}, native: `{"body":[]}`,
				written: string(docxOf(t, map[string]string{"word/document.xml": markedDocument("")}))}, cancel: cancel, on: c.on}
			held := len(validationSlots)
			got, err := ImportWordDocument(ctx, e, docxOf(t, map[string]string{"word/document.xml": c.source}), "docx")
			if err == nil || got != nil {
				t.Fatalf("imported %s", got)
			}
			if len(validationSlots) != held {
				t.Fatalf("%d slots held, had %d", len(validationSlots), held)
			}
		})
	}
}

// BenchmarkWordTableMarks is the cost on every import: a 30 MB part without any mark, and with one.
func BenchmarkWordTableMarks(b *testing.B) {
	row := markedRow("", "", `<w:r><w:t>Some text in a long table of a long report</w:t></w:r>`)
	body := strings.Repeat(row, (30<<20)/len(row))
	for name, doc := range map[string]string{"none": markedDocument(body), "one": markedDocument(markedRow(`<w:ins `+markAttrs+`/>`, "", "") + body)} {
		b.Run(fmt.Sprintf("%s-%dMB", name, len(doc)>>20), func(b *testing.B) {
			part := []byte(doc)
			start := time.Now()
			for b.Loop() {
				if _, err := countTableMarks(b.Context(), part); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(time.Since(start).Milliseconds())/float64(b.N), "ms/import")
		})
	}
}
