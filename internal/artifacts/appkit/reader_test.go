package appkit

import (
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

func TestForReaderLeavesOutFormsAndWhatTheyLeaveEmpty(t *testing.T) {
	const form = `{"id":"f%","type":"form","title":"SECRET","answers":true,"fields":[{"name":"x","label":"SECRET","kind":"text"}]}`
	n := 0
	f := func() string { n++; return strings.ReplaceAll(form, "%", string(rune('a'+n))) }
	h := func(id string) string {
		return `{"id":"` + id + `","type":"heading","text":"` + id + `","level":1}`
	}
	source := []byte(`{"schema_version":1,"title":"Garden","lang":"cs","screens":[
		{"id":"s1","title":"One","blocks":[` + h("h1") + `,` + f() + `,
			{"id":"sec","type":"section","title":"Empty","blocks":[` + f() + `]},
			{"id":"cols","type":"columns","columns":[{"blocks":[` + f() + `]},{"width":2,"blocks":[` + h("h2") + `]}]},
			{"id":"cols3","type":"columns","columns":[{"blocks":[` + h("h3") + `]},{"blocks":[` + h("h4") + `]},{"blocks":[` + f() + `]}]},
			{"id":"tabs","type":"tabs","tabs":[{"id":"t1","title":"Kept","blocks":[{"id":"offer","type":"file","file":"offer.pdf","title":"Offer"},` + h("h5") + `]},{"id":"t2","title":"Gone","blocks":[` + f() + `]}]}]},
		{"id":"s2","title":"Only a form","blocks":[` + f() + `]}]}`)
	valid := func(app []byte) {
		t.Helper()
		if err := CheckFiles(map[string]artifacts.VersionFile{EntryPoint: {Content: app, MediaType: "application/json"}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	valid(source)
	all, ok := ForReader(source, Reader{})
	if !ok {
		t.Fatal("nothing is left")
	}
	const want = `{"lang":"cs","schema_version":1,"screens":[{"blocks":[{"id":"h1","level":1,"text":"h1","type":"heading"},` +
		`{"blocks":[{"id":"h2","level":1,"text":"h2","type":"heading"}],"id":"cols","type":"section"},` +
		`{"columns":[{"blocks":[{"id":"h3","level":1,"text":"h3","type":"heading"}]},{"blocks":[{"id":"h4","level":1,"text":"h4","type":"heading"}]}],"id":"cols3","type":"columns"},` +
		`{"blocks":[{"file":"offer.pdf","id":"offer","title":"Offer","type":"file"},{"id":"h5","level":1,"text":"h5","type":"heading"}],"id":"tabs","title":"Kept","type":"section"}],"id":"s1","title":"One"}],"title":"Garden"}`
	if string(all) != want {
		t.Errorf("got  %s\nwant %s", all, want)
	}
	valid(all)
	if less, ok := ForReader(source, Reader{Without: []string{"offer.pdf"}}); !ok || strings.Contains(string(less), "Offer") {
		t.Errorf("a file kept from the public is named: %s", less)
	}
	if out, ok := ForReader([]byte(`{"schema_version":1,"title":"G","screens":[{"id":"s","title":"S","blocks":[`+f()+`]}]}`), Reader{}); ok {
		t.Errorf("an App of forms only: %s", out)
	}
}

func TestForReaderNamesOnlyFieldsOfTheReader(t *testing.T) {
	const source = `{"schema_version":1,"title":"Garden","screens":[{"id":"s1","title":"One","blocks":[
		{"id":"b1","type":"table","title":"Work","source":{"collection":"work","sort":"-SECRET"},"columns":[{"field":"note","label":"Note"},{"field":"SECRET","label":"SECRET"}]},
		{"id":"b2","type":"table","title":"SECRET","source":{"collection":"work"},"columns":[{"field":"SECRET","label":"SECRET"}]},
		{"id":"b3","type":"chart","title":"Hours","kind":"bar","source":{"collection":"work","sort":"note"},"label":"SECRET","series":[{"field":"hours","name":"Hours"},{"field":"SECRET","name":"SECRET"}]},
		{"id":"b4","type":"chart","title":"SECRET","kind":"bar","source":{"collection":"work"},"label":"note","series":[{"field":"SECRET","name":"SECRET"}]},
		{"id":"b5","type":"metric","label":"Hours","source":{"collection":"work","document":"sum"},"fields":{"value":"hours","target":"SECRET"}},
		{"id":"b6","type":"metric","label":"SECRET","source":{"collection":"work","document":"sum"},"fields":{"value":"SECRET","delta":"hours"}},
		{"id":"b7","type":"cards","source":{"collection":"work"},"photos":true,"fields":{"title":"SECRET","text":"note","image":"plan","image_alt":"SECRET","state":"state","status":"SECRET"}},
		{"id":"b8","type":"cards","source":{"collection":"work"},"fields":{"title":"note","image":"SECRET","image_alt":"note"}},
		{"id":"b9","type":"gallery","source":{"collection":"work"},"fields":{"image":"plan","alt":"SECRET","caption":"SECRET"}},
		{"id":"c1","type":"gallery","title":"SECRET","source":{"collection":"work"},"fields":{"image":"SECRET","alt":"note"}},
		{"id":"c2","type":"tasks","title":"Tasks","source":{"collection":"work"},"fields":{"title":"note","due":"SECRET"},"done":"done"},
		{"id":"c3","type":"cards","title":"SECRET","source":{"collection":"SECRET"},"fields":{"title":"note"}},
		{"id":"c4","type":"form","title":"Wishes","answers":true,"fields":[{"name":"x","label":"Wish","kind":"text"}]},
		{"id":"c5","type":"form","title":"SECRET","answers":true,"fields":[{"name":"x","label":"SECRET","kind":"text"}]}]},
		{"id":"s2","title":"SECRET","blocks":[{"id":"d1","type":"table","title":"SECRET","source":{"collection":"SECRET"},"columns":[{"field":"note","label":"SECRET"}]}]}]}`
	valid := func(app []byte) {
		t.Helper()
		if err := CheckFiles(map[string]artifacts.VersionFile{EntryPoint: {Content: app, MediaType: "application/json"},
			"dashboard.json": {Content: []byte(`{"schema_version":1,"collections":["work","done","SECRET"]}`), MediaType: "application/json"}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	valid([]byte(source))
	out, ok := ForReader([]byte(source), Reader{Fields: map[string][]string{"work": {"note", "hours", "plan", "state"}}, Forms: []string{"c4"}})
	if !ok || strings.Contains(string(out), "SECRET") {
		t.Fatalf("%t %s", ok, out)
	}
	valid(out)
	for id, want := range map[string]bool{"b1": true, "b2": false, "b3": true, "b4": false, "b5": true, "b6": false, "b7": true, "b8": true, "b9": true, "c1": false, "c2": true, "c3": false, "c4": true, "c5": false, "s2": false} {
		if got := strings.Contains(string(out), `"id":"`+id+`"`); got != want {
			t.Errorf("block %s is there: %t, want %t", id, got, want)
		}
	}
	left := LeftOut([]byte(source), Reader{Fields: map[string][]string{"work": {"note", "hours", "plan", "state"}}, Forms: []string{"c4"}})
	var got []string
	for _, block := range left {
		got = append(got, block.Type+" "+block.Title+" "+block.Screen+" "+block.Reason)
	}
	if want := []string{"table SECRET One no_approved_field", "chart SECRET One no_approved_field", "metric SECRET One no_approved_field", "gallery SECRET One no_approved_field", "cards SECRET One no_approved_field", "form SECRET One form_not_approved", "table SECRET SECRET no_approved_field"}; !slices.Equal(got, want) {
		t.Errorf("left out: %q", got)
	}
	if _, ok = ForReader([]byte(source), Reader{}); ok {
		t.Error("something is left for a reader of nothing")
	}
	nothing := WithoutBlocks([]byte(source))
	valid(nothing)
	if strings.Contains(string(nothing), "SECRET") {
		t.Errorf("%s", nothing)
	}
}
