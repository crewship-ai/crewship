//go:build real_craft_engines

package deckcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// The pinned engine runs only where its module is given: DECKCRAFT_ENGINE_WASM is the deckcraft/engine.wasm of
// the package (decompressed). The module compiles once for all tests here.
var pinnedModule = sync.OnceValues(func() (craftengine.Engine, error) {
	p := os.Getenv("DECKCRAFT_ENGINE_WASM")
	if p == "" {
		return nil, fmt.Errorf("DECKCRAFT_ENGINE_WASM not set")
	}
	module, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return craftengine.NewWASM(App, module, os.Getenv("DECKCRAFT_ENGINE_SHA256"), craftengine.Limits{MemoryMiB: 1024, Timeout: 2 * time.Minute})
})

func pinnedRig(t *testing.T, file string) *rig { return pinnedRigOf(t, testFile(t, file)) }

func pinnedRigOf(t *testing.T, raw []byte) *rig {
	t.Helper()
	e, err := pinnedModule()
	if err != nil {
		t.Fatal(err)
	}
	r := rigOf(t, raw)
	r.adapter = craftagent.EngineScoped{Adapter: &Adapter{Engine: craftagent.ContextEngine, Timeout: 2 * time.Minute}, Engine: e}
	return r
}

const showcase = "../../../cmd/crewship/seeddata/showcase/file/"

// An ordinary presentation can be changed: a save of it that changes nothing loses nothing.
func TestPinnedEngineKeepsOrdinaryPresentations(t *testing.T) {
	for _, file := range []string{
		showcase + "meet-crewship.pptx", showcase + "campaign-pitch.pptx", showcase + "it-quarter.pptx", "../../../public/craft-samples/blank.pptx",
		"testdata/czech.pptx", "testdata/notes.pptx", "testdata/numbers.pptx", "testdata/extras.pptx", "testdata/animated.pptx",
	} {
		t.Run(filepath.Base(file), func(t *testing.T) { keepsAll(t, testFile(t, file)) })
	}
	t.Run("notes template without notes", func(t *testing.T) {
		notes := testFile(t, "testdata/animated.pptx")
		keepsAll(t, cut(t, notes, "ppt/slides/_rels/slide2.xml.rels", `<Relationship Id="rId2"`, "/>"))
	})
}

func TestPinnedEngineChangesALargePresentation(t *testing.T) {
	raw := largeDeck(t)
	keepsAll(t, raw)
	r := pinnedRigOf(t, raw)
	started := time.Now()
	r.saved("slide.notes", `{"slide":100,"text":"Krátce."}`)
	t.Logf("a change took %s", time.Since(started).Round(time.Millisecond))
}

// The points keep their effects when their number stays, fewer points may have fewer, and the object beside
// them keeps its own. Replaced notes lose their link with a word about it.
func TestPinnedEngineKeepsAnimationsOfAChangedText(t *testing.T) {
	for _, c := range []struct {
		text  string
		fewer bool
	}{{`Jedna\nDva\nTři\nČtyři`, false}, {`Jedna\nDva`, true}} {
		r := pinnedRig(t, "testdata/animated.pptx")
		out := r.call("text.set", fmt.Sprintf(`{"slide":1,"id":%d,"text":"%s"}`, r.objectWith(1, "První krok"), c.text))
		t.Logf("fewer %v: %s, warnings %q, refusal %+v", c.fewer, out.Status, out.Warnings, out.Refusal)
		if warned := strings.Contains(strings.Join(out.Warnings, " "), "fewer animated points"); out.Status != craftagent.StatusSaved || warned && !c.fewer {
			t.Errorf("fewer %v: %+v", c.fewer, out)
		}
	}
	r := pinnedRig(t, "testdata/animated.pptx")
	out, inv := r.saved("slide.notes", `{"slide":2,"text":"Jen krátce."}`)
	if lost := total(inv.slides[1], kindNotesLink) == 0; lost != strings.Contains(strings.Join(out.Warnings, " "), "link in speaker notes") {
		t.Errorf("link lost: %v, warnings %q", lost, out.Warnings)
	}
}

// keepsAll saves the presentation unchanged and names everything the save lost.
func keepsAll(t *testing.T, base []byte) {
	t.Helper()
	r := pinnedRigOf(t, base)
	started := time.Now()
	_, saved, err := r.adapter.(craftagent.EngineScoped).Adapter.(*Adapter).script(craftagent.WithEngine(t.Context(), r.adapter.(craftagent.EngineScoped).Engine), r.binding.Document, base, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("saved in %s, %d bytes from %d", time.Since(started).Round(time.Millisecond), len(saved), len(base))
	was, err := inspect(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	is, err := inspect(t.Context(), saved)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range was.lost(is) {
		t.Errorf("%s: %s", l.Part, l.Reason)
	}
	// The files are ours: what differs may be shown.
	differ := func(part string, was, is facts) {
		for f, n := range was {
			if is[f] < n {
				t.Logf("%s lost %s %q (%d of %d kept)", part, f.kind.one, clip(f.value, 200), is[f], n)
			}
		}
		for f, n := range is {
			if was[f] < n {
				t.Logf("%s has new %s %q", part, f.kind.one, clip(f.value, 200))
			}
		}
	}
	differ("presentation", was.whole, is.whole)
	for i := range min(len(was.slides), len(is.slides)) {
		differ(fmt.Sprintf("slide %d", i+1), was.slides[i], is.slides[i])
	}
}

// objectWith is the id of the slide's object that says text.
func (r *rig) objectWith(slide int, text string) int64 {
	r.Helper()
	out := r.call("slide.inspect", fmt.Sprintf(`{"slide":%d}`, slide))
	var v struct {
		Shapes []struct {
			ID   int64  `json:"id"`
			Text string `json:"text"`
		} `json:"shapes"`
	}
	if out.Status != craftagent.StatusRead || json.Unmarshal(out.Result, &v) != nil {
		r.Fatalf("%+v %+v", out, out.Refusal)
	}
	for _, s := range v.Shapes {
		if strings.Contains(s.Text, text) {
			return s.ID
		}
	}
	r.Fatalf("slide %d has no object with %q: %s", slide, text, out.Result)
	return 0
}

func TestPinnedEngineRunsEveryTool(t *testing.T) {
	r := pinnedRig(t, "testdata/notes.pptx")
	c, err := r.service.Catalog(t.Context(), r.adapter, r.binding)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Withheld) != 0 || len(c.Tools) != len(craftagent.MustPolicy(App).Tools) {
		t.Fatalf("withheld %+v", c.Withheld)
	}
	scoped := r.adapter.(craftagent.EngineScoped)
	logo := testFile(t, "../../../cmd/crewship/seeddata/showcase/app/client-report/brand/crewship.png")
	// A photo of 60 × 20 a phone stored on its side.
	var side bytes.Buffer
	if err := jpeg.Encode(&side, image.NewGray(image.Rect(0, 0, 20, 60)), nil); err != nil {
		t.Fatal(err)
	}
	phone := []byte("\xff\xd8\xff\xe1\x00\x22Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00" + side.String()[2:])
	scoped.Files = func(_ context.Context, path string, _ int64) ([]byte, error) {
		if strings.HasSuffix(path, ".jpg") {
			return phone, nil
		}
		return logo, nil
	}
	r.adapter = scoped
	if _, inv := r.saved("text.set", fmt.Sprintf(`{"slide":1,"id":%d,"text":"Nový „nadpis“"}`, r.objectWith(1, "Co říct"))); !has(inv.slides[0], kindText, "Nový „nadpis“") {
		t.Error("text.set")
	}
	if _, inv := r.saved("slide.notes", `{"slide":1,"text":"Jiná poznámka"}`); !has(inv.slides[0], kindNotes, "Jiná poznámka") {
		t.Error("slide.notes")
	}
	r.saved("slide.notes", `{"slide":3,"text":"Poznámka, kde žádná nebyla"}`)
	r.saved("slide.hide", `{"slide":2,"hidden":false}`)
	r.saved("slide.move", `{"slide":3,"to":1}`)
	r.saved("slide.duplicate", `{"slide":1}`)
	r.saved("slide.new", `{"at":2,"title":"Přidaný","layout":"Title and Content","body":"První\n\tDruhý"}`)
	r.saved("slide.delete", `{"slide":2}`)
	r.saved("insert.picture", `{"slide":1,"source":"/output/eva/logo.png","alt":"Logo"}`)
	if out, _ := r.saved("insert.picture", `{"slide":1,"source":"attachment:phone.jpg","alt":"Fotka"}`); len(out.Warnings) != 0 {
		t.Errorf("a phone photo: %q", out.Warnings)
	}
	out, _ := r.saved(batch, `{"commands":[{"command":"slide.new","params":{"title":"Dávka"}},{"command":"slide.hide","params":{"slide":5,"hidden":true}},{"command":"slide.move","params":{"slide":5,"to":1}}]}`)
	if len(out.Changes) != 3 {
		t.Errorf("batch %+v", out)
	}
	before := out.Version
	if out = r.call(batch, `{"commands":[{"command":"slide.hide","params":{"slide":1,"hidden":false}},{"command":"text.set","params":{"slide":1,"id":987654,"text":"x"}}]}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
		t.Errorf("a failed step: %+v %+v", out, out.Refusal)
	}
	if head, _, _ := r.store.Head(t.Context(), r.binding); head != before {
		t.Error("a failed batch saved something")
	}
	r = pinnedRig(t, "testdata/numbers.pptx")
	if _, inv := r.saved("text.set", fmt.Sprintf(`{"slide":1,"id":%d,"text":"Upravená buňka","row":2,"column":1}`, r.table(1))); !has(inv.slides[0], kindText, "Upravená buňka") {
		t.Error("table cell")
	}
}

func (r *rig) table(slide int) int64 {
	r.Helper()
	out := r.call("slide.inspect", fmt.Sprintf(`{"slide":%d}`, slide))
	var v struct {
		Shapes []struct {
			ID    int64           `json:"id"`
			Table json.RawMessage `json:"table"`
		} `json:"shapes"`
	}
	_ = json.Unmarshal(out.Result, &v)
	for _, s := range v.Shapes {
		if s.Table != nil {
			return s.ID
		}
	}
	r.Fatalf("no table: %s", out.Result)
	return 0
}

// Less usual content: what the engine does with it is logged, and the answer has to agree with it. A change
// is refused when the outline says that something would be lost, and saved when it does not.
func TestPinnedEngineAgreesWithItsOutline(t *testing.T) {
	notes, extras := testFile(t, "testdata/notes.pptx"), testFile(t, "testdata/extras.pptx")
	for name, raw := range map[string][]byte{
		"sensitivity label":       related(t, notes, "_rels/.rels", "http://schemas.microsoft.com/office/2020/02/relationships/classificationlabels", "docMetadata/LabelInfo.xml", "docMetadata/LabelInfo.xml", `<clbl:labelList xmlns:clbl="http://schemas.microsoft.com/office/2020/mipLabelMetadata"><clbl:label id="{aaaaaaaa-0000-0000-0000-000000000001}" enabled="1" method="Standard" siteId="{bbbbbbbb-0000-0000-0000-000000000002}" removed="0"/></clbl:labelList>`),
		"organization's property": related(t, notes, "_rels/.rels", office+"custom-properties", "docProps/custom.xml", "docProps/custom.xml", `<Properties xmlns="http://schemas.openxmlformats.org/officeDocument/2006/custom-properties" xmlns:vt="http://schemas.openxmlformats.org/officeDocument/2006/docPropsVTypes"><property fmtid="{D5CDD505-2E9C-101B-9397-08002B2CF9AE}" pid="2" name="Case"><vt:lpwstr>7</vt:lpwstr></property></Properties>`),
		"password":                replaced(t, notes, "ppt/presentation.xml", "<p:extLst>", `<p:modifyVerifier cryptProviderType="rsaAES" cryptAlgorithmClass="hash" cryptAlgorithmType="typeAny" cryptAlgorithmSid="14" spinCount="100000" saltData="AAAAAAAAAAAAAAAAAAAAAA==" hashData="AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="/><p:extLst>`),
		"two same comments":       replaced(t, extras, "ppt/comments/comment1.xml", "</p:cmLst>", `<p:cm authorId="0" dt="2026-12-23T10:00:00.000" idx="2"><p:pos x="20" y="20"/><p:text>Doplnit čísla za prosinec.</p:text></p:cm></p:cmLst>`),
		"signature":               signed(t, notes),
	} {
		t.Run(name, func(t *testing.T) {
			r := pinnedRig(t, "testdata/notes.pptx")
			r.store.HumanSave(raw)
			outline := r.call("document.inspect", `{}`)
			lost := strings.Contains(string(outline.Result), `"not_kept`)
			out := r.call("slide.notes", `{"slide":1,"text":"Jiná poznámka"}`)
			t.Logf("lost: %v, change: %s %+v", lost, out.Status, out.Refusal)
			if outline.Status != craftagent.StatusRead || lost == (out.Status == craftagent.StatusSaved) || name == "signature" && !lost {
				t.Errorf("%s\n%+v %+v", outline.Result, out, out.Refusal)
			}
		})
	}
}

// What the engine is known to drop is named before anything is changed, and the original stays.
func TestPinnedEngineNamesALostEquation(t *testing.T) {
	r := pinnedRig(t, "testdata/equation.pptx")
	outline := r.call("document.inspect", `{}`)
	t.Logf("outline: %s", outline.Result)
	out := r.call("slide.new", `{"title":"Další"}`)
	if strings.Contains(string(outline.Result), "equation") != (out.Refusal != nil && out.Refusal.Reason == craftagent.ReasonLostFidelity) {
		t.Errorf("the outline and the change disagree: %+v %+v", out, out.Refusal)
	}
	if out.Status == craftagent.StatusSaved {
		t.Log("this engine keeps the equation")
	}
}

// A whole presentation from one call, in the real engine: the layouts have the places arrange looks for, the
// ids of the first run hold in the second, and a text that runs off its slide is named.
func TestPinnedEngineWritesAWholePresentation(t *testing.T) {
	r := pinnedRig(t, newDeck)
	r.binding.Source = craftagent.SourceCreated
	started := time.Now()
	out, inv := r.saved(insertSlides, wholeDeck)
	t.Logf("%s: %s", time.Since(started).Round(time.Millisecond), out.Stored)
	if len(inv.slides) != 5 || strings.Contains(string(out.Stored), "too_long") {
		t.Errorf("%d slides, %s", len(inv.slides), out.Stored)
	}
	for i := range inv.slides {
		t.Logf("slide %d: %s", i+1, r.call("slide.inspect", fmt.Sprintf(`{"slide":%d}`, i+1)).Result)
	}
	long := strings.TrimSuffix(strings.Repeat(`Tahle odrážka je dost dlouhá na to, aby se na snímku zalomila na dva řádky, a proto zabere víc místa.\n`, 14), `\n`)
	if out, _ = r.saved(insertSlides, `{"slides":[{"title":"Dlouhý","body":"`+long+`"},{"title":"Krátký","body":"Jedna\nDva"}]}`); !strings.Contains(string(out.Stored), `"too_long":[{"slide":6,"part":"body"}]`) {
		t.Errorf("%s", out.Stored)
	}
	for _, name := range themes {
		if _, inv = r.saved(setTheme, `{"theme":"`+name+`"}`); inv.themes[inv.masters[0]].name != name {
			t.Errorf("%s: %+v", name, inv.themes)
		}
	}
	for _, kind := range chartTypes {
		r.saved(insertSlides, `{"slides":[{"title":"`+kind+`","chart":{"type":"`+kind+`","categories":["A","B"],"series":[{"name":"S","values":[1,2.25]}]}}]}`)
	}
	r = pinnedRig(t, "testdata/notes.pptx")
	r.saved(insertSlides, `{"at":2,"slides":[{"title":"Uprostřed","body":"Text","table":[["a","b"],["1","2"]]}]}`)
}
