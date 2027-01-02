package appkit

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func savedForm(t *testing.T, id string) Form {
	t.Helper()
	source, err := os.ReadFile("testdata/v1/form/app.json")
	if err != nil {
		t.Fatal(err)
	}
	form, ok := FindForm(source, id)
	if !ok {
		t.Fatalf("no form %q", id)
	}
	return form
}

func TestFindForm(t *testing.T) {
	form := savedForm(t, "new-visit") // inside a column
	if form.Collection != "visits" || len(form.Fields) != 6 || !form.Fields[0].Required || form.Fields[2].Required || !reflect.DeepEqual(form.Fields[0].Options, []string{"Lake", "Forest"}) {
		t.Fatalf("%+v", form)
	}
	source := `{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[{"id":"h","type":"heading","level":1,"text":"H"},{"id":"f","type":"form","title":"F","collection":"rows","fields":[{"name":"a","label":"A","kind":"text"}]}]}]}`
	for name, tc := range map[string]struct {
		source, id string
		found      bool
	}{
		"the form":            {source, "f", true},
		"another block":       {source, "h", false},
		"a screen":            {source, "s", false},
		"nothing":             {source, "x", false},
		"an ID that is none":  {source, "F G", false},
		"a later format":      {strings.Replace(source, `"schema_version":1`, `"schema_version":2`, 1), "f", false},
		"a form with a fault": {strings.Replace(source, `"kind":"text"`, `"kind":"file"`, 1), "f", false},
		"a broken file":       {source[1:], "f", false},
	} {
		if _, ok := FindForm([]byte(tc.source), tc.id); ok != tc.found {
			t.Errorf("%s: found %v", name, ok)
		}
	}
}

func TestFindTasks(t *testing.T) {
	source, err := os.ReadFile("testdata/v1/tasks/app.json")
	if err != nil {
		t.Fatal(err)
	}
	if list, ok := FindTasks(source, "to-do"); !ok || list.Source.Collection != "tasks" || list.Done != "tasks-done" {
		t.Fatalf("%v %+v", ok, list)
	}
	if _, ok := FindForm(source, "to-do"); ok {
		t.Error("tasks were read as a form")
	}
	if _, ok := FindTasks([]byte(strings.Replace(string(source), `"done": "tasks-done"`, `"done": "tasks"`, 1)), "to-do"); ok {
		t.Error("tasks that keep their state among themselves were accepted")
	}
}

func TestFormRow(t *testing.T) {
	sent := time.Date(2026, 12, 20, 10, 30, 0, 0, time.FixedZone("CET", 3600))
	row, err := savedForm(t, "new-visit").Row(map[string]any{
		"house": "Lake", "day": "2024-02-29", "people": 2.5, "visitor": "  =1+1 <b>x</b> ", "note": "one\r\ntwo\tthree\n", "done": false,
	}, sent)
	want := map[string]any{"house": "Lake", "day": "2024-02-29", "people": 2.5, "visitor": "=1+1 <b>x</b>", "note": "one\ntwo\tthree", "done": false, "sent_at": "2026-12-20T09:30:00Z"}
	if err != nil || !reflect.DeepEqual(row, want) {
		t.Fatalf("%v %#v", err, row)
	}
	// What is not filled in is not in the row.
	row, err = savedForm(t, "new-visit").Row(map[string]any{"house": "Forest", "day": "2026-01-01", "people": nil, "visitor": " \u200b", "note": ""}, sent)
	if err != nil || len(row) != 3 {
		t.Fatalf("%v %#v", err, row)
	}
}

func TestFormRowNamesEveryProblemAtOnce(t *testing.T) {
	form := savedForm(t, "new-visit")
	codes := func(values map[string]any) map[string]string {
		t.Helper()
		_, err := form.Row(values, time.Now())
		var invalid *FormError
		if !errors.As(err, &invalid) {
			t.Fatalf("%v: %v", values, err)
		}
		out := map[string]string{}
		for _, p := range invalid.Problems {
			if p.Message == "" {
				t.Errorf("%s has no message", p.Field)
			}
			out[p.Field] = p.Code
		}
		return out
	}
	for _, tc := range []struct{ values, want map[string]any }{
		{map[string]any{"house": "Castle", "day": "2026-02-30", "people": "4", "visitor": strings.Repeat("ž", 201), "note": strings.Repeat("a", 4001), "done": "yes", "sent_at": "2020-01-01", "more": 1.0},
			map[string]any{"house": "choice", "day": "date", "people": "type", "visitor": "long", "note": "long", "done": "type", "sent_at": "unknown", "more": "unknown"}},
		{map[string]any{"house": 1.0, "people": 1e16, "visitor": "two\nlines", "note": "a\u202eb"},
			map[string]any{"house": "type", "day": "required", "people": "number", "visitor": "characters", "note": "characters"}},
		{map[string]any{"house": []any{"Lake"}, "day": "2026-1-1"}, map[string]any{"house": "type", "day": "date"}},
	} {
		got := codes(tc.values)
		if len(got) != len(tc.want) {
			t.Errorf("%v, want %v", got, tc.want)
		}
		for field, code := range tc.want {
			if got[field] != code {
				t.Errorf("%s: %q, want %q", field, got[field], code)
			}
		}
	}
	form = savedForm(t, "short")
	if got := codes(nil); got[""] != "empty" {
		t.Errorf("an empty form: %v", got)
	}
	if _, err := form.Row(map[string]any{"note": strings.Repeat("ž", 200)}, time.Now()); err != nil {
		t.Errorf("the longest answer: %v", err)
	}
}

func answersForm(t *testing.T) Form {
	t.Helper()
	source, err := os.ReadFile("testdata/v1/answers/app.json")
	if err != nil {
		t.Fatal(err)
	}
	form, ok := FindForm(source, "wishes")
	if !ok || !form.Answers || form.Collection != "" || form.Title != "Your wishes" || form.Fields[1].Label != "Style" {
		t.Fatalf("%v %+v", ok, form)
	}
	return form
}

func TestFormDraftNeedsNoAnswerButRefusesWrongOnes(t *testing.T) {
	form := answersForm(t)
	for name, tc := range map[string]struct {
		values, want map[string]any
		code         string
	}{
		"nothing yet":             {map[string]any{}, map[string]any{}, ""},
		"without what is needed":  {map[string]any{"style": "Formal"}, map[string]any{"style": "Formal"}, ""},
		"a field of another form": {map[string]any{"house": "Lake"}, nil, "unknown"},
		"another type":            {map[string]any{"terrace": "yes"}, nil, "type"},
		"too long":                {map[string]any{"note": strings.Repeat("a", 4001)}, nil, "long"},
	} {
		got, err := form.Draft(tc.values)
		var invalid *FormError
		if tc.code == "" && (err != nil || !reflect.DeepEqual(got, tc.want)) {
			t.Errorf("%s: %v %v", name, got, err)
		}
		if tc.code != "" && (!errors.As(err, &invalid) || invalid.Problems[0].Code != tc.code) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := form.Row(map[string]any{"style": "Formal"}, time.Now()); err == nil {
		t.Error("a draft made the answer it lacks unnecessary when sending")
	}
}
