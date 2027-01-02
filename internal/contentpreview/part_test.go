package contentpreview

import (
	"archive/zip"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
)

// allocated is how many bytes fn allocates in total, so never less than what is
// alive at any one moment.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestRenderSheetBoundsTheWorkOfOnePart(t *testing.T) {
	const most = 32 << 20
	one := `<row r="1"><c r="A1"><v>1</v></c></row>`
	attributes := strings.Repeat(` a=""`, 3<<20)
	nested := strings.Repeat(`<a>`, 5<<20)
	for name, parts := range map[string]map[string]string{
		"attributes in the worksheet": {"xl/worksheets/sheet1.xml": `<worksheet` + attributes + `/>`},
		"attributes in the workbook":  {"xl/workbook.xml": `<workbook><sheets><sheet` + attributes[:900<<10] + `/></sheets></workbook>`},
		"elements inside each other":  {"xl/worksheets/sheet1.xml": nested},
		"nesting behind closing text": {"xl/worksheets/sheet1.xml": strings.Repeat(`<a><!--</a>--><![CDATA[</a>]]><?p </a>?>`, 300<<10)},
		"one long text":               {"xl/worksheets/sheet1.xml": testSheet(`<row r="1"><c r="A1" t="str"><v>` + strings.Repeat("x", 15<<20) + `</v></c></row>`)},
		"one long attribute":          {"xl/worksheets/sheet1.xml": `<worksheet a="` + strings.Repeat("x", 15<<20) + `"/>`},
	} {
		if parts["xl/worksheets/sheet1.xml"] == "" {
			parts["xl/worksheets/sheet1.xml"] = testSheet(one)
		}
		data := testBookAs(t, zip.Store, parts)
		var err error
		used := allocated(func() { _, err = RenderSheet(t.Context(), data) })
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: %v, want %v", name, err, ErrTooLarge)
		}
		if used > most {
			t.Errorf("%s: allocated %d MiB", name, used>>20)
		}
	}
}

// A long text in many pieces costs what the cells can show, also when every
// cell uses it.
func TestRenderSheetKeepsOnlyTheStartOfALongText(t *testing.T) {
	const most = 32 << 20
	corner := func(text string) string {
		var rows strings.Builder
		for r := 1; r <= sheetRows; r++ {
			fmt.Fprintf(&rows, `<row r="%d">`, r)
			for c := 'A'; c < 'A'+sheetColumns; c++ {
				fmt.Fprintf(&rows, `<c r="%c%d" %s</c>`, c, r, text)
			}
			rows.WriteString(`</row>`)
		}
		return testSheet(rows.String())
	}
	pieces := func(n, size int) string {
		return strings.Repeat(strings.Repeat("x", size)+`<!---->`+`<![CDATA[`+strings.Repeat("x", size)+`]]><b/>`, n)
	}
	want := strings.Repeat("x", sheetCellText-1) + "…"
	for name, parts := range map[string]map[string]string{
		"shared by all cells": {"xl/worksheets/sheet1.xml": corner(`t="s"><v>0</v>`),
			"xl/sharedStrings.xml": `<sst><si><t>` + pieces(8, 900<<10) + `</t><r><t>y</t></r></si></sst>`},
		"in one run": {"xl/worksheets/sheet1.xml": corner(`t="s"><v>0</v>`),
			"xl/sharedStrings.xml": `<sst><si><r><t>` + pieces(8, 900<<10) + `</t></r></si></sst>`},
		"in every cell":        {"xl/worksheets/sheet1.xml": corner(`t="str"><v>` + pieces(2, 50<<10) + `</v>`)},
		"in every inline text": {"xl/worksheets/sheet1.xml": corner(`t="inlineStr"><is><t>` + pieces(2, 50<<10) + `</t></is>`)},
	} {
		data := testBookAs(t, zip.Store, parts)
		var body []byte
		var err error
		used := allocated(func() { body, err = RenderSheet(t.Context(), data) })
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if used > most {
			t.Errorf("%s: allocated %d MiB", name, used>>20)
		}
		var out Sheet
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Rows) != sheetRows || out.Rows[0][0] != want || out.Rows[sheetRows-1][sheetColumns-1] != want {
			t.Errorf("%s: %q", name, out.Rows)
		}
	}
}

func TestRenderSheetJoinsRunsWithoutKeepingThem(t *testing.T) {
	out := rendered(t, testBookAs(t, zip.Store, map[string]string{"xl/worksheets/sheet1.xml": testSheet(
		`<row r="1"><c r="A1" t="inlineStr"><is><r><t>To</t></r><r/><r><t>tal</t></r></is></c><c r="B1" t="inlineStr"><is>` + strings.Repeat(`<r><t>ab</t></r>`, 5000) + `</is></c></row>`)}))
	if out.Rows[0][0] != "Total" || out.Rows[0][1] != strings.Repeat("ab", 39)+"a…" {
		t.Fatalf("%q", out.Rows)
	}
}

// Worksheets that are not drawn do not decide whether the first one is.
func TestRenderSheetIgnoresTheSizeOfOtherSheets(t *testing.T) {
	out := rendered(t, testBookAs(t, zip.Store, map[string]string{
		"xl/worksheets/sheet1.xml": testSheet(`<row r="1"><c r="A1"><v>7</v></c></row>`),
		"xl/worksheets/sheet2.xml": testSheet(strings.Repeat(`<c/>`, 1_100_000)),
	}))
	if out.Rows[0][0] != "7" {
		t.Fatalf("%+v", out)
	}
}

func TestRenderSheetDropsTextDirectionControls(t *testing.T) {
	out := rendered(t, testBook(t, map[string]string{"xl/worksheets/sheet1.xml": testSheet(
		"<row r=\"1\"><c r=\"A1\" t=\"str\"><v>a\u202eb\u2066c\u2069 \u05e9</v></c></row>")}))
	if out.Rows[0][0] != "abc \u05e9" {
		t.Fatalf("%q", out.Rows[0][0])
	}
}

// Ordinary markup passes the scan unchanged, whatever the size of the reads.
func TestMarkupScanAcceptsWhatTheDecoderReads(t *testing.T) {
	text := `<?xml version="1.0"?><!-- <a> > - -><b> --><r a="1 > 0 / '" b='"/>'>` +
		strings.Repeat(`<x/><y a="/"></y><![CDATA[</r>]] ><z>]]><?p <q> ? > ?>a = b > c`, 200) + `</r>`
	for _, size := range []int{1, 7, 4096} {
		scan := markupScan{}
		for rest := text; rest != ""; {
			n := min(size, len(rest))
			if err := scan.scan([]byte(rest[:n])); err != nil {
				t.Fatalf("reads of %d: %v", size, err)
			}
			rest = rest[n:]
		}
		if scan.depth != 0 || scan.state != inText {
			t.Fatalf("reads of %d: depth %d, state %d", size, scan.depth, scan.state)
		}
	}
	d := xml.NewDecoder(strings.NewReader(text))
	for {
		if _, err := d.Token(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
}

func TestMarkupScanRefusesADocumentType(t *testing.T) {
	data := testBook(t, map[string]string{"xl/worksheets/sheet1.xml": `<!DOCTYPE a [<!ENTITY b "c">]>` + testSheet(`<row r="1"><c r="A1"><v>1</v></c></row>`)})
	if _, err := RenderSheet(t.Context(), data); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}
