package sheetedit

import (
	"encoding/json"
	"errors"
	"testing"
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
