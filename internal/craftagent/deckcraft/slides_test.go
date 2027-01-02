package deckcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// newSlideXML is a slide the stand-in makes for a named layout: its places, with ids from id on.
func newSlideXML(layout, title, body string, id int) string {
	kinds := map[string][]string{"title": {"ctrTitle", "subTitle"}, "sectionHeader": {"title", "body"}, "titleOnly": {"title"}, "titleAndContent": {"title", "obj"}, "twoContent": {"title", "obj", "obj"}, "Blank": nil}[layout]
	shapes := ""
	for i, kind := range kinds {
		text := ""
		if i < 2 {
			text = []string{title, body}[i]
		}
		shapes += fmt.Sprintf(`<p:sp><p:nvSpPr><p:cNvPr id="%d" name="x"/><p:cNvSpPr/><p:nvPr><p:ph type="%s"/></p:nvPr></p:nvSpPr><p:spPr/><p:txBody><a:bodyPr/>`, id+i+1, kind)
		for l := range strings.SplitSeq(text, "\n") {
			shapes += "<a:p><a:r><a:t>" + l + "</a:t></a:r></a:p>"
		}
		shapes += "</p:txBody></p:sp>"
	}
	return `<p:sld xmlns:a="a" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:p="p"><!--new--><p:cSld><p:spTree>` + shapes + `</p:spTree></p:cSld></p:sld>`
}

// newShapes is slide.inspect's list of them. A text is a sixth of its place high for every line, once the
// place grows with it (grown).
func newShapes(slide string, grown bool) string {
	type shape struct {
		ID          int        `json:"id"`
		Box         [4]float64 `json:"box"`
		Placeholder string     `json:"placeholder"`
		Text        string     `json:"text,omitempty"`
	}
	list, left := []shape{}, 60.0
	for _, m := range regexp.MustCompile(`<p:cNvPr id="(\d+)".*?<p:ph type="(\w+)".*?</p:sp>`).FindAllStringSubmatch(slide, -1) {
		s := shape{Placeholder: m[2], Box: [4]float64{60, 30, 840, 100}}
		_, _ = fmt.Sscan(m[1], &s.ID)
		var lines []string
		for _, w := range runWords.FindAllStringSubmatch(m[0], -1) {
			lines = append(lines, w[1])
		}
		s.Text = strings.Join(lines, "\n")
		if !strings.HasSuffix(strings.ToLower(m[2]), "title") {
			s.Box, left = [4]float64{left, 144, 400, 340}, left+420
			if grown {
				s.Box[3] *= float64(len(lines)) / 6
			}
		}
		list = append(list, s)
	}
	raw, _ := json.Marshal(list)
	return string(raw)
}

const newDeck = "../../../public/craft-samples/blank.pptx"

const wholeDeck = `{"colors":{"accent1":"#FF0000"},"slides":[
	{"title":"TEST novinky","body":"Prosinec 2026","notes":"Přivítat."},
	{"title":"První","body":"Jedna\nDva\n\tPodbod"},
	{"title":"Tabulka","table":[["Město","Počet"],["Brno","12"],["",""]]},
	{"title":"Graf","body":"Roste to.","chart":{"type":"column","title":"Prodej","categories":["Leden","Únor"],"series":[{"name":"2026","values":[1.5,20]}]}},
	{"title":"Děkujeme"}]}`

func newDeckRig(t *testing.T) *rig {
	r := newRig(t, newDeck)
	r.binding.Source = craftagent.SourceCreated
	return r
}

func TestAWholePresentationIsOneVersion(t *testing.T) {
	r := newDeckRig(t)
	out, inv := r.saved(insertSlides, wholeDeck)
	if out.Version != 2 || len(inv.slides) != 5 || !has(inv.slides[0], kindNotes, "Přivítat.") {
		t.Fatalf("%+v, %d slides", out, len(inv.slides))
	}
	if !has(inv.slides[0], kindText, "TEST novinky") || len(inv.tables[2]) != 1 || inv.tables[2][0][1][0] != "Brno" || total(inv.slides[3], kindChart) != 1 || inv.themes[inv.masters[4]].name != defaultLightTheme {
		t.Errorf("%+v %+v", inv.slides, inv.themes)
	}
	var stored struct {
		First, Last int
		Slides      []storedSlide
		TooLong     []tooLong `json:"too_long"`
	}
	if err := json.Unmarshal(out.Stored, &stored); err != nil || len(out.Stored) > maxStoredBytes || stored.Last != 5 || stored.Slides[3].Holds != "title, body, chart" || stored.TooLong != nil {
		t.Errorf("%s %v", out.Stored, err)
	}
	script := r.engine.scripts[len(r.engine.scripts)-1]
	for _, want := range []string{`"layout":"title"`, `"layout":"twoContent"`, `"layout":"titleOnly"`, `"layout":"sectionHeader"`, `slide.delete={"index":5}`, "edit.delete="} {
		if !strings.Contains(script, want) {
			t.Errorf("%s is not in %s", want, script)
		}
	}
}

func TestOnlyTheAgentsUntouchedNewSlideIsReplaced(t *testing.T) {
	one := `{"slides":[{"title":"Nový","body":"Text"}]}`
	r := newRig(t, newDeck) // a person's own
	if _, inv := r.saved(insertSlides, one); len(inv.slides) != 2 {
		t.Errorf("a person's slide was replaced: %d", len(inv.slides))
	}
	r = newDeckRig(t)
	r.store.HumanSave(testFile(t, newDeck))
	if _, inv := r.saved(insertSlides, one); len(inv.slides) != 2 {
		t.Errorf("a slide was replaced after a person saved: %d", len(inv.slides))
	}
}

// The ends of a new presentation get layouts of their own, and it gets a look; nobody else's does.
func TestANewPresentationHasEndsAndALook(t *testing.T) {
	long := strings.Repeat("a", maxSubtitleRunes+1)
	for _, c := range []struct{ first, last, opens, closes string }{
		{`Přehled 2026\nCrewship\nPraha`, `Dotazy pište do chatu`, "title", "sectionHeader"},
		{``, ``, "title", "sectionHeader"},
		{`a\nb\nc\nd`, `a\nb`, "titleAndContent", "titleAndContent"},
		{`a\n\tb`, `\ta`, "titleAndContent", "titleAndContent"},
		{long, long, "titleAndContent", "titleAndContent"},
	} {
		slides := `"slides":[{"title":"A","body":"` + c.first + `"},{"title":"B","body":"b"},{"title":"C","body":"` + c.last + `"}]}`
		r := newDeckRig(t)
		out, inv := r.saved(insertSlides, `{`+slides)
		if got := newLayouts(r); !slices.Equal(got, []string{c.opens, "titleAndContent", c.closes}) {
			t.Errorf("%.40q %.40q: %v", c.first, c.last, got)
		}
		if inv.themes[inv.masters[0]].name != defaultTheme || !strings.Contains(string(out.Stored), `"theme":"`+defaultTheme+`"`) {
			t.Errorf("%+v %s", inv.themes, out.Stored)
		}
		was := inv.themes[inv.masters[0]].name
		if out, inv = r.saved(insertSlides, `{`+slides); inv.themes[inv.masters[0]].name != was || strings.Contains(string(out.Stored), "theme") {
			t.Errorf("more slides: %+v %s", inv.themes, out.Stored)
		}
		if got := newLayouts(r); got[0] == "title" {
			t.Errorf("a later slide opens: %v", got)
		}
	}
	r := newRig(t, newDeck) // a person's own
	r.saved(insertSlides, `{"slides":[{"title":"A","body":"a"}]}`)
	if s := r.engine.scripts[len(r.engine.scripts)-1]; strings.Contains(s, setTheme) {
		t.Errorf("a person's presentation got a theme: %s", s)
	}
	r = newDeckRig(t)
	if _, inv := r.saved(insertSlides, `{"colors":{"dk1":"#102030"},"slides":[{"title":"A"}]}`); inv.themes[inv.masters[0]].name != defaultLightTheme {
		t.Errorf("dark text on a dark page: %+v", inv.themes)
	}
	// A theme the agent fills in costs no other call: it is not used, and the answer says so.
	r = newDeckRig(t)
	for i, says := range []string{"has the theme " + defaultTheme, "keeps its theme"} {
		if out, inv := r.saved(insertSlides, `{"theme":"Harbor","slides":[{"title":"A"}]}`); inv.themes[inv.masters[0]].name != defaultTheme || !strings.Contains(strings.Join(out.Warnings, " "), says) {
			t.Errorf("%d: %+v %q", i, inv.themes, out.Warnings)
		}
	}
	if bytes.Contains(slidesSchema(), []byte(`"theme"`)) {
		t.Error("the schema offers a theme")
	}
	// A theme with a font that is not here takes the person's own wish, and they learn of the font.
	// Harbor comes first: the presentation has Nocturne already, and asking for that changes nothing.
	for _, c := range []struct {
		theme  string
		warned bool
	}{{"Harbor", true}, {"Nocturne", false}} {
		if out, inv := r.saved(setTheme, `{"theme":"`+c.theme+`"}`); inv.themes[inv.masters[0]].name != c.theme || strings.Contains(strings.Join(out.Warnings, " "), "font of the theme") != c.warned {
			t.Errorf("%s: %+v %q", c.theme, inv.themes, out.Warnings)
		}
	}
}

// newLayouts are the layouts the last run asked for.
func newLayouts(r *rig) (out []string) {
	for _, m := range regexp.MustCompile(`"layout":"(\w+)"`).FindAllStringSubmatch(r.engine.scripts[len(r.engine.scripts)-1], -1) {
		out = append(out, m[1])
	}
	return out
}

func TestATextThatDoesNotFitIsNamed(t *testing.T) {
	r := newDeckRig(t)
	body := func(n int) string { return strings.TrimSuffix(strings.Repeat(`bod\n`, n), `\n`) }
	out, _ := r.saved(insertSlides, `{"slides":[{"title":"A","body":"`+body(6)+`"},{"title":"B","body":"`+body(8)+`"},{"title":"C","body":"`+body(12)+`"}]}`)
	if s := string(out.Stored); !strings.Contains(s, `"too_long":[{"slide":3,"part":"body"}]`) {
		t.Errorf("%s", s)
	}
	if n := strings.Count(r.engine.scripts[len(r.engine.scripts)-1], `format.autofit={"mode":"shrink"}`); n != 2 {
		t.Errorf("%d texts were made smaller", n)
	}
	if strings.Contains(r.engine.scripts[len(r.engine.scripts)-1], "resize") {
		t.Error("the measuring reached the saved presentation")
	}
}

func TestSlidesAreRefusedBeforeTheEngineRuns(t *testing.T) {
	slide := func(s string) string { return `{"slides":[` + s + `]}` }
	wide := `["` + strings.Repeat(`a","`, maxTableColumns) + `a"]`
	for _, params := range []string{
		`{}`, slide(``), slide(`{}`), slide(`{"title":" "}`), slide(`{"title":"x","path":"/x"}`), slide(`{"title":"x"}`) + `{}`,
		slide(strings.TrimSuffix(strings.Repeat(`{"title":"x"},`, maxNewSlides+1), ",")),
		slide(`{"title":"` + strings.Repeat("a", maxTitleRunes+1) + `"}`), slide(`{"body":"` + strings.Repeat("a", maxBodyRunes+1) + `"}`),
		slide(`{"title":"x\u0007"}`), slide(`{"table":[]}`), slide(`{"table":[["a","b"],["c"]]}`), slide(`{"table":[` + wide + `]}`),
		slide(`{"table":[["a"]],"picture":{"source":"/output/a/x.png","alt":"x"}}`), slide(`{"picture":{"source":"/output/a/x.png"}}`),
		slide(`{"chart":{"type":"radar","categories":["a"],"series":[{"name":"s","values":[1]}]}}`),
		slide(`{"chart":{"type":"line","categories":["a","b"],"series":[{"name":"s","values":[1]}]}}`),
		slide(`{"chart":{"type":"line","categories":["a"],"series":[{"name":"s","values":[null,1]}]}}`),
		slide(`{"chart":{"type":"pie","categories":["a"],"series":[{"name":"s","values":[1]},{"name":"u","values":[1]}]}}`),
		`{"colors":{"accent9":"#000000"},"slides":[{"title":"x"}]}`, `{"colors":{"accent1":"red"},"slides":[{"title":"x"}]}`, `{"at":3,"slides":[{"title":"x"}]}`,
	} {
		r := newRig(t, newDeck)
		if out := r.call(insertSlides, params); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid || len(r.engine.scripts) != 0 {
			t.Errorf("%.90s: %+v, %d runs", params, out.Refusal, len(r.engine.scripts))
		}
	}
	r := newRig(t, newDeck)
	if out := r.call(batch, `{"commands":[{"command":"slides.insert","params":{"slides":[{"title":"x"}]}}]}`); out.Refusal == nil || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "on its own") {
		t.Errorf("%+v", out)
	}
}

func TestAPictureOfANewSlideComesFromTheRunsFiles(t *testing.T) {
	r := newDeckRig(t)
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 200, 100))); err != nil {
		t.Fatal(err)
	}
	scoped := r.adapter.(craftagent.EngineScoped)
	scoped.Files = func(_ context.Context, path string, _ int64) ([]byte, error) {
		if path != "/output/eva/a.png" {
			return nil, craftagent.Refuse(craftagent.ReasonSource, nil)
		}
		return b.Bytes(), nil
	}
	r.adapter = scoped
	for _, source := range []string{"https://example.com/a.png", "/etc/passwd"} {
		if out := r.call(insertSlides, `{"slides":[{"title":"x","picture":{"source":"`+source+`","alt":"x"}}]}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonSource || len(r.engine.scripts) != 0 {
			t.Errorf("%s: %+v", source, out.Refusal)
		}
	}
	_, inv := r.saved(insertSlides, `{"slides":[{"title":"Bez"},{"title":"S obrázkem","body":"Text","picture":{"source":"/output/eva/a.png","alt":"Logo"}}]}`)
	if total(inv.slides[1], kindPicture) != 1 || !has(inv.slides[1], kindAlt, "Logo") {
		t.Errorf("%+v", inv.slides[1])
	}
	if s := strings.Join(r.engine.scripts, ""); strings.Contains(s, "/output/") || !strings.Contains(s, `"rect":[530,239,300,150]`) {
		t.Errorf("%s", s)
	}
}

func TestWhatANewSlideLacksIsNotSaved(t *testing.T) {
	for name, c := range map[string][2]string{
		"a cell":   {"Brno", "whole table"},
		"a number": {"<c:v>20</c:v>", "all its numbers"},
		"a title":  {"Děkujeme", "place for a title"},
		"a colour": {`<a:srgbClr val="FF0000"/>`, "accent1"},
	} {
		r := newDeckRig(t)
		r.engine.spoil = func(command bool, raw []byte) []byte {
			if !command {
				return raw
			}
			return edited(t, raw, func(_, content string) *string {
				content = strings.ReplaceAll(content, c[0], "")
				return &content
			})
		}
		if out := r.call(insertSlides, wholeDeck); out.Refusal == nil || !strings.Contains(fmt.Sprint(out.Refusal.Detail), c[1]) {
			t.Errorf("%s: %+v %+v", name, out, out.Refusal)
		}
		if head, _, _ := r.store.Head(t.Context(), r.binding); head != 1 {
			t.Errorf("%s was saved", name)
		}
	}
}

func TestALayoutWithoutRoomIsNamed(t *testing.T) {
	r := newDeckRig(t)
	if out := r.call(insertSlides, `{"slides":[{"title":"x","body":"y","layout":"titleAndContent","table":[["a"]]}]}`); out.Refusal == nil || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "no free place") {
		t.Errorf("%+v", out.Refusal)
	}
}

func TestTheThemeChangesAlone(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	_, inv := r.saved(setTheme, `{"colors":{"accent1":"#112233"}}`)
	if len(inv.slides) != 3 || inv.themes[inv.masters[0]].colors["accent1"] != "112233" {
		t.Errorf("%+v", inv.themes)
	}
	if out := r.call(setTheme, `{}`); out.Refusal == nil {
		t.Error("nothing to change was accepted")
	}
}

func TestATableGetsASizeThatFits(t *testing.T) {
	row := func(s string, n int) (t table) {
		for range n {
			t = append(t, []string{s, s, s})
		}
		return t
	}
	if font, high, ok := tableSize(row("krátké", 4), 840, 340); font != 18 || high != 160 || !ok {
		t.Error(font, high, ok)
	}
	if font, high, ok := tableSize(row("krátké", 15), 840, 340); font >= 18 || high > 340 || !ok {
		t.Error(font, high, ok)
	}
	if _, _, ok := tableSize(row(strings.Repeat("dlouhý text ", 20), 15), 840, 340); ok {
		t.Error("a table far too long fits")
	}
}

// The start of a new document must have room for the schema.
func TestTheSlidesSchemaIsShort(t *testing.T) {
	raw := schema(insertSlides)
	if t.Logf("%d bytes", len(raw)); !json.Valid(raw) || len(raw) > 4<<10 {
		t.Errorf("%d bytes", len(raw))
	}
}

// The start of a new document has to show slides.insert, whatever is
// added to its schema.
func TestInsertSlidesFitsTheStart(t *testing.T) {
	if s := schema(insertSlides); !craftagent.StartFits(App, craftagent.EngineTool{Name: insertSlides, Description: guide[insertSlides], InputSchema: s}) {
		t.Errorf("%d bytes of schema leave slides.insert out", len(s)+len(guide[insertSlides]))
	}
}
