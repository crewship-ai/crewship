package sheetedit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
	"github.com/crewship-ai/crewship/internal/sheetresults"
)

// Every field that only the tool for Crewship's own workbooks takes is refused for
// one another program made; none is left out silently.
func TestInPlaceRefusesWhatItDoesNotDo(t *testing.T) {
	fields := func(schema string) map[string]json.RawMessage {
		t.Helper()
		var s struct {
			Properties struct {
				Sheets struct {
					Items struct {
						Properties map[string]json.RawMessage `json:"properties"`
					} `json:"items"`
				} `json:"sheets"`
			} `json:"properties"`
		}
		if err := json.Unmarshal([]byte(schema), &s); err != nil {
			t.Fatal(err)
		}
		return s.Properties.Sheets.Items.Properties
	}
	values := map[string]string{
		"name": `"New"`, "position": `2`, "hidden": `true`, "tab_color": `"#FF0000"`, "delete": `true`,
		"insert_rows": `[{"before":2}]`, "insert_columns": `[{"before":"B"}]`, "delete_rows": `["2"]`, "delete_columns": `["B"]`,
		"cells": `[{"at":"A1","values":[[1]]}]`, "merge": `["A1:B1"]`, "unmerge": `["A1:B1"]`, "charts": `[{"chart":1,"title":"x"}]`,
		"conditional_formats": `[{"range":"A1:A3","when":"greater","value":1,"fill":"#FF0000"}]`,
		"validations":         `[{"range":"A1:A3","allow":"list","items":["a","b"]}]`,
		"sort":                `{"range":"A1:B3","header":true,"by":[{"column":"A"}]}`,
		"filter":              `{"range":"A1:B3"}`,
		"print":               `{"orientation":"landscape"}`,
	}
	in := fields(InPlaceSchema)
	for name := range fields(Schema) {
		if _, ok := in[name]; ok {
			continue
		}
		value, ok := values[name]
		if !ok {
			t.Errorf("no value to try %s with", name)
			continue
		}
		r, err := Parse(json.RawMessage(`{"sheets":[{"sheet":"Data","`+name+`":`+value+`}]}`), nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var problem *Problem
		if _, err := r.ApplyInPlace(t.Context(), nil, nil); !errors.As(err, &problem) || problem.Why != OtherProgram+inPlaceInstead {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// inPlace makes the change of one sheet's entry in a workbook another program made.
func inPlace(t *testing.T, base []byte, entry string) (Result, error) {
	t.Helper()
	return inPlaceWith(t, fakeEngine{}, base, entry)
}

func inPlaceWith(t *testing.T, engine Engine, base []byte, entry string) (Result, error) {
	t.Helper()
	r, err := Parse(json.RawMessage(`{"sheets":[`+entry+`]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	return r.ApplyInPlace(t.Context(), engine, base)
}

// calculating gives every formula the next of these results, one for each file it
// is asked to calculate; the last one stays.
type calculating struct {
	fakeEngine
	results []float64
	files   int
}

func (c *calculating) Calculate(_ context.Context, file []byte, _ sheetresults.Report) ([]byte, sheetresults.Written, error) {
	v := c.results[min(c.files, len(c.results)-1)]
	c.files++
	return sheetresults.Write(file, func(string, string) (sheetresults.Value, bool) {
		return sheetresults.Value{Kind: sheetresults.Number, Number: v}, true
	})
}

func TestInPlaceFilter(t *testing.T) {
	base, err := os.ReadFile("../sheetpatch/testdata/script-made.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	out, err := inPlace(t, base, `{"sheet":"Data","freeze":"A2","filter":{"range":"A1:C7","show":[{"column":"A","values":["M2"]}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	book, err := sheetproof.Read(t.Context(), out.File)
	if err != nil {
		t.Fatal(err)
	}
	if a, picks, ok := book.Sheets[0].Filter(); !ok || !picks || a.String() != "A1:C7" {
		t.Errorf("the filter is %s, %v, %v", a, picks, ok)
	}
	if out, err = inPlace(t, out.File, `{"sheet":"Data","filter":{"delete":true}}`); err != nil {
		t.Fatal(err)
	}
	if book, err = sheetproof.Read(t.Context(), out.File); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := book.Sheets[0].Filter(); ok {
		t.Error("the filter is still there")
	}
	for entry, want := range map[string]string{
		`{"sheet":"Data","filter":{"delete":true}}`:                                                 "no filter",
		`{"sheet":"Data","filter":{"range":"A1:C10","show":[{"column":"A","values":["Nowhere"]}]}}`: "no cell of column A holds",
	} {
		var why *Problem
		if _, err := inPlace(t, base, entry); !errors.As(err, &why) || why.Param != "sheets[0].filter" || !strings.Contains(why.Why, want) || !strings.HasSuffix(why.Why, "stands in the way.") {
			t.Errorf("%s: %v", entry, err)
		}
	}
}

func TestInPlaceSort(t *testing.T) {
	base, err := os.ReadFile("../sheetpatch/testdata/invoices.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	column := func(file []byte, col int) string {
		t.Helper()
		book, err := sheetproof.Read(t.Context(), file)
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		for row := 2; row <= 7; row++ {
			all = append(all, book.Sheets[0].Shows(col, row))
		}
		return strings.Join(all, " ")
	}
	for _, c := range []struct{ by, codes string }{
		{`{"column":"C","order":"desc"}`, "0104 0021 0310 0007 0215 0098"},
		{`{"column":"C"}`, "0215 0007 0310 0021 0104 0098"},
		{`{"column":"A"}`, "0007 0021 0098 0104 0215 0310"},
		{`{"column":"B"},{"column":"D","order":"desc"}`, "0021 0098 0215 0104 0310 0007"},
	} {
		out, err := inPlaceWith(t, &calculating{results: []float64{48790.5}}, base, `{"sheet":"Faktury","sort":{"language":"cs","range":"A1:D7","header":true,"by":[`+c.by+`]}}`)
		if err != nil {
			t.Errorf("%s: %v", c.by, err)
			continue
		}
		if got := column(out.File, 1); got != c.codes {
			t.Errorf("%s: %s, want %s", c.by, got, c.codes)
		}
		if !strings.Contains(out.Saved.Checked, "order asked for") || out.Saved.SortLanguages["Faktury"] != "cs" {
			t.Errorf("%s: %+v", c.by, out.Saved)
		}
	}
	// A total that would come out as another amount stops the sort.
	const byDate = `{"sheet":"Faktury","sort":{"range":"A1:D7","header":true,"by":[{"column":"C"}]}}`
	var other *Problem
	if _, err := inPlaceWith(t, &calculating{results: []float64{48790.5, 48791}}, base, byDate); !errors.As(err, &other) || !strings.Contains(other.Why, "sorting would change results elsewhere") {
		t.Errorf("another result: %v", err)
	}
	for entry, want := range map[string]string{
		`{"sheet":"Faktury","sort":{"range":"A1:C7","header":true,"by":[{"column":"C"}]}}`:                                                                      "right beside the range",
		`{"sheet":"Faktury","sort":{"range":"A1:D7","header":true,"by":[{"column":"B"}]}}`:                                                                      "sort.language",
		`{"sheet":"Faktury","sort":{"range":"A1:D8","header":true,"by":[{"column":"C"}]}}`:                                                                      "D8 holds a formula, and in a workbook from another program only a list without formulas",
		`{"sheet":"Faktury","freeze":"A2","sort":{"range":"A1:D7","header":true,"by":[{"column":"C"}]}}`:                                                        "in a call of its own",
		`{"sheet":"Faktury","filter":{"range":"A1:D7","show":[{"column":"B","values":["Alfa"]}]},"sort":{"range":"A1:D7","header":true,"by":[{"column":"C"}]}}`: "sort first",
	} {
		var why *Problem
		if _, err := inPlace(t, base, entry); !errors.As(err, &why) || !strings.HasPrefix(why.Param, "sheets[0].") || !strings.Contains(why.Why, want) || !strings.HasSuffix(why.Why, "stands in the way.") {
			t.Errorf("%s: %v", entry, err)
		}
	}
}
