package pdfcraft

import (
	"encoding/json"
	"testing"
)

// What form_fields says after form_fill, against what was asked for.
func TestAFieldHoldsWhatWasAsked(t *testing.T) {
	const (
		radio  = `"type":"radio","export_values":["S","M","L"],`
		twins  = `"type":"radio","export_values":["Yes","Yes","No"],`
		check  = `"type":"checkbox","export_values":["Yes"],`
		checks = `"type":"checkbox","export_values":["a","b"],"options":["a","b"],`
		combo  = `"type":"combo","options":[{"value":"cz","label":"Česko"},{"value":"fr","label":"Francie"},{"value":"fr","label":"Korsika"}],`
		list   = `"type":"list","options":[{"value":"1","label":"2"},{"value":"2","label":"3"}],`
	)
	for _, c := range []struct {
		field, want string
		match       int
	}{
		{radio + `"value":"S","on_widgets":[1]`, `"S"`, formSame},
		{radio + `"value":"M","on_widgets":[2]`, `"S"`, formDiffers}, // the choice from before
		{radio + `"value":"S","on_widgets":[2]`, `"S"`, formDiffers},
		{radio + `"value":"S"`, `"S"`, formDiffers},
		{radio + `"value":"M","on_widgets":[2]`, `"2"`, formDiffers}, // no such name
		{radio + `"value":"M","on_widgets":[2]`, `{"widget":2}`, formSame},
		{radio + `"value":"M","on_widgets":[2]`, `{"widget":1}`, formDiffers},
		{radio + `"value":"M","on_widgets":[2]`, `{"widget":9}`, formDiffers},
		{radio + `"value":"M","on_widgets":[2]`, `{}`, formDiffers},
		{radio + `"value":null,"on_widgets":[]`, `null`, formSame},
		{radio + `"value":"M","on_widgets":[2]`, `null`, formDiffers},
		{twins + `"value":"Yes","on_widgets":[1]`, `{"widget":2}`, formDiffers},
		{twins + `"value":"Yes","on_widgets":[1,2]`, `{"widget":2}`, formSame},
		{twins + `"value":"Yes","on_widgets":[1,3]`, `"Yes"`, formDiffers},
		{`"type":"radio","export_values":["1.0","2.0"],"value":"1.0","on_widgets":[1]`, `1`, formSame},
		{`"type":"radio","export_values":["1.0","2.0"],"value":"2.0","on_widgets":[2]`, `1`, formDiffers},

		{check + `"value":true`, `true`, formSame},
		{check + `"value":false`, `true`, formDiffers},
		{check + `"value":true`, `false`, formDiffers},
		{check + `"value":true`, `{"widget":1}`, formSame},
		{check + `"value":true`, `{"widget":2}`, formDiffers},
		{check + `"value":true`, `"Yes"`, formSame},
		{check + `"value":true`, `"Off"`, formDiffers},
		{check + `"value":true`, `"No idea"`, formDiffers},
		{checks + `"value":true,"checked":"a"`, `"b"`, formDiffers},
		{checks + `"value":true,"checked":"b"`, `"b"`, formSame},
		{checks + `"value":true,"checked":"b"`, `{"widget":2}`, formSame},
		{checks + `"value":true,"checked":"a"`, `{"widget":2}`, formDiffers},
		{checks + `"value":true,"checked":"a"`, `"1"`, formDiffers},
		// The options are the buttons' states here, not the names in export_values.
		{`"type":"checkbox","export_values":["1","2"],"options":["0","1"],"value":true,"checked":"1"`, `{"widget":1}`, formDiffers},

		{combo + `"value":"cz","selected":[1]`, `"cz"`, formSame},
		{combo + `"value":"cz","selected":[1]`, `"Česko"`, formOtherName},
		{combo + `"value":"cz","selected":[1]`, `"Francie"`, formDiffers},
		{combo + `"value":"fr","selected":[2]`, `"Korsika"`, formDiffers}, // the other one of the same value
		{combo + `"value":"fr","selected":[3]`, `"Korsika"`, formOtherName},
		{combo + `"value":"Praha","selected":[]`, `"Praha"`, formSame},
		{combo + `"value":null,"selected":[]`, `""`, formSame},
		{combo + `"value":"cz","selected":[1]`, `""`, formDiffers},
		{list + `"value":"1","selected":[1]`, `"2"`, formDiffers}, // 2 is a value before it is a label
		{list + `"value":["2","1"],"selected":[1,2]`, `["1","2"]`, formSame},
		{list + `"value":["2"],"selected":[2]`, `["1","2"]`, formDiffers},
		{list + `"value":["1","2"],"selected":[1,2]`, `["2"]`, formDiffers},

		{`"type":"text","value":"a\nb"`, `"a\r\nb"`, formSame},
		{`"type":"text","value":"12"`, `12`, formSame},
		{`"type":"text","value":null`, `""`, formSame},
		{`"type":"text","value":"was"`, `""`, formDiffers},
		{`"type":"text","value":"was"`, `{"widget":1}`, formDiffers},
	} {
		var f formField
		var want any
		if err := json.Unmarshal([]byte(`{`+c.field+`}`), &f); err != nil {
			t.Fatal(c.field, err)
		}
		if err := json.Unmarshal([]byte(c.want), &want); err != nil {
			t.Fatal(c.want, err)
		}
		if got := f.holds(want); got != c.match {
			t.Errorf("%s asked %s: %d, want %d", c.field, c.want, got, c.match)
		}
	}
}
