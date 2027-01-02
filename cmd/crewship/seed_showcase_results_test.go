package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
)

type showcaseCell struct {
	Ref     string  `xml:"r,attr"`
	Type    string  `xml:"t,attr"`
	Formula *string `xml:"f"`
	Value   string  `xml:"v"`
	Text    string  `xml:"is>t"`
}

// A viewer shows the results a workbook stores and does not calculate them, so
// a sample without them has empty totals. The results are the ones the engine
// calculated in the native document the workbook is made from.
func TestShowcaseSheetsStoreFormulaResults(t *testing.T) {
	var files []string
	for _, c := range seeddata.ShowcaseCrafts {
		if strings.HasSuffix(c.File, ".xlsx") {
			files = append(files, c.File)
		}
	}
	if len(files) == 0 {
		t.Fatal("no sample workbook in the catalogue")
	}
	for _, file := range files {
		t.Run(path.Base(file), func(t *testing.T) {
			native := nativeShowcaseCells(t, "seeddata/showcase/"+strings.TrimSuffix(file, ".xlsx")+".json")
			formulas, cells := 0, showcaseWorkbookCells(t, file)
			for _, c := range cells {
				want, ok := native[c.Ref]
				if !ok {
					t.Errorf("%s is not in the native document", c.Ref)
					continue
				}
				got := c.Value
				if c.Text != "" {
					got = c.Text
				}
				if c.Formula != nil {
					formulas++
					if *c.Formula != want.formula {
						t.Errorf("%s: formula %q, native document has %q", c.Ref, *c.Formula, want.formula)
					}
				}
				if number, isNumber := want.value.(float64); isNumber {
					if stored, err := strconv.ParseFloat(got, 64); err != nil || stored != number {
						t.Errorf("%s: stores %q, want %v", c.Ref, got, number)
					}
				} else if got != fmt.Sprint(want.value) {
					t.Errorf("%s: stores %q, want %v", c.Ref, got, want.value)
				}
			}
			if formulas == 0 || len(cells) != len(native) {
				t.Errorf("%d formulas, %d of %d cells", formulas, len(cells), len(native))
			}
		})
	}
}

func showcaseWorkbookCells(t *testing.T, file string) []showcaseCell {
	t.Helper()
	b := seeddata.ShowcaseFile(file)
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	read := func(part *zip.File, into any) {
		t.Helper()
		r, err := part.Open()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if err := xml.NewDecoder(r).Decode(into); err != nil {
			t.Fatal(err)
		}
	}
	// A cell of type "s" holds the position of its text in this list.
	var shared struct {
		Items []struct {
			Text string   `xml:"t"`
			Runs []string `xml:"r>t"`
		} `xml:"si"`
	}
	for _, part := range z.File {
		if part.Name == "xl/sharedStrings.xml" {
			read(part, &shared)
		}
	}
	var out []showcaseCell
	for _, part := range z.File {
		if !strings.HasPrefix(part.Name, "xl/worksheets/") || !strings.HasSuffix(part.Name, ".xml") {
			continue
		}
		var sheet struct {
			Cells []showcaseCell `xml:"sheetData>row>c"`
		}
		read(part, &sheet)
		for _, c := range sheet.Cells {
			if c.Type == "s" {
				n, err := strconv.Atoi(c.Value)
				if err != nil || n < 0 || n >= len(shared.Items) {
					t.Fatalf("%s: no shared text %q", c.Ref, c.Value)
				}
				c.Text = shared.Items[n].Text + strings.Join(shared.Items[n].Runs, "")
			}
			// A cell with only a style holds nothing to compare.
			if c.Formula != nil || c.Value != "" || c.Text != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

type nativeShowcaseCell struct {
	formula string
	value   any
}

// nativeShowcaseCells reads the only sheet of a native document. Its rows and
// columns count from zero.
func nativeShowcaseCells(t *testing.T, file string) map[string]nativeShowcaseCell {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Sheets []struct {
			Cells struct {
				Bands map[string]struct {
					Rows map[string]map[string]struct {
						Value   struct{ V any }
						Formula *struct{ Text string }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Sheets) != 1 {
		t.Fatalf("%s has %d sheets", file, len(doc.Sheets))
	}
	out := map[string]nativeShowcaseCell{}
	for _, band := range doc.Sheets[0].Cells.Bands {
		for row, cells := range band.Rows {
			for column, cell := range cells {
				r, rowErr := strconv.Atoi(row)
				c, columnErr := strconv.Atoi(column)
				if rowErr != nil || columnErr != nil || c > 25 {
					t.Fatalf("cell %s,%s", row, column)
				}
				if cell.Value.V == nil {
					continue
				}
				entry := nativeShowcaseCell{value: cell.Value.V}
				if cell.Formula != nil {
					entry.formula = cell.Formula.Text
				}
				out[string(rune('A'+c))+strconv.Itoa(r+1)] = entry
			}
		}
	}
	return out
}
