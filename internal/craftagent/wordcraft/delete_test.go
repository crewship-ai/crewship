package wordcraft

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// deleteDoc: 0 heading, 1 text, 2 table, 3 text between, 4 table, 5 the end of
// a section, 6 text, 7 bookmarked text, 8 commented text, 9 the last one.
func deleteDoc() map[string]any {
	return doc(
		para("Title", "props", `{"style":"Heading1"}`), para("Text."), table([]string{"a"}), para("Between."), table([]string{"b"}),
		para("", "section", `{"pageW":612}`), para("After the section."),
		para("Marked.", "objects", `[{"type":"bookmarkStart","name":"_Toc1"},{"type":"bookmarkEnd","name":"_Toc1"}]`),
		para("Discussed.", "objects", `[{"type":"commentStart","id":0},{"type":"commentEnd","id":0}]`),
		para("The end."),
	)
}

func TestWhatCanBeDeleted(t *testing.T) {
	m, err := parseModel(raw(t, deleteDoc()))
	if err != nil {
		t.Fatal(err)
	}
	for params, want := range map[string]struct{ reason, commands string }{
		`{"first":1,"expect":"Text."}`:                                         {"", "select.range text.delete"},
		`{"first":0,"expect":"Title"}`:                                         {"", "select.range text.delete text.delete"}, // nothing before it
		`{"first":1,"expect":"Text.","last":2,"expect_last":"a"}`:              {"", "caret.set table.deleteTable select.range text.delete"},
		`{"first":2,"expect":"a"}`:                                             {"", "caret.set table.deleteTable"},
		`{"first":3,"expect":"Between.","last":4,"expect_last":"b"}`:           {"", "caret.set table.deleteTable select.range text.delete text.delete"},
		`{"first":6,"expect":"After the section."}`:                            {"", "select.range text.delete text.delete"}, // not joined to the section's end
		`{"first":7,"expect":"Marked.","with_objects":true}`:                   {"", "select.range text.delete"},
		`{"first":9,"expect":" The end. "}`:                                    {"", "select.range text.delete"},
		`{}`:                                                                   {craftagent.ReasonInvalid, ""},
		`{"first":1}`:                                                          {craftagent.ReasonInvalid, ""},
		`{"first":1,"expect":"Text.","last":2}`:                                {craftagent.ReasonInvalid, ""},
		`{"first":-1,"expect":""}`:                                             {craftagent.ReasonInvalid, ""},
		`{"first":3,"expect":"Between.","last":2,"expect_last":"a"}`:           {craftagent.ReasonInvalid, ""},
		`{"first":9,"expect":"The end.","last":10,"expect_last":""}`:           {craftagent.ReasonInvalid, ""},
		`{"first":3,"expect":"Between."}`:                                      {craftagent.ReasonInvalid, ""}, // between two tables
		`{"first":0,"expect":"Title","last":1,"expect_last":"Text."}`:          {craftagent.ReasonInvalid, ""}, // the table would come first
		`{"first":1,"expect":"Another text."}`:                                 {craftagent.ReasonVersionMoved, ""},
		`{"first":1,"expect":"Text.","last":2,"expect_last":"b"}`:              {craftagent.ReasonVersionMoved, ""},
		`{"first":2,"expect":""}`:                                              {craftagent.ReasonVersionMoved, ""},
		`{"first":4,"expect":"b","last":6,"expect_last":"After the section."}`: {craftagent.ReasonNotSavable, ""}, // the end of a section
		`{"first":8,"expect":"Discussed."}`:                                    {craftagent.ReasonNotSavable, ""}, // a comment
		`{"first":7,"expect":"Marked."}`:                                       {craftagent.ReasonInvalid, ""},    // the bookmark is not named
	} {
		p, err := planDelete(m, json.RawMessage(params))
		var names []string
		for _, c := range p.commands {
			names = append(names, c.name)
		}
		if reason(err) != want.reason || strings.Join(names, " ") != want.commands {
			t.Errorf("%s: %v %v", params, names, err)
		}
		if strings.Contains(params, "with_objects") != (len(p.warnings) == 1) {
			t.Errorf("%s: %q", params, p.warnings)
		}
	}
	d := deleteDoc()
	body(d)[7]["objects"] = []any{map[string]any{"type": "bookmarkStart", "name": "x"}}
	body(d)[9]["objects"] = []any{map[string]any{"type": "bookmarkEnd", "name": "x"}}
	if m, err = parseModel(raw(t, d)); err != nil {
		t.Fatal(err)
	}
	if _, err := planDelete(m, json.RawMessage(`{"first":7,"expect":"Marked.","with_objects":true}`)); reason(err) != craftagent.ReasonNotSavable {
		t.Errorf("one end of a bookmark: %v", err)
	}
}

func TestOnlyTheNamedBlocksMayGo(t *testing.T) {
	result := func(change func(b []map[string]any) []map[string]any) []byte {
		d := deleteDoc()
		d["body"] = change(slices.Clone(body(d)))
		return raw(t, d)
	}
	for name, c := range map[string]struct {
		change func(b []map[string]any) []map[string]any
		ok     bool
	}{
		"as asked":        {func(b []map[string]any) []map[string]any { return slices.Delete(b, 1, 3) }, true},
		"one block more":  {func(b []map[string]any) []map[string]any { return slices.Delete(b, 1, 4) }, false},
		"one block less":  {func(b []map[string]any) []map[string]any { return slices.Delete(b, 1, 2) }, false},
		"another block":   {func(b []map[string]any) []map[string]any { return slices.Delete(b, 2, 4) }, false},
		"a changed style": {func(b []map[string]any) []map[string]any { b[0] = para("Title"); return slices.Delete(b, 1, 3) }, false},
		"a lost comment": {func(b []map[string]any) []map[string]any {
			b[8] = para("Discussed.")
			return slices.Delete(b, 1, 3)
		}, false},
	} {
		err := (&Adapter{}).Verify(t.Context(), craftagent.Document{}, craftagent.Tool{Name: "delete_blocks"}, craftagent.Call{Params: json.RawMessage(`{"first":1,"expect":"Text.","last":2,"expect_last":"a"}`)}, raw(t, deleteDoc()), result(c.change))
		if (err == nil) != c.ok {
			t.Errorf("%s: %+v", name, craftagent.AsRefusal(err))
		}
	}
	d := deleteDoc()
	d["body"], d["settings"] = slices.Delete(slices.Clone(body(d)), 1, 3), map[string]any{"zoom": 90}
	if err := verify("delete_blocks", raw(t, deleteDoc()), raw(t, d)); reason(err) != craftagent.ReasonLostFidelity {
		t.Errorf("other settings: %v", err)
	}
}

// What the text of the range does not show is named before it goes, in a table
// inside a table too.
func TestHiddenContentIsNamedBeforeItIsDeleted(t *testing.T) {
	d := deleteDoc()
	inner := table([]string{"inner"})
	inner["rows"].([]any)[0].(map[string]any)["cells"].([]any)[0].(map[string]any)["blocks"] = []any{
		para("\ufffc", "objects", `[{"type":"image","alt":"Logo"}]`), para("Mark", "objects", `[{"type":"bookmarkStart","name":"deep","id":4},{"type":"bookmarkEnd","name":"deep","id":4}]`)}
	outer := table([]string{"b"})
	outer["rows"].([]any)[0].(map[string]any)["cells"].([]any)[0].(map[string]any)["blocks"] = []any{para("b"), inner}
	body(d)[4] = outer
	m, err := parseModel(raw(t, d))
	if err != nil {
		t.Fatal(err)
	}
	_, err = planDelete(m, json.RawMessage(`{"first":4,"expect":"b"}`))
	detail, _ := craftagent.AsRefusal(err).Detail.(map[string]any)
	names, _ := detail["would_remove"].([]string)
	if want := []string{`a picture "Logo" in block 4`, `the bookmark "deep" in block 4`}; !slices.Equal(names, want) || detail["param"] != "with_objects" {
		t.Errorf("%+v", detail)
	}
	p, err := planDelete(m, json.RawMessage(`{"first":4,"expect":"b","with_objects":true}`))
	if err != nil || len(p.warnings) != 1 || !strings.Contains(p.warnings[0], "Logo") || !strings.Contains(p.warnings[0], "deep") {
		t.Errorf("%q %v", p.warnings, err)
	}
	// "a" with the number 12 is not "a1" with the number 2.
	body(d)[7]["objects"] = []any{map[string]any{"type": "bookmarkStart", "name": "a", "id": 12}, map[string]any{"type": "bookmarkEnd", "name": "a1", "id": 2}}
	if m, err = parseModel(raw(t, d)); err != nil {
		t.Fatal(err)
	}
	if _, err := planDelete(m, json.RawMessage(`{"first":7,"expect":"Marked.","with_objects":true}`)); reason(err) != craftagent.ReasonNotSavable {
		t.Errorf("two halves of different bookmarks: %v", err)
	}
}

func TestTheExpectedTextIsTheOneRead(t *testing.T) {
	long := strings.Repeat("a", 300)
	for _, c := range []struct {
		sent, text string
		ok         bool
	}{
		{"Invoice", "Invoice", true},
		{" Invoice ", "Invoice\ufffc", true},
		{"Invoice…", "Invoice…", true},
		{"Invoice", "Invoice…", false}, // the text's own ellipsis
		{"", "…", false},
		{"", "", true},
		{cut(long, 200), long, true},
		{long[:200], long, true},
		{long, long, true},
		{long[:199], long, false},
		{long[:199] + "…", long[:199] + "…" + long, true}, // as shown: cut before the ellipsis
	} {
		if readAs(c.sent, c.text, 200) != c.ok {
			t.Errorf("%.20q for %.20q: %v", c.sent, c.text, !c.ok)
		}
	}
}
