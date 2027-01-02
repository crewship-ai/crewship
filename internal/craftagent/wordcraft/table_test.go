package wordcraft

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// table is a native table; the last column is aligned right.
func table(rows ...[]string) map[string]any {
	var out []any
	for i, row := range rows {
		var cells []any
		for j, text := range row {
			props := `{}`
			if j == len(row)-1 {
				props = `{"align":"right"}`
			}
			p := para(text, "props", props)
			if text == "" {
				p["runs"] = []any{}
			}
			cells = append(cells, map[string]any{"props": map[string]any{"span": 1, "vmerge": "none"}, "blocks": []any{p}})
		}
		out = append(out, map[string]any{"props": map[string]any{"header": i == 0 && len(rows) > 1}, "cells": cells})
	}
	return map[string]any{"kind": "table", "props": map[string]any{"style": "TableGrid"}, "rows": out}
}

func priceList() map[string]any {
	return doc(para("Price list"), table([]string{"Item", "Price"}, []string{"Advice", "100"}, []string{"Work", "200"}, []string{"Total", "300"}), para("End."))
}

func cellOf(d map[string]any, row, col int) map[string]any {
	return rowOf(d, row)["cells"].([]any)[col].(map[string]any)
}

func rowOf(d map[string]any, row int) map[string]any {
	return body(d)[1]["rows"].([]any)[row].(map[string]any)
}

func paraOf(d map[string]any, row, col int) map[string]any {
	return cellOf(d, row, col)["blocks"].([]any)[0].(map[string]any)
}

func TestReadDocumentShowsTheTextsOfATable(t *testing.T) {
	d := priceList()
	cellOf(d, 2, 0)["props"] = map[string]any{"span": 2}
	cellOf(d, 2, 1)["blocks"] = []any{para("200"), para("net")}
	m, err := parseModel(raw(t, d))
	if err != nil {
		t.Fatal(err)
	}
	out, err := readResult([]byte(`{"blocks":[{"index":0,"type":"paragraph","text":"Price list"},{"index":1,"type":"table"}]}`), readParams{Limit: 10}, nil, nil, map[int]*readTable{1: m.body[1].readTable()}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"rows":[["Item","Price"],["Advice","100"],["Work","200\nnet"],["Total","300"]]`, `"rows_total":4`, `"header_rows":1`, `"merged_cells":true`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("no %s in %s", want, out)
		}
	}
	if strings.Count(string(out), "rows_total") != 1 {
		t.Errorf("a paragraph has rows: %s", out)
	}
	var long [][]string
	for range 100 {
		long = append(long, []string{strings.Repeat("ž", 400), "x"})
	}
	m, _ = parseModel(raw(t, doc(table(long...))))
	r := m.body[0].readTable()
	if !r.RowsTruncated || r.RowsTotal != 100 || len(r.Rows) == 0 || len(r.Rows) > 40 || !strings.HasSuffix(r.Rows[0][0], "ž…") {
		t.Errorf("%d of %d rows, %v", len(r.Rows), r.RowsTotal, r.RowsTruncated)
	}
}

func TestATableEditIsPlannedFromTheLastRowUp(t *testing.T) {
	m, err := parseModel(raw(t, priceList()))
	if err != nil {
		t.Fatal(err)
	}
	p, err := planTableEdit(m, json.RawMessage(`{"table":1,"cells":[{"row":4,"column":2,"text":"350","first_cell":"Total"}],"add_rows":[{"after":3,"cells":["Travel","50"],"first_cell":"Work"},{"after":1,"cells":["First"],"first_cell":"Item"}],"delete_rows":[{"row":2,"first_cell":"Advice"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range p.commands {
		got = append(got, c.name+string(c.params))
	}
	want := []string{
		`select.range{"anchor":{"off":0,"path":[1,3,1,0],"story":"body"},"focus":{"off":3,"path":[1,3,1,0],"story":"body"}}`, `text.insert{"text":"350"}`,
		`caret.set{"pos":{"off":0,"path":[1,2,0,0],"story":"body"}}`, `table.insertRowBelow{}`,
		`caret.set{"pos":{"off":0,"path":[1,3,0,0],"story":"body"}}`, `text.insert{"text":"Travel"}`,
		`caret.set{"pos":{"off":0,"path":[1,3,1,0],"story":"body"}}`, `para.align{"value":"right"}`, `text.insert{"text":"50"}`,
		`caret.set{"pos":{"off":0,"path":[1,1,0,0],"story":"body"}}`, `table.deleteRow{}`,
		`caret.set{"pos":{"off":0,"path":[1,1,0,0],"story":"body"}}`, `table.insertRowAbove{}`,
		`caret.set{"pos":{"off":0,"path":[1,1,0,0],"story":"body"}}`, `text.insert{"text":"First"}`,
		`caret.set{"pos":{"off":0,"path":[1,1,1,0],"story":"body"}}`, `para.align{"value":"right"}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
	if s := fmt.Sprint(p.changes); s != "[{table_cells p:1 1} {table_rows_added p:1 2} {table_rows_deleted p:1 1}]" {
		t.Error(s)
	}
	if p, err := planTableEdit(m, json.RawMessage(`{"table":1,"cells":[{"row":2,"column":1,"text":"Advice","first_cell":"Advice"}]}`)); err != nil || len(p.commands) != 0 {
		t.Errorf("the same text: %v %v", p.commands, err)
	}
}

func TestATableEditThatCannotBeDoneIsRefused(t *testing.T) {
	d := priceList()
	cellOf(d, 1, 1)["blocks"] = []any{para("100"), para("net")}
	paraOf(d, 2, 0)["objects"] = []any{map[string]any{"type": "bookmarkStart"}}
	paraOf(d, 3, 1)["runs"] = []any{map[string]any{"len": 1, "props": map[string]any{"bold": true}}, map[string]any{"len": 2}}
	merged := priceList()
	cellOf(merged, 1, 0)["props"] = map[string]any{"span": 1, "vmerge": "restart"}
	cellOf(merged, 2, 0)["props"] = map[string]any{"span": 1, "vmerge": "continue"}
	for _, c := range []struct {
		d              map[string]any
		params, reason string
	}{
		{d, `{"table":1}`, craftagent.ReasonInvalid},
		{d, `{"table":0,"delete_rows":[{"row":1,"first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":9,"delete_rows":[{"row":1,"first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":0,"column":1,"text":"x","first_cell":"x"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":1,"column":3,"text":"x","first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":1,"column":1,"first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":1,"column":1,"text":"a\nb","first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":1,"column":1,"text":"a","first_cell":"Item"},{"row":1,"column":1,"text":"b","first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":1,"column":1,"text":"a","first_cell":"Item"}],"delete_rows":[{"row":1,"first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"add_rows":[{"after":0,"cells":["a"],"first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"add_rows":[{"after":5,"cells":["a"],"first_cell":"x"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"add_rows":[{"after":2,"cells":["a","b","c"],"first_cell":"Advice"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":1,"first_cell":"Item","column":1,"text":"Item"},{"row":1,"first_cell":"Item","column":1,"text":"b"}]}`, craftagent.ReasonInvalid}, // the first one changes nothing
		{d, `{"table":1,"cells":[{"row":1,"first_cell":"Item","column":1,"text":"Item"}],"delete_rows":[{"row":1,"first_cell":"Item"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":4,"column":1,"text":"a"}]}`, craftagent.ReasonInvalid}, // no first_cell
		{d, `{"table":1,"add_rows":[{"after":3,"cells":["a"]}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"delete_rows":[{"row":2}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"delete_rows":[2]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":4,"first_cell":"Work","column":1,"text":"a"}]}`, craftagent.ReasonVersionMoved},
		{d, `{"table":1,"add_rows":[{"after":3,"first_cell":"Total","cells":["a"]}]}`, craftagent.ReasonVersionMoved},
		{d, `{"table":1,"add_rows":[{"after":0,"first_cell":"Advice","cells":["a"]}]}`, craftagent.ReasonVersionMoved},
		{d, `{"table":1,"delete_rows":[{"row":2,"first_cell":"Work"}]}`, craftagent.ReasonVersionMoved},
		{priceList(), `{"table":1,"delete_rows":[{"row":1,"first_cell":"Item"},{"row":2,"first_cell":"Advice"},{"row":3,"first_cell":"Work"},{"row":4,"first_cell":"Total"}]}`, craftagent.ReasonInvalid},
		{d, `{"table":1,"cells":[{"row":2,"column":2,"text":"x","first_cell":"Advice"}]}`, craftagent.ReasonNotSavable}, // two paragraphs
		{d, `{"table":1,"cells":[{"row":3,"column":1,"text":"x","first_cell":"Work"}]}`, craftagent.ReasonNotSavable},   // a bookmark
		{d, `{"table":1,"cells":[{"row":4,"column":2,"text":"x","first_cell":"Total"}]}`, craftagent.ReasonNotSavable},  // two formats
		{d, `{"table":1,"delete_rows":[{"row":3,"first_cell":"Work"}]}`, craftagent.ReasonNotSavable},
		{merged, `{"table":1,"delete_rows":[{"row":4,"first_cell":"Total"}]}`, craftagent.ReasonNotSavable},
		{merged, `{"table":1,"add_rows":[{"after":4,"cells":["a"],"first_cell":"Total"}]}`, craftagent.ReasonNotSavable},
		{merged, `{"table":1,"cells":[{"row":3,"column":1,"text":"x","first_cell":"Work"}]}`, craftagent.ReasonNotSavable},
		{merged, `{"table":1,"cells":[{"row":2,"column":1,"text":"x","first_cell":"Advice"}]}`, ""},
	} {
		m, err := parseModel(raw(t, c.d))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := planTableEdit(m, json.RawMessage(c.params)); reason(err) != c.reason {
			t.Errorf("%s: %v", c.params, err)
		}
	}
}

func TestATableIsSavedOnlyAsAskedFor(t *testing.T) {
	const params = `{"table":1,"cells":[{"row":4,"column":2,"text":"350","first_cell":"Total"}],"add_rows":[{"after":3,"cells":["Travel","50"],"first_cell":"Work"}],"delete_rows":[{"row":2,"first_cell":"Advice"}]}`
	want := func() map[string]any {
		return doc(para("Price list"), table([]string{"Item", "Price"}, []string{"Work", "200"}, []string{"Travel", "50"}, []string{"Total", "350"}), para("End."))
	}
	for name, c := range map[string]struct {
		change func(d map[string]any)
		ok     bool
	}{
		"as asked":            {func(map[string]any) {}, true},
		"a mark's formatting": {func(d map[string]any) { paraOf(d, 3, 1)["mark"] = map[string]any{"bold": true} }, false},
		"a second paragraph": {func(d map[string]any) {
			cellOf(d, 3, 1)["blocks"] = append(cellOf(d, 3, 1)["blocks"].([]any), para(""))
		}, false},
		"an object":   {func(d map[string]any) { paraOf(d, 3, 1)["objects"] = []any{map[string]any{"type": "image"}} }, false},
		"a new field": {func(d map[string]any) { paraOf(d, 3, 1)["list"] = 1 }, false},
		"a tracked change": {func(d map[string]any) {
			paraOf(d, 3, 1)["runs"] = []any{map[string]any{"len": 3, "props": map[string]any{"ins": 0}}}
		}, false},
		"new row, a table in it":  {func(d map[string]any) { cellOf(d, 2, 0)["blocks"] = []any{table([]string{"Travel"})} }, false},
		"new row, two paragraphs": {func(d map[string]any) { cellOf(d, 2, 0)["blocks"] = []any{para("Travel"), para("")} }, false},
		"new row, an object":      {func(d map[string]any) { paraOf(d, 2, 0)["objects"] = []any{map[string]any{"type": "image"}} }, false},
		"new row, bold": {func(d map[string]any) {
			paraOf(d, 2, 0)["runs"] = []any{map[string]any{"len": 6, "props": map[string]any{"bold": true}}}
		}, false},
		"new row, a list": {func(d map[string]any) { paraOf(d, 2, 0)["props"] = map[string]any{"numbering": 1} }, false},
		"another cell":    {func(d map[string]any) { cellOf(d, 1, 0)["blocks"] = []any{para("Werk")} }, false},
		"another text":    {func(d map[string]any) { paraOf(d, 3, 1)["text"] = "351" }, false},
		"lost alignment":  {func(d map[string]any) { paraOf(d, 3, 1)["props"] = map[string]any{} }, false},
		"lost bold": {func(d map[string]any) {
			paraOf(d, 3, 1)["runs"] = []any{map[string]any{"len": 3, "props": map[string]any{"bold": true}}}
		}, false},
		"new row not aligned":   {func(d map[string]any) { paraOf(d, 2, 1)["props"] = map[string]any{} }, false},
		"new row is a header":   {func(d map[string]any) { rowOf(d, 2)["props"] = map[string]any{"header": true} }, false},
		"new row, other text":   {func(d map[string]any) { paraOf(d, 2, 0)["text"] = "Trave1" }, false},
		"a header lost":         {func(d map[string]any) { rowOf(d, 0)["props"] = map[string]any{"header": false} }, false},
		"a row too many":        {func(d map[string]any) { body(d)[1]["rows"] = append(body(d)[1]["rows"].([]any), rowOf(d, 1)) }, false},
		"a row too few":         {func(d map[string]any) { body(d)[1]["rows"] = body(d)[1]["rows"].([]any)[:3] }, false},
		"another table style":   {func(d map[string]any) { body(d)[1]["props"] = map[string]any{"style": "Normal"} }, false},
		"another block as well": {func(d map[string]any) { body(d)[2] = para("The end.") }, false},
	} {
		d := want()
		c.change(d)
		err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: "edit_table"}, craftagent.Call{Params: json.RawMessage(params)}, raw(t, priceList()), raw(t, d))
		if (err == nil) != c.ok {
			t.Errorf("%s: %+v", name, craftagent.AsRefusal(err))
		}
	}
}

// An emptied cell and a filled empty one are checked like any other.
func TestAnEmptiedCellKeepsEverythingElse(t *testing.T) {
	blue := map[string]any{"color": "blue"}
	start := func() map[string]any {
		d := priceList()
		paraOf(d, 1, 0)["runs"] = []any{map[string]any{"len": 6, "props": blue}}
		paraOf(d, 2, 0)["text"], paraOf(d, 2, 0)["runs"], paraOf(d, 2, 0)["mark"] = "", []any{}, blue
		return d
	}
	const params = `{"table":1,"cells":[{"row":2,"first_cell":"Advice","column":1,"text":""},{"row":3,"first_cell":"","column":1,"text":"Work"}]}`
	for name, c := range map[string]struct {
		change func(d map[string]any)
		ok     bool
	}{
		"as the engine writes it": {func(map[string]any) {}, true},
		"emptied, a run left":     {func(d map[string]any) { paraOf(d, 1, 0)["runs"] = []any{map[string]any{"len": 1}} }, false},
		"emptied, an object left": {func(d map[string]any) { paraOf(d, 1, 0)["objects"] = []any{map[string]any{"type": "image"}} }, false},
		"emptied, another mark":   {func(d map[string]any) { paraOf(d, 1, 0)["mark"] = map[string]any{"bold": true} }, false},
		"emptied, two paragraphs": {func(d map[string]any) { cellOf(d, 1, 0)["blocks"] = []any{para(""), para("")} }, false},
		"emptied, other props":    {func(d map[string]any) { paraOf(d, 1, 0)["props"] = map[string]any{"align": "center"} }, false},
		"filled, not blue":        {func(d map[string]any) { paraOf(d, 2, 0)["runs"] = []any{map[string]any{"len": 4}} }, false},
		"filled, a tracked change": {func(d map[string]any) {
			paraOf(d, 2, 0)["runs"] = []any{map[string]any{"len": 4, "props": map[string]any{"color": "blue", "ins": 0}}}
		}, false},
	} {
		d := start()
		paraOf(d, 1, 0)["text"], paraOf(d, 1, 0)["runs"], paraOf(d, 1, 0)["mark"] = "", []any{}, blue
		paraOf(d, 2, 0)["text"], paraOf(d, 2, 0)["runs"] = "Work", []any{map[string]any{"len": 4, "props": blue}}
		c.change(d)
		if err := verifyTable(json.RawMessage(params), raw(t, start()), raw(t, d)); (err == nil) != c.ok {
			t.Errorf("%s: %+v", name, craftagent.AsRefusal(err))
		}
	}
}

func TestAStaleCallGetsTheCurrentText(t *testing.T) {
	d := priceList()
	long := strings.Repeat("ž", maxReadCell)
	paraOf(d, 1, 0)["text"], paraOf(d, 1, 0)["runs"] = long, []any{map[string]any{"len": len(long)}}
	m, err := parseModel(raw(t, d))
	if err != nil {
		t.Fatal(err)
	}
	_, err = planTableEdit(m, json.RawMessage(`{"table":1,"delete_rows":[{"row":3,"first_cell":"Advice"}]}`))
	detail, _ := craftagent.AsRefusal(err).Detail.(map[string]string)
	if detail["current"] != "Work" || !strings.Contains(detail["problem"], "row 3") {
		t.Errorf("%+v", detail)
	}
	// The text comes back as the reading cut it.
	shown := m.body[1].readTable().Rows[1][0]
	params, _ := json.Marshal(map[string]any{"table": 1, "delete_rows": []any{map[string]any{"row": 2, "first_cell": shown}}})
	if _, err := planTableEdit(m, params); err != nil || shown == long {
		t.Errorf("as read: %+v", craftagent.AsRefusal(err))
	}
}

func TestAnEditThatIsTooLargeAsksToBeSplit(t *testing.T) {
	d := priceList()
	d["settings"] = map[string]any{}
	var cells []any
	for i := range 40 {
		cells = append(cells, map[string]any{"after": 3, "first_cell": "Work", "cells": []string{strings.Repeat("x", 30<<10), fmt.Sprint(i)}})
	}
	params, _ := json.Marshal(map[string]any{"table": 1, "add_rows": cells})
	_, err := (&Adapter{}).Write(t.Context(), craftagent.Document{}, craftagent.Call{Tool: "edit_table", Params: params}, raw(t, d)) // no engine: the refusal comes first
	r := craftagent.AsRefusal(err)
	if r == nil || r.Reason != craftagent.ReasonTooLarge || !strings.Contains(r.Hint, "Split it") {
		t.Errorf("%+v", r)
	}
}

// Replacing all of a bold text makes the paragraph's mark bold as well: the
// total of a price list was refused for that.
func TestAReplacedBoldTextMayMakeItsMarkBold(t *testing.T) {
	bold := map[string]any{"bold": true}
	build := func(text string, mark map[string]any) []byte {
		d := priceList()
		p := paraOf(d, 3, 1)
		p["text"], p["runs"] = text, []any{map[string]any{"len": len(text), "props": bold}}
		if mark != nil {
			p["mark"] = mark
		}
		return raw(t, d)
	}
	params := json.RawMessage(`{"table":1,"cells":[{"row":4,"first_cell":"Total","column":2,"text":"350"}]}`)
	for name, c := range map[string]struct {
		mark map[string]any
		ok   bool
	}{"no mark": {nil, true}, "as the text": {bold, true}, "another": {map[string]any{"italic": true}, false}} {
		if err := verifyTable(params, build("300", nil), build("350", c.mark)); (err == nil) != c.ok {
			t.Errorf("%s: %+v", name, craftagent.AsRefusal(err))
		}
	}
}
