package sheetedit

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

func TestSortAndFilterRefusalsNameTheParameter(t *testing.T) {
	for request, want := range map[string]string{
		`{"sheet":"Data","sort":{"range":"A1:B5","by":[{"column":"A"}]}}`:                                                    "sheets[0].sort.header: say whether",
		`{"sheet":"Data","sort":{"range":"A1:B5","header":true}}`:                                                            "sheets[0].sort.by: 1 to 5",
		`{"sheet":"Data","sort":{"range":"A1:B5","header":true,"by":[{"column":"C"}]}}`:                                      "sheets[0].sort.by[0].column: one column of A1:B5",
		`{"sheet":"Data","sort":{"range":"A1:B5","header":true,"by":[{"column":"A"},{"column":"a"}]}}`:                       "sheets[0].sort.by[1].column: this column is named already",
		`{"sheet":"Data","sort":{"range":"A1:B5","header":true,"by":[{"column":"A","order":"down"}]}}`:                       "sheets[0].sort.by[0].order: it is one of",
		`{"name":"New","sort":{"range":"A1:B5","header":true,"by":[{"column":"A"}]}}`:                                        "sheets[0].sort: a new sheet",
		`{"sheet":"Data","delete":true,"filter":{"delete":true}}`:                                                            "sheets[0].filter: a deleted sheet",
		`{"sheet":"Data","cells":[{"at":"D1","values":[[1]]}],"sort":{"range":"A1:B5","header":true,"by":[{"column":"A"}]}}`: "sheets[0].sort: sorting moves cells",
		`{"sheet":"Data","filter":{}}`:                                                        "sheets[0].filter.range: the list to filter",
		`{"sheet":"Data","filter":{"delete":true,"range":"A1:B5"}}`:                           "sheets[0].filter.delete: a deleted filter",
		`{"sheet":"Data","filter":{"delete":true}}`:                                           "sheets[0].filter: this sheet has no filter",
		`{"sheet":"Data","filter":{"range":"A1:B5","show":[{"column":"A","values":[]}]}}`:     "sheets[0].filter.show[0].values: 1 to 200",
		`{"sheet":"Data","filter":{"range":"A1:B5","show":[{"column":"A","values":[true]}]}}`: "sheets[0].filter.show[0].values[0]: a text",
		`{"sheet":"Data","filter":{"range":"A1:B5","show":[{"column":"A","values":["x"]}]}}`:  `sheets[0].filter: no cell of column A holds "x"`,
		`{"sheet":"Hidden","filter":{"range":"A1:B5"}}`:                                       "sheets[0].filter: its sheet is hidden",
	} {
		_, err := planOf(t, outline(), `{"sheets":[`+request+`]}`)
		var p *Problem
		if !errors.As(err, &p) || !strings.HasPrefix(p.Error(), want) {
			t.Errorf("%s\n got %v\nwant %s", request, err, want)
		}
	}
}

// A new list and its filter in one call: the filter sees what is written.
func TestFilterOfANewList(t *testing.T) {
	plan, err := planOf(t, outline(), `{"sheets":[{"name":"List","cells":[{"at":"A1","values":[["Name","City"],["a","Brno"],["b","Praha"],["c",null]]}],"filter":{"range":"A1:B4","show":[{"column":"b","values":["Brno",null]}]}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var got []Command
	for _, c := range plan.Commands {
		if strings.HasPrefix(c.ID, "data.") {
			got = append(got, Command{ID: c.ID, Params: c.Params})
		}
	}
	want := []Command{{ID: "data.filter", Params: map[string]any{"range": "A1:B4"}}, {ID: "data.filterBy", Params: map[string]any{"column": "B", "values": []any{"Brno"}, "blanks": true}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	f := plan.Change.Sheets[len(plan.Change.Sheets)-1].Filter
	if f == nil || f.Area != (sheetproof.Area{Col1: 1, Row1: 1, Col2: 2, Row2: 4}) || len(f.Show) != 1 || !f.Show[0].Blanks {
		t.Errorf("%+v", f)
	}
}

func TestSortLanguageValidation(t *testing.T) {
	for _, lang := range []string{`"de"`, `"CS"`, `""`, `null`, `42`} {
		_, err := planOf(t, outline(), `{"sheets":[{"sheet":"Data","sort":{"range":"A1:B5","header":true,"language":`+lang+`,"by":[{"column":"A"}]}}]}`)
		if err == nil || !strings.Contains(err.Error(), "sort.language: use cs, sk or en") {
			t.Errorf("language %s: %v", lang, err)
		}
	}
}
