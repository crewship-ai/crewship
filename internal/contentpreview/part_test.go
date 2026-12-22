package contentpreview

import (
	"archive/zip"
	"encoding/xml"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
)

// allocated is how many bytes fn allocates in total.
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
