package wordcraft

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

func TestShownText(t *testing.T) {
	const parts = `"parts":{"1":{"kind":"header","blocks":[{"kind":"para","text":"Hlava"}]},"2":{"kind":"footer","blocks":[{"kind":"para","text":"Pata"}]},"3":{"kind":"comment","blocks":[{"kind":"para","text":"Tajné"}]}}`
	const last = `"lastSection":{"headers":{"default":1,"first":null},"footers":{"default":2},"titlePage":false}`
	for name, c := range map[string]struct {
		doc         string
		text        []string
		pages, rest bool
	}{
		"runs": {`{"body":[{"text":"Cena stará nová skrytá","runs":[{"len":5,"props":{"del":null,"bold":true}},{"len":7,"props":{"del":{"id":1}}},{"len":6,"props":{"ins":{"id":2}}},{"len":7,"props":{"hidden":true}}],"kind":"para"}]}`,
			[]string{"Cena nová "}, false, false},
		"pieces":   {`{"body":[{"kind":"para","text":"Strana \ufffc z\tcelku\n– \"\\]}"},{"kind":"para","text":" – "}]}`, []string{"Strana ", " z", "celku"}, false, false},
		"a table":  {`{"body":[{"rows":[{"cells":[{"blocks":[{"kind":"para","text":"−12"}]},{"blocks":[]}]}],"kind":"table"}]}`, []string{"−12"}, false, false},
		"the page": {`{` + parts + `,"body":[{"kind":"para","text":"Tělo"}],` + last + `}`, []string{"Tělo", "Hlava", "Pata"}, true, false},
		"a first page of its own": {`{` + parts + `,"body":[{"kind":"para","text":"Tělo"}],"lastSection":{"headers":{"default":1},"titlePage":true}}`,
			[]string{"Tělo"}, false, true},
		"two sections":       {`{` + parts + `,"body":[{"kind":"para","text":"Tělo","section":{"titlePage":false}}],` + last + `}`, []string{"Tělo"}, false, true},
		"odd and even pages": {`{` + parts + `,"settings":{"evenOddHeaders":true},"body":[],` + last + `}`, nil, false, true},
		"nothing":            {`{}`, nil, false, false},
	} {
		got, err := shownText([]byte(c.doc))
		if err != nil || !reflect.DeepEqual(got.Text, c.text) || got.Pages != c.pages || got.Rest != c.rest {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	got, err := shownText([]byte(`{"comments":{"1":{"a":[1,2]},"2":{}},"revisions":[{"id":1}]}`))
	if err != nil || got.Comments != 2 || got.Changes != 1 {
		t.Errorf("%+v %v", got, err)
	}
	for _, bad := range []string{``, `{"body":[`, `{"body":` + strings.Repeat("[", 200) + strings.Repeat("]", 200) + `}`, `{"body":[{"kind":"para","text":5}]}`} {
		if _, err := shownText([]byte(bad)); err == nil {
			t.Errorf("%.40s was read", bad)
		}
	}
}

func TestExportPDFChecksTheSizeFirst(t *testing.T) {
	_, err := (&Adapter{}).ExportPDF(t.Context(), craftagent.Document{}, make([]byte, MaxDocumentBytes+1))
	if r := craftagent.AsRefusal(err); err == nil || r.Reason != craftagent.ReasonTooLarge {
		t.Errorf("%+v", err)
	}
	if _, err := parseModel(make([]byte, MaxDocumentBytes+1)); err == nil {
		t.Error("an oversized document was read")
	}
}

func TestShownTextOfALargeDocumentStaysSmall(t *testing.T) {
	doc := largeDocument(16<<20, 30000)
	pieces := 0
	peak := peakHeap(func() {
		out, err := shownText(doc)
		if err != nil {
			t.Error(err)
		}
		pieces = len(out.Text)
	})
	t.Logf("%d MB document, %d MB more memory", len(doc)>>20, peak>>20)
	if pieces != 30001 || peak > uint64(len(doc)) {
		t.Errorf("%d pieces, %d MB", pieces, peak>>20)
	}
}

// Only what is known to be free of the document's text leaves the engine.
func TestNotDrawnKeepsTheTextBack(t *testing.T) {
	for stderr, want := range map[string]string{
		"file.exportPdf: strict: 2 characters cannot be drawn: U+12000 (×1), U+2D30 (×12)":                                   `{"characters":["U+12000","U+2D30"]}`,
		"error: strict: 90 characters cannot be drawn (first 1 listed): U+2D30 (×1), …; 1 picture(s) left out: Tajné.png: x": `{"characters":["U+2D30"],"pictures":"a picture is missing or can't be read"}`,
		"strict: 1 picture(s) left out: smlouva Novák.png (header2.xml): not found":                                          `{"pictures":"a picture is missing or can't be read"}`,
		"file.exportPdf: could not lay out \"Tajná smlouva\" in /work/document.json":                                         `null`,
		"panic: U+0041 Tajné": `null`,
		"":                    `null`,
	} {
		got, err := json.Marshal(notDrawn(stderr))
		if err != nil || string(got) != want {
			t.Errorf("%s: %s", stderr, got)
		}
	}
}
