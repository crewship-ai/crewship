package appkit

import (
	"reflect"
	"slices"
	"testing"
)

func TestUseOfNamesOnlyWhatTheAppShows(t *testing.T) {
	use := UseOf([]byte(`{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[
		{"id":"m","type":"metric","label":"Left","source":{"collection":"summary","document":"now"},"fields":{"value":"left","target":"budget"}},
		{"id":"c","type":"columns","columns":[
			{"blocks":[{"id":"t","type":"table","title":"Tasks","source":{"collection":"tasks","sort":"-due"},"columns":[{"field":"title","label":"Task"}]}]},
			{"blocks":[{"id":"g","type":"chart","kind":"bar","title":"Work","source":{"collection":"tasks"},"label":"title","series":[{"field":"hours","name":"Hours"}]}]}]},
		{"id":"r","type":"form","title":"Row","collection":"rows","fields":[{"name":"secret","label":"S","kind":"text"}]},
		{"id":"d","type":"form","title":"Diary","collection":"diary","author":true,"fields":[{"name":"text","label":"Text","kind":"text"}]},
		{"id":"k","type":"tasks","title":"To do","source":{"collection":"jobs"},"fields":{"title":"name"},"done":"jobs-done"},
		{"id":"q","type":"form","title":"Wishes","answers":true,"fields":[{"name":"style","label":"Style","kind":"text"}]},
		{"id":"f","type":"file","title":"Plan","file":"plan.pdf"},{"id":"h","type":"hero","title":"H","image":{"file":"a.png","alt":"A"}}]}]}`))
	want := map[string]CollectionUse{
		"summary": {Fields: []string{"budget", "left"}, Documents: []string{"now"}},
		"tasks":   {Fields: []string{"due", "hours", "title"}, Rows: true},
		"diary":   {Fields: []string{"sent_at", "text"}, Rows: true, Diary: true},
		"jobs":    {Fields: []string{"name"}, Rows: true, Done: []string{"jobs-done"}},
	}
	if !reflect.DeepEqual(use.Collections, want) {
		t.Errorf("collections: %+v", use.Collections)
	}
	if !reflect.DeepEqual(use.Named, []string{"diary", "jobs", "jobs-done", "rows", "summary", "tasks"}) {
		t.Errorf("named: %v", use.Named)
	}
	if len(use.Answers) != 1 || use.Answers[0].ID != "q" || !reflect.DeepEqual(use.Files, []string{"a.png", "plan.pdf"}) {
		t.Errorf("answers %+v, files %v", use.Answers, use.Files)
	}
	if got := UseOf([]byte("no JSON")); len(got.Collections)+len(got.Answers)+len(got.Files) != 0 {
		t.Errorf("broken file: %+v", got)
	}
}

// Readers of a drawing see its PDF, so the file is shown as it is only when
// another block names it too.
func TestUseOfADrawingIsNotUseOfItsFile(t *testing.T) {
	use := UseOf([]byte(`{"schema_version":1,"title":"T","screens":[{"id":"s","title":"S","blocks":[
		{"id":"a","type":"drawing","title":"Plan","file":"plan.dxf"},
		{"id":"t","type":"tabs","tabs":[{"id":"one","title":"One","blocks":[{"id":"b","type":"drawing","title":"Paving","file":"paving.dxf"}]}]},
		{"id":"c","type":"file","title":"For CAD","file":"paving.dxf"}]}]}`))
	if !slices.Equal(use.Drawings, []Drawing{{"plan.dxf", "Plan"}, {"paving.dxf", "Paving"}}) || !slices.Equal(use.Files, []string{"paving.dxf"}) {
		t.Fatalf("%+v", use)
	}
}
