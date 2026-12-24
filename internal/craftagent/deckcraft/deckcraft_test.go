package deckcraft

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/craftagenttest"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// standIn takes the place of DeckCraft in these tests: the command line of deckcraft-cli as its source has
// it, on the few commands the adapter sends. It proves the adapter, not that DeckCraft behaves this way.
type standIn struct {
	t       *testing.T
	spoil   func(command bool, saved []byte) []byte // what this engine loses; command: not the untouched save
	scripts []string
}

func (e *standIn) Application() string    { return App }
func (e *standIn) Runtime() string        { return "test" }
func (e *standIn) SHA256() string         { return "stand-in" }
func (e *standIn) Root(dir string) string { return dir }

var (
	slideEntry = regexp.MustCompile(`<p:sldId id="(\d+)" r:id="([^"]+)"/>`)
	runWords   = regexp.MustCompile(`<a:t>([^<]*)</a:t>`)
	runText    = regexp.MustCompile(`<a:t>[^<]*</a:t>`)
)

func (e *standIn) Run(_ context.Context, _ string, args []string, stdout, stderr io.Writer) error {
	if args[0] == "commands" {
		for _, id := range []string{"document.inspect", "slide.inspect", "slide.go", "shape.inspect", "text.set", "slide.notes", "slide.new", "slide.duplicate", "slide.hide", "slide.move", "slide.delete", "insert.picture", "shape.altText", "file.saveAs", "design.theme", "design.colors", "edit.select", "edit.selectAll", "edit.delete", "format.autofit", "format.size", "insert.table", "insert.chart"} {
			fmt.Fprintf(stdout, "%s — Label: {}\n", id)
		}
		return nil
	}
	opt := func(name string) string {
		if i := slices.Index(args, name); i >= 0 {
			return args[i+1]
		}
		return ""
	}
	raw, err := os.ReadFile(opt("--in"))
	if err != nil {
		return err
	}
	parts := map[string]string{}
	var order []string
	edited(e.t, raw, func(name, content string) *string {
		parts[name], order = content, append(order, name)
		return &content
	})
	main := parts["ppt/presentation.xml"]
	slides := slideEntry.FindAllString(main, -1)
	part := func(i int) string {
		id := slideEntry.FindStringSubmatch(slides[i])[2]
		return "ppt/" + regexp.MustCompile(`Id="` + id + `"[^>]*Target="([^"]+)"`).FindStringSubmatch(parts["ppt/_rels/presentation.xml.rels"])[1]
	}
	added := len(order) // a number no part of an earlier version has
	add := func(at int, content, rels string) {
		added++
		name, id := fmt.Sprintf("ppt/slides/slide9%d.xml", added), fmt.Sprintf("rId9%d", added)
		parts[name], parts["ppt/slides/_rels/"+name[len("ppt/slides/"):]+".rels"] = content, rels
		order = append(order, name, "ppt/slides/_rels/"+name[len("ppt/slides/"):]+".rels")
		parts["ppt/_rels/presentation.xml.rels"] = strings.Replace(parts["ppt/_rels/presentation.xml.rels"], "</Relationships>",
			`<Relationship Id="`+id+`" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="`+name[len("ppt/"):]+`"/></Relationships>`, 1)
		slides = slices.Insert(slides, at, fmt.Sprintf(`<p:sldId id="%d" r:id="%s"/>`, 900+added, id))
	}
	current, grown, list := 0, map[string]bool{}, opt("--cmd-file")
	if list != "" {
		script, err := os.ReadFile(list)
		if err != nil {
			return err
		}
		e.scripts = append(e.scripts, string(script))
		for n, l := range strings.Split(strings.TrimSpace(string(script)), "\n") {
			id, params, _ := strings.Cut(l, "=")
			var p struct {
				Index, From, To, At int
				ID                  int64
				Text, Title, Path   string
				Layout, Body, Name  string
				Data                [][]string
				IDs                 []int64
				Categories          []string
				Series              []series
				Colors              map[string]string
				Cell                []int
				Hidden              bool
				Mode                string
			}
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return err
			}
			fail := func(why string) error {
				fmt.Fprintf(stderr, "deckcraft-cli: %s:%d: %s\n", list, n+1, why)
				return errors.New("exit status 1")
			}
			result := `null`
			object := regexp.MustCompile(fmt.Sprintf(`(?s)<p:(?:sp|graphicFrame)><p:nv\w+><p:cNvPr id="%d".*?</p:(?:sp|graphicFrame)>`, p.ID))
			switch id {
			case "document.inspect":
				var out []string
				for i := range slides {
					out = append(out, fmt.Sprintf(`{"index":%d,"id":%d,"title":"T"}`, i, 256+i))
				}
				result = `{"path":"` + opt("--in") + `","dirty":false,"slides":[` + strings.Join(out, ",") + `]}`
			case "slide.inspect":
				if p.Index >= len(slides) {
					return fail(fmt.Sprintf("slide.inspect: no slide %d", p.Index))
				}
				result = fmt.Sprintf(`{"index":%d,"shapes":[{"id":3}],"notesBody":{}}`, p.Index)
				if strings.Contains(parts[part(p.Index)], "<!--new-->") {
					result = `{"shapes":` + newShapes(parts[part(p.Index)], grown[part(p.Index)]) + `}`
				}
			case "slide.go":
				current = p.Index
			case "shape.inspect":
				if !object.MatchString(parts[part(current)]) {
					return fail(fmt.Sprintf("shape.inspect: no shape %d in %s", p.ID, opt("--in")))
				}
				words := ""
				for _, m := range runWords.FindAllStringSubmatch(object.FindString(parts[part(current)]), -1) {
					words += m[1]
				}
				text, _ := json.Marshal(words)
				result = `{"shape":{"text":{"paragraphs":[{"runs":[{"text":` + string(text) + `,"props":{"bold":true}},{"text":"","props":{}}]}]}}}`
			case "text.set":
				parts[part(current)] = object.ReplaceAllStringFunc(parts[part(current)], func(s string) string {
					// The first run gets the text, the others go; a table keeps its cells but the one set.
					k, cell := -1, 0
					if p.Cell != nil {
						cell = p.Cell[0]*3 + p.Cell[1]
					}
					return runText.ReplaceAllStringFunc(s, func(r string) string {
						switch k++; {
						case k == cell:
							return "<a:t>" + p.Text + "</a:t>"
						case p.Cell != nil:
							return r
						}
						return "<a:t></a:t>"
					})
				})
			case "slide.notes":
				name := strings.Replace(part(p.Index), "slides/slide", "notesSlides/notesSlide", 1)
				if strings.Contains(parts[part(p.Index)], "<!--new-->") {
					rels := "ppt/slides/_rels/" + part(p.Index)[len("ppt/slides/"):] + ".rels"
					parts[name], order = `<p:notes xmlns:a="a" xmlns:p="p"><p:sp><p:nvPr><p:ph type="body"/></p:nvPr><p:txBody><a:p><a:r><a:t></a:t></a:r></a:p></p:txBody></p:sp></p:notes>`, append(order, name)
					parts[rels] = strings.Replace(parts[rels], "</Relationships>", `<Relationship Id="rIdN" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="../notesSlides/`+name[strings.LastIndex(name, "/")+1:]+`"/></Relationships>`, 1)
				}
				first := true
				parts[name] = runText.ReplaceAllStringFunc(parts[name], func(string) string {
					defer func() { first = false }()
					if first {
						return "<a:t>" + p.Text + "</a:t>"
					}
					return "<a:t></a:t>"
				})
			case "slide.hide":
				s := parts[part(p.Index)]
				if p.Hidden == strings.Contains(s, ` show="0"`) {
					break
				}
				s = strings.Replace(s, ` show="0"`, "", 1)
				if p.Hidden {
					s = strings.Replace(s, "<p:sld ", `<p:sld show="0" `, 1)
				}
				parts[part(p.Index)] = s
			case "slide.move":
				s := slides[p.From]
				slides = slices.Insert(slices.Delete(slides, p.From, p.From+1), p.To, s)
			case "slide.delete":
				slides = slices.Delete(slides, p.Index, p.Index+1)
			case "slide.duplicate":
				from := part(p.Index)
				add(p.Index+1, parts[from], parts["ppt/slides/_rels/"+from[len("ppt/slides/"):]+".rels"])
			case "edit.selectAll", "edit.select", "format.size":
			case "format.autofit":
				grown[part(current)] = p.Mode == "resize"
			case "edit.delete":
				parts[part(current)] = regexp.MustCompile(fmt.Sprintf(`<p:sp><p:nvSpPr><p:cNvPr id="%d".*?</p:sp>`, p.IDs[0])).ReplaceAllString(parts[part(current)], "")
			case "insert.table":
				rows := ""
				for _, row := range p.Data {
					rows += "<a:tr>"
					for _, c := range row {
						rows += "<a:tc><a:txBody><a:p><a:r><a:t>" + c + "</a:t></a:r></a:p></a:txBody></a:tc>"
					}
					rows += "</a:tr>"
				}
				parts[part(current)] = strings.Replace(parts[part(current)], "</p:spTree>", "<p:graphicFrame><a:tbl>"+rows+"</a:tbl></p:graphicFrame></p:spTree>", 1)
			case "insert.chart":
				added++
				name, slide := fmt.Sprintf("ppt/charts/added%d.xml", added), part(current)
				rels, words := "ppt/slides/_rels/"+slide[len("ppt/slides/"):]+".rels", "<c:t>"+p.Title+"</c:t>"
				for _, c := range p.Categories {
					words += "<c:v>" + c + "</c:v>"
				}
				for _, one := range p.Series {
					words += "<c:v>" + one.Name + "</c:v>"
					for _, v := range one.Values {
						words += fmt.Sprintf("<c:v>%v</c:v>", v)
					}
				}
				parts[name], order = `<c:chartSpace xmlns:c="c">`+words+`</c:chartSpace>`, append(order, name)
				parts[rels] = strings.Replace(parts[rels], "</Relationships>", fmt.Sprintf(`<Relationship Id="rIdC%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/chart" Target="../charts/added%d.xml"/></Relationships>`, added, added), 1)
				parts[slide] = strings.Replace(parts[slide], "</p:spTree>", fmt.Sprintf(`<p:graphicFrame><c:chart xmlns:c="c" r:id="rIdC%d"/></p:graphicFrame></p:spTree>`, added), 1)
			case "design.theme":
				parts["ppt/theme/theme1.xml"] = regexp.MustCompile(`(<a:theme [^>]*name=")[^"]*`).ReplaceAllString(parts["ppt/theme/theme1.xml"], "${1}"+p.Name)
			case "design.colors":
				for k, v := range p.Colors {
					parts["ppt/theme/theme1.xml"] = regexp.MustCompile(`<a:`+k+`>.*?</a:`+k+`>`).ReplaceAllString(parts["ppt/theme/theme1.xml"], `<a:`+k+`><a:srgbClr val="`+v[1:]+`"/></a:`+k+`>`)
				}
			case "slide.new":
				if p.Layout != "" {
					add(p.At, newSlideXML(p.Layout, p.Title, p.Body, 100*added), regexp.MustCompile(`(?s)<Relationship [^>]*/(notesSlide|image|comments)"[^>]*>`).ReplaceAllString(parts["ppt/slides/_rels/"+part(0)[len("ppt/slides/"):]+".rels"], ""))
					break
				}
				from := part(0)
				first := true
				add(p.At, runText.ReplaceAllStringFunc(parts[from], func(string) string {
					defer func() { first = false }()
					if first {
						return "<a:t>" + p.Title + "</a:t>"
					}
					return "<a:t></a:t>"
				}), parts["ppt/slides/_rels/"+from[len("ppt/slides/"):]+".rels"])
			case "insert.picture":
				data, err := os.ReadFile(p.Path)
				if err != nil {
					return fail("insert.picture: " + err.Error())
				}
				added++
				media, slide := fmt.Sprintf("ppt/media/added%d.png", added), part(current)
				rels := "ppt/slides/_rels/" + slide[len("ppt/slides/"):] + ".rels"
				parts[media], order = string(data), append(order, media)
				parts[rels] = strings.Replace(parts[rels], "</Relationships>", fmt.Sprintf(`<Relationship Id="rIdP%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="../media/added%d.png"/></Relationships>`, added, added), 1)
				parts[slide] = strings.Replace(parts[slide], "</p:spTree>", fmt.Sprintf(`<p:pic><p:nvPicPr><p:cNvPr id="9%d" name="Picture" descr="selected"/><p:cNvPicPr/><p:nvPr/></p:nvPicPr><p:blipFill><a:blip r:embed="rIdP%d"/></p:blipFill><p:spPr/></p:pic></p:spTree>`, added, added), 1)
			case "shape.altText":
				parts[part(current)] = strings.Replace(parts[part(current)], `descr="selected"`, `descr="`+p.Text+`"`, 1)
			default:
				return fail("unknown command")
			}
			fmt.Fprintf(stdout, "%s → %s\n", id, result)
		}
	}
	if out := opt("--save"); out != "" {
		parts["ppt/presentation.xml"] = regexp.MustCompile(`<p:sldIdLst>.*?</p:sldIdLst>`).ReplaceAllString(main, "<p:sldIdLst>"+strings.Join(slides, "")+"</p:sldIdLst>")
		saved := zipped(e.t, order, parts)
		if e.spoil != nil {
			saved = e.spoil(list != "", saved)
		}
		return os.WriteFile(out, saved, 0o600)
	}
	return nil
}

type rig struct {
	*testing.T
	engine  *standIn
	service *craftagent.Service
	store   *craftagenttest.Store
	adapter craftagent.Adapter
	binding craftagent.Binding
	calls   int
}

func newRig(t *testing.T, file string) *rig { return rigOf(t, testFile(t, file)) }

func rigOf(t *testing.T, raw []byte) *rig {
	svc, store, _, _, _ := craftagenttest.Service(App, raw)
	e := &standIn{t: t}
	return &rig{T: t, engine: e, service: svc, store: store,
		adapter: craftagent.EngineScoped{Adapter: &Adapter{Engine: craftagent.ContextEngine}, Engine: e},
		binding: craftagent.Binding{WorkspaceID: "ws", UserID: "u", AgentID: "a", CrewID: "c", RunID: "r", ChatID: "ch", MessageID: "m", Source: craftagent.SourceAttached, Write: true,
			Document: craftagent.Document{WorkspaceID: "ws", PageID: "p1", App: App, Format: Format, Name: "deck.pptx", Head: 1}}}
}

func (r *rig) call(tool, params string) craftagent.Outcome {
	r.Helper()
	head, _, err := r.store.Head(r.Context(), r.binding)
	if err != nil {
		r.Fatal(err)
	}
	r.binding.Document.Head = head
	r.calls++
	return r.service.Call(r.Context(), r.adapter, r.binding, craftagent.Call{Tool: tool, Params: json.RawMessage(params), BaseVersion: head, RequestID: "r-" + strconv.Itoa(r.calls)})
}

func (r *rig) saved(tool, params string) (craftagent.Outcome, *inventory) {
	r.Helper()
	out := r.call(tool, params)
	if out.Status != craftagent.StatusSaved {
		r.Fatalf("%s: %+v %+v", tool, out, out.Refusal)
	}
	_, raw, err := r.store.Head(r.Context(), r.binding)
	if err != nil {
		r.Fatal(err)
	}
	inv, err := inspect(r.Context(), raw)
	if err != nil {
		r.Fatal(err)
	}
	return out, inv
}

func has(f facts, k kind, value string) bool { return f[fact{k, value}] > 0 }

func TestCatalogOffersEveryDeclaredTool(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	c, err := r.service.Catalog(t.Context(), r.adapter, r.binding)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Withheld) != 0 || len(c.Tools) != len(craftagent.MustPolicy(App).Tools) || c.Handoff != craftagent.HandoffLease {
		t.Fatalf("tools %+v withheld %+v", c.Tools, c.Withheld)
	}
	for _, tool := range c.Tools {
		if tool.Description == "" || !json.Valid(tool.InputSchema) {
			t.Errorf("%s is not described", tool.Name)
		}
	}
}

func TestReadsNumberSlidesFromOne(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	out := r.call("document.inspect", `{}`)
	if s := string(out.Result); out.Status != craftagent.StatusRead || !strings.Contains(s, `"slide":1`) || !strings.Contains(s, `"slide":3`) || strings.Contains(s, "index") || strings.Contains(s, "path") || strings.Contains(s, "in.pptx") {
		t.Errorf("%+v %s", out, s)
	}
	out = r.call("slide.inspect", `{"slide":2}`)
	if s := string(out.Result); !strings.Contains(s, `"slide":2`) || strings.Contains(s, "notesBody") || !strings.Contains(r.engine.scripts[1], `{"index":1}`) {
		t.Errorf("%s %q", s, r.engine.scripts)
	}
	if out = r.call("slide.inspect", `{"slide":9}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid || strings.Contains(fmt.Sprint(out.Refusal.Detail), "commands.txt") {
		t.Errorf("%+v", out.Refusal)
	}
}

func TestWritesChangeOnlyWhatTheyName(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	out, inv := r.saved("text.set", `{"slide":2,"id":3,"text":"Nový text"}`)
	if !has(inv.slides[1], kindText, "Nový text") || out.Changes[0].Target != "slide:2/object:3" || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "more than one format") {
		t.Errorf("text: %+v", out)
	}
	if _, inv = r.saved("slide.notes", `{"slide":1,"text":"Jiná poznámka"}`); !has(inv.slides[0], kindNotes, "Jiná poznámka") {
		t.Error("notes were not set")
	}
	if _, inv = r.saved("slide.hide", `{"slide":2,"hidden":false}`); total(inv.slides[1], kindHidden) != 0 {
		t.Error("the slide is still hidden")
	}
	if _, inv = r.saved("slide.move", `{"slide":3,"to":1}`); total(inv.slides[0], kindAnimation) != 1 {
		t.Error("the slide was not moved")
	}
	if _, inv = r.saved("slide.duplicate", `{"slide":1}`); len(inv.slides) != 4 || total(inv.slides[1], kindAnimation) != 1 {
		t.Error("the slide was not copied")
	}
	if _, inv = r.saved("slide.new", `{"at":2,"title":"Přidaný"}`); len(inv.slides) != 5 || !has(inv.slides[1], kindText, "Přidaný") {
		t.Error("the slide was not added")
	}
	out, inv = r.saved("slide.delete", `{"slide":2}`)
	if len(inv.slides) != 4 || !strings.Contains(strings.Join(out.Warnings, " "), "deleted slide 2") {
		t.Errorf("delete: %+v", out)
	}
}

func TestTableCellIsSetByRowAndColumn(t *testing.T) {
	r := newRig(t, "testdata/czech.pptx")
	if out := r.call("text.set", `{"slide":1,"id":3,"text":"x","row":1}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
		t.Errorf("a row without a column: %+v", out)
	}
	r = newRig(t, "testdata/numbers.pptx")
	r.call("text.set", `{"slide":1,"id":3,"text":"x","row":3,"column":2}`)
	if s := strings.Join(r.engine.scripts, ""); !strings.Contains(s, `"cell":[2,1]`) {
		t.Errorf("script %q", s)
	}
}

func TestBatchIsOneVersion(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	out, inv := r.saved(batch, `{"commands":[
		{"command":"slide.new","params":{"at":1,"title":"Úvod"}},
		{"command":"text.set","params":{"slide":3,"id":2,"text":"Už není skrytý"}},
		{"command":"slide.hide","params":{"slide":3,"hidden":false}},
		{"command":"slide.delete","params":{"slide":4}}]}`)
	if out.Version != 2 || len(out.Changes) != 4 || len(inv.slides) != 3 || !has(inv.slides[2], kindText, "Už není skrytý") || total(inv.slides[2], kindHidden) != 0 {
		t.Errorf("%+v", out)
	}
	if !strings.Contains(strings.Join(out.Warnings, " "), "deleted slide 4, as numbered at step 4") {
		t.Errorf("warnings %q", out.Warnings)
	}
}

func TestParamsAreRefusedBeforeTheEngineRuns(t *testing.T) {
	many := `{"commands":[` + strings.Repeat(`{"command":"slide.hide","params":{"slide":1,"hidden":true}},`, maxSteps) + `{"command":"slide.hide","params":{"slide":1,"hidden":true}}]}`
	for _, c := range [][2]string{
		{"slide.delete", `{"slide":4}`}, {"slide.delete", `{"slide":0}`}, {"slide.delete", `{}`}, {"slide.delete", `{"ids":[1,2,3]}`}, {"slide.delete", `{"slide":null}`},
		{"slide.hide", `{"slide":9,"hidden":true}`}, {"slide.hide", `{"slide":1}`}, {"slide.move", `{"slide":1,"to":4}`}, {"slide.new", `{"at":5}`},
		{"slide.new", `{"path":"/etc/passwd"}`}, {"text.set", `{"slide":1,"id":2,"text":"x","data":"AAAA"}`}, {"text.set", `{"slide":1,"id":"2","text":"x"}`}, {"slide.notes", `[]`},
		{batch, `{"commands":[]}`}, {batch, many}, {batch, `{"commands":[{"command":"file.saveAs","params":{"path":"/x"}}]}`}, {batch, `{"commands":[{"command":"command.batch","params":{}}]}`},
		{batch, `{"onError":"continue","commands":[{"command":"slide.delete","params":{"slide":1}}]}`},
		{batch, `{"commands":[{"command":"slide.delete","params":{"slide":1}},{"command":"slide.delete","params":{"slide":1}},{"command":"slide.delete","params":{"slide":1}}]}`},
	} {
		r := newRig(t, "testdata/notes.pptx")
		if out := r.call(c[0], c[1]); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid {
			t.Errorf("%s %.80s: %+v", c[0], c[1], out)
		}
		if len(r.engine.scripts) != 0 {
			t.Errorf("%s %.80s reached the engine", c[0], c[1])
		}
	}
}

func TestAFailedCommandSavesNothingAndSaysWhich(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	out := r.call(batch, `{"commands":[{"command":"slide.hide","params":{"slide":1,"hidden":true}},{"command":"text.set","params":{"slide":1,"id":77,"text":"x"}}]}`)
	detail := fmt.Sprint(out.Refusal)
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "no shape 77") || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "step:2") {
		t.Errorf("%s %+v", detail, out.Refusal)
	}
	// The engine names its file by the folder it worked in; the agent gets the name alone.
	if words := fmt.Sprint(out.Refusal.Detail); !strings.Contains(words, "in.pptx") || strings.Contains(words, "/in.pptx") || strings.Contains(words, "deckcraft-agent-") {
		t.Errorf("the refusal shows the working folder: %s", words)
	}
	if head, _, _ := r.store.Head(t.Context(), r.binding); head != 1 {
		t.Errorf("version %d was saved", head)
	}
}

func TestAWriteThatWouldLoseSomethingIsRefused(t *testing.T) {
	for _, c := range []struct {
		name, want string
		spoil      func(t *testing.T) func(bool, []byte) []byte
	}{
		{"on every save", "Slide 3 would lose 1 animation", func(t *testing.T) func(bool, []byte) []byte {
			return func(_ bool, b []byte) []byte { return cut(t, b, "ppt/slides/slide3.xml", "<p:timing>", "</p:timing>") }
		}},
		{"on the slide of the edit", "Slide 1 would lose 1 speaker note", func(t *testing.T) func(bool, []byte) []byte {
			return func(command bool, b []byte) []byte {
				if !command {
					return b
				}
				return cut(t, b, "ppt/slides/_rels/slide1.xml.rels", `<Relationship Id="rId2"`, "/>")
			}
		}},
		{"on another slide", "Slide 2 would lose 1 text", func(t *testing.T) func(bool, []byte) []byte {
			return func(command bool, b []byte) []byte {
				if !command {
					return b
				}
				return replaced(t, b, "ppt/slides/slide2.xml", "přeskočí", "ukáže")
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, "testdata/notes.pptx")
			r.engine.spoil = c.spoil(t)
			out := r.call("text.set", `{"slide":1,"id":2,"text":"Nový nadpis"}`)
			if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity || !strings.Contains(fmt.Sprint(out.Refusal.Detail), c.want) {
				t.Errorf("%+v %+v", out, out.Refusal)
			}
			if head, _, _ := r.store.Head(t.Context(), r.binding); head != 1 {
				t.Errorf("version %d was saved", head)
			}
		})
	}
}

func TestAPictureComesFromTheRunsFiles(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	picture := func(width, height uint32) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 1, 1))); err != nil {
			t.Fatal(err)
		}
		// The size a header claims: IHDR data starts at 16, its checksum at 29.
		raw := b.Bytes()
		binary.BigEndian.PutUint32(raw[16:], width)
		binary.BigEndian.PutUint32(raw[20:], height)
		binary.BigEndian.PutUint32(raw[29:], crc32.ChecksumIEEE(raw[12:29]))
		return raw
	}
	scoped := r.adapter.(craftagent.EngineScoped)
	scoped.Files = func(_ context.Context, path string, _ int64) ([]byte, error) {
		switch path {
		case "/output/eva/logo.png":
			return picture(1, 1), nil
		case "/output/eva/huge.png":
			return picture(50_000, 50_000), nil
		case "/output/eva/large.png":
			return picture(7_000, 7_000), nil
		case "/output/eva/logo.gif":
			// A whole GIF whose header says 1 × 1.
			return []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"), nil
		case "/output/eva/logo.webp":
			return []byte("RIFF\x1a\x00\x00\x00WEBPVP8L\x0d\x00\x00\x00\x2f\x00\x00\x00\x10\x07\x10\x11\x11\x88\x88\xfe\x07\x00"), nil
		case "/output/eva/notes.txt":
			return []byte("only text"), nil
		}
		return nil, craftagent.Refuse(craftagent.ReasonSource, nil)
	}
	r.adapter = scoped
	out, inv := r.saved("command.batch", `{"commands":[{"command":"slide.new","params":{"title":"Logo"}},{"command":"insert.picture","params":{"slide":4,"source":"/output/eva/logo.png","alt":"Logo zahradnictví","rect":[10,10,200,100]}}]}`)
	if total(inv.slides[3], kindPicture) != 1 || !has(inv.slides[3], kindAlt, "Logo zahradnictví") || len(out.Changes) != 2 {
		t.Errorf("%+v %+v", out, inv.slides[3])
	}
	if s := strings.Join(r.engine.scripts, ""); strings.Contains(s, "/output/") || strings.Contains(s, "logo.png") {
		t.Errorf("the engine was told the run's path: %s", s)
	}
	for params, reason := range map[string]string{
		`{"slide":1,"source":"/output/eva/notes.txt","alt":"x"}`:                  craftagent.ReasonInvalid,
		`{"slide":1,"source":"/etc/passwd","alt":"x"}`:                            craftagent.ReasonSource,
		`{"slide":1,"source":"/output/eva/logo.png"}`:                             craftagent.ReasonInvalid,
		`{"slide":1,"source":"/output/eva/logo.png","alt":" "}`:                   craftagent.ReasonInvalid,
		`{"slide":1,"source":"/output/eva/logo.png","alt":"x","rect":[1,2]}`:      craftagent.ReasonInvalid,
		`{"slide":1,"source":"/output/eva/logo.png","alt":"x","path":"/in.pptx"}`: craftagent.ReasonInvalid,
	} {
		if out := r.call("insert.picture", params); out.Refusal == nil || out.Refusal.Reason != reason {
			t.Errorf("%s: %+v %+v", params, out, out.Refusal)
		}
	}
	if out := r.call("insert.picture", `{"slide":1,"source":"/output/eva/huge.png","alt":"x"}`); out.Refusal == nil || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "pixels") {
		t.Errorf("a huge picture: %+v %+v", out, out.Refusal)
	}
	for _, name := range []string{"logo.gif", "logo.webp"} {
		if out := r.call("insert.picture", `{"slide":1,"source":"/output/eva/`+name+`","alt":"x"}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "Convert it to PNG or JPEG first") {
			t.Errorf("%s: %+v %+v", name, out, out.Refusal)
		}
	}
	large := `{"command":"insert.picture","params":{"slide":1,"source":"/output/eva/large.png","alt":"x"}}`
	if out := r.call("command.batch", `{"commands":[`+large+`,`+large+`]}`); out.Refusal == nil || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "together") {
		t.Errorf("large pictures together: %+v %+v", out, out.Refusal)
	}
	scoped.Files = nil
	r.adapter = scoped
	if out := r.call("insert.picture", `{"slide":1,"source":"/output/eva/logo.png","alt":"x"}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonSource {
		t.Errorf("without files: %+v", out)
	}
	// A picture the engine dropped is no saved picture.
	scoped.Files = func(context.Context, string, int64) ([]byte, error) { return picture(1, 1), nil }
	r.adapter = scoped
	r.engine.spoil = func(command bool, b []byte) []byte {
		if !command {
			return b
		}
		return cut(t, b, "ppt/slides/slide1.xml", "<p:pic>", "</p:pic>")
	}
	if out := r.call("insert.picture", `{"slide":1,"source":"/output/eva/logo.png","alt":"x"}`); out.Refusal == nil || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "new picture") {
		t.Errorf("dropped: %+v %+v", out, out.Refusal)
	}
}

type copies struct {
	name    string
	content []byte
}

func (c *copies) CreateCopy(_ context.Context, _ craftagent.Binding, name, _ string, content []byte, _ craftagent.Outcome) (craftagent.Copy, error) {
	c.name, c.content = name, content
	return craftagent.Copy{PageID: "p2", Name: name, Version: 1}, nil
}

// What a save would lose may go to a new presentation: the original keeps its version and the answer says what
// the copy lacks.
func TestAWriteThatWouldLoseSomethingMayGoToACopy(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	r.engine.spoil = func(_ bool, b []byte) []byte { return cut(t, b, "ppt/slides/slide3.xml", "<p:timing>", "</p:timing>") }
	made := &copies{}
	r.service.Copies = made
	const params = `{"slide":1,"id":2,"text":"Nový nadpis"}`
	if out := r.call("text.set", params); out.Refusal == nil || !strings.Contains(out.Refusal.Hint, "copy_as") || made.content != nil {
		t.Fatalf("%+v %+v", out, out.Refusal)
	}
	out := r.service.Call(t.Context(), r.adapter, r.binding, craftagent.Call{Tool: "text.set", Params: json.RawMessage(params), BaseVersion: 1, RequestID: "copy", CopyAs: "Plán 2"})
	if out.Status != craftagent.StatusCopied || out.Copy == nil || out.Copy.PageID != "p2" || out.PageID != "p1" || made.name != "Plán 2" || !strings.Contains(fmt.Sprint(out.Losses), "Slide 3 would lose 1 animation") {
		t.Fatalf("%+v %+v", out, out.Refusal)
	}
	if inv, err := inspect(t.Context(), made.content); err != nil || len(inv.slides) == 0 {
		t.Fatalf("the copy: %v", err)
	}
	if head, _, _ := r.store.Head(t.Context(), r.binding); head != 1 {
		t.Errorf("the original has version %d", head)
	}
}

func TestVerifyDoesNotTrustTheEngine(t *testing.T) {
	base := testFile(t, "testdata/notes.pptx")
	call := craftagent.Call{Tool: "slide.hide", Params: json.RawMessage(`{"slide":1,"hidden":true}`)}
	hidden := replaced(t, base, "ppt/slides/slide1.xml", "<p:sld ", `<p:sld show="0" `)
	a := &Adapter{}
	if err := a.Verify(t.Context(), craftagent.Document{}, craftagent.Tool{}, call, base, hidden); err != nil {
		t.Error(err)
	}
	for name, bad := range map[string][]byte{
		"nothing done":   base,
		"also elsewhere": replaced(t, hidden, "ppt/slides/slide3.xml", "Text s animací", "Jiný text"),
		"a text added":   replaced(t, hidden, "ppt/slides/slide1.xml", "</p:spTree>", `<p:sp><p:txBody><a:p><a:r><a:t>navíc</a:t></a:r></a:p></p:txBody></p:sp></p:spTree>`),
	} {
		if r := craftagent.AsRefusal(a.Verify(t.Context(), craftagent.Document{}, craftagent.Tool{}, call, base, bad)); r == nil || r.Reason != craftagent.ReasonLostFidelity {
			t.Errorf("%s: %v", name, r)
		}
	}
}

func TestAChangeThatChangesNothingSavesNoVersion(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	if out := r.call("slide.hide", `{"slide":2,"hidden":true}`); out.Status != craftagent.StatusUnchanged {
		t.Errorf("%+v", out)
	}
}

// The engine is given a folder it could write a link into.
func TestTheSavedFileIsAPlainFile(t *testing.T) {
	dir, secret := t.TempDir(), t.TempDir()+"/secret"
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, dir+"/out.pptx"); err != nil {
		t.Fatal(err)
	}
	if b, err := readSaved(dir, "out.pptx"); err == nil {
		t.Errorf("read %q through a link", b)
	}
}

// The engine puts a title or a body only where the layout has a place for it, and says nothing otherwise.
func TestATextTheEngineDroppedIsNotSaved(t *testing.T) {
	for _, c := range [][3]string{
		{"slide.new", `{"title":"Nový","body":"Zmizí"}`, "no place for a body"},
		{"slide.notes", `{"slide":3,"text":"Zmizí"}`, "speaker notes"},
		{batch, `{"commands":[{"command":"slide.new","params":{"at":1,"body":"Zmizí"}},{"command":"slide.move","params":{"slide":1,"to":3}}]}`, "new slide 3"},
	} {
		r := newRig(t, "testdata/notes.pptx")
		out := r.call(c[0], c[1])
		if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid || !strings.Contains(fmt.Sprint(out.Refusal.Detail), c[2]) {
			t.Errorf("%s %s: %+v %+v", c[0], c[1], out, out.Refusal)
		}
		if head, _, _ := r.store.Head(t.Context(), r.binding); head != 1 {
			t.Errorf("%s: version %d was saved", c[0], head)
		}
	}
	r := newRig(t, "testdata/notes.pptx")
	r.engine.spoil = func(command bool, b []byte) []byte {
		if !command {
			return b
		}
		return replaced(t, b, "ppt/slides/slide1.xml", "Nový nadpis", "")
	}
	if out := r.call("text.set", `{"slide":1,"id":2,"text":"Nový nadpis"}`); out.Refusal == nil || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "object 2") {
		t.Errorf("%+v %+v", out, out.Refusal)
	}
}

// A text put where there was none replaces nothing, and an object set twice replaces one text: neither hides
// that another text of the slide is gone.
func TestANewTextDoesNotHideALostOne(t *testing.T) {
	whole := testFile(t, "testdata/notes.pptx")
	empty := replaced(t, whole, "ppt/slides/slide1.xml", "Co říct na začátku", "")
	empty = replaced(t, empty, "ppt/slides/slide1.xml", "</p:spTree>", `<p:sp><p:nvSpPr><p:cNvPr id="8" name="Other"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr><p:spPr/><p:txBody><a:bodyPr/><a:p><a:r><a:t>jiný text</a:t></a:r></a:p></p:txBody></p:sp></p:spTree>`)
	full := replaced(t, empty, "ppt/slides/slide1.xml", "<a:t></a:t>", "<a:t>Co říct na začátku</a:t>")
	const twice = `{"commands":[{"command":"text.set","params":{"slide":1,"id":2,"text":"Nový"}},{"command":"text.set","params":{"slide":1,"id":2,"text":"Novější"}}]}`
	for name, c := range map[string]struct {
		base         []byte
		tool, params string
	}{
		"where there was none": {empty, "text.set", `{"slide":1,"id":2,"text":"Nový"}`},
		"set twice":            {full, batch, twice},
	} {
		r := rigOf(t, c.base)
		if out := r.call(c.tool, c.params); out.Status != craftagent.StatusSaved {
			t.Fatalf("%s: %+v %+v", name, out, out.Refusal)
		}
		r = rigOf(t, c.base)
		r.engine.spoil = func(command bool, b []byte) []byte {
			if !command {
				return b
			}
			return replaced(t, b, "ppt/slides/slide1.xml", "jiný text", "")
		}
		if out := r.call(c.tool, c.params); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "Slide 1 would lose 1 text") {
			t.Errorf("%s: %+v %+v", name, out, out.Refusal)
		}
	}
}

// What the inventory cannot tell apart is still a change: two texts that change places.
func TestTextsThatChangePlacesAreSaved(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	r.saved(batch, `{"commands":[{"command":"text.set","params":{"slide":2,"id":2,"text":"Při promítání se přeskočí."}},{"command":"text.set","params":{"slide":2,"id":3,"text":"Tenhle snímek je skrytý"}}]}`)
}

// Points that appear one by one have an effect each, so fewer points have fewer, and the agent is told. The
// last one gone, or one of an object the edit did not name, is a loss.
func TestFewerAnimatedPointsAreNoLoss(t *testing.T) {
	raw := testFile(t, "testdata/notes.pptx")
	const effect = `<p:cTn id="5" presetID="1" presetClass="entr"`
	more := func(object string) string {
		return `<p:cTn id="95" presetID="1" presetClass="entr"><p:tgtEl><p:spTgt spid="` + object + `"/></p:tgtEl></p:cTn>`
	}
	// Object 3 has one effect and four more, object 2 two of its own.
	base := replaced(t, raw, "ppt/slides/slide3.xml", effect, strings.Repeat(more("3"), 4)+strings.Repeat(more("2"), 2)+effect)
	drop := func(object string, n int) func([]byte) []byte {
		return func(b []byte) []byte {
			return replaced(t, b, "ppt/slides/slide3.xml", strings.Repeat(more(object), n), "")
		}
	}
	for _, c := range []struct {
		name, slide, object string
		drop                func([]byte) []byte
		warns               string // "" for a refusal
	}{
		{"fewer of the edited object", "3", "3", drop("3", 4), "4 animations gone"},
		{"fewer of another object", "3", "3", drop("2", 1), ""},
		{"another slide", "1", "2", drop("3", 1), ""},
		{"none left", "3", "2", drop("2", 2), ""},
	} {
		r := rigOf(t, base)
		r.engine.spoil = func(command bool, b []byte) []byte {
			if !command {
				return b
			}
			return c.drop(b)
		}
		out := r.call("text.set", `{"slide":`+c.slide+`,"id":`+c.object+`,"text":"Kratší"}`)
		if (out.Status == craftagent.StatusSaved) != (c.warns != "") || !strings.Contains(strings.Join(out.Warnings, " "), c.warns) {
			t.Errorf("%s: %+v %+v", c.name, out, out.Refusal)
		}
	}
}

func TestReplacedNotesSayThatTheirLinkIsGone(t *testing.T) {
	const notes = "ppt/notesSlides/notesSlide1.xml"
	base := replaced(t, testFile(t, "testdata/notes.pptx"), "ppt/notesSlides/_rels/notesSlide1.xml.rels", "</Relationships>", `<Relationship Id="rIdWeb" Type="`+office+`hyperlink" Target="https://example.com/" TargetMode="External"/></Relationships>`)
	base = replaced(t, base, notes, "</p:spTree>", `<a:hlinkClick r:id="rIdWeb"/></p:spTree>`)
	r := rigOf(t, base)
	r.engine.spoil = func(command bool, b []byte) []byte {
		if !command {
			return b
		}
		return replaced(t, b, notes, `<a:hlinkClick r:id="rIdWeb"/>`, "")
	}
	if out := r.call("slide.notes", `{"slide":1,"text":"Nové"}`); out.Status != craftagent.StatusSaved || !strings.Contains(strings.Join(out.Warnings, " "), "1 link in speaker notes") {
		t.Errorf("%+v %+v", out, out.Refusal)
	}
}

// Any save ends a signature: nothing is changed or copied, and the outline says so before.
func TestASignedPresentationIsLeftAlone(t *testing.T) {
	r := rigOf(t, signed(t, testFile(t, "testdata/notes.pptx")))
	made := &copies{}
	r.service.Copies = made
	for _, name := range []string{"", "Kopie"} {
		out := r.service.Call(t.Context(), r.adapter, r.binding, craftagent.Call{Tool: "slide.delete", Params: json.RawMessage(`{"slide":3}`), BaseVersion: 1, RequestID: "r" + name, CopyAs: name})
		if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonNotSavable || !strings.Contains(out.Refusal.Message, "digitally signed") || made.content != nil || len(r.engine.scripts) != 0 {
			t.Errorf("copy %q: %+v %+v", name, out, out.Refusal)
		}
	}
}

func TestDeletingALinkedSlideSaysWhichLinkIsDead(t *testing.T) {
	base := replaced(t, testFile(t, "testdata/notes.pptx"), "ppt/slides/_rels/slide1.xml.rels", "</Relationships>", `<Relationship Id="rIdTo" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slide2.xml"/></Relationships>`)
	base = replaced(t, base, "ppt/slides/slide1.xml", "</p:spTree>", `<p:sp><p:nvSpPr><p:cNvPr id="9" name="Go"><a:hlinkClick r:id="rIdTo" action="ppaction://hlinksldjump"/></p:cNvPr><p:cNvSpPr/><p:nvPr/></p:nvSpPr><p:spPr/></p:sp></p:spTree>`)
	drop := func(command bool, b []byte) []byte {
		if !command {
			return b
		}
		return cut(t, b, "ppt/slides/slide1.xml", "<a:hlinkClick", "/>")
	}
	r := rigOf(t, base)
	r.engine.spoil = drop
	if out := r.call("slide.delete", `{"slide":2}`); out.Status != craftagent.StatusSaved || !strings.Contains(strings.Join(out.Warnings, " "), "Slide 1 has a link to a slide you deleted") {
		t.Errorf("%+v %+v", out, out.Refusal)
	}
	r = rigOf(t, base)
	r.engine.spoil = drop
	if out := r.call("slide.delete", `{"slide":3}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonLostFidelity {
		t.Errorf("a link that still had a slide: %+v", out)
	}
}

// Without a slide the numbers of the rest would mean other slides, so no copy is made either.
func TestASlideTheEngineCannotReadStopsEveryChange(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	r.engine.spoil = func(command bool, b []byte) []byte {
		if command {
			return b
		}
		return cut(t, b, "ppt/presentation.xml", `<p:sldId id="257"`, "/>")
	}
	made := &copies{}
	r.service.Copies = made
	for _, name := range []string{"", "Kopie"} {
		out := r.service.Call(t.Context(), r.adapter, r.binding, craftagent.Call{Tool: "slide.delete", Params: json.RawMessage(`{"slide":3}`), BaseVersion: 1, RequestID: "r" + name, CopyAs: name})
		if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonNotSavable || !strings.Contains(out.Refusal.Message, "every slide") || made.content != nil {
			t.Errorf("copy %q: %+v %+v", name, out, out.Refusal)
		}
	}
}

func TestControlCharactersAreRefused(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	if out := r.call("text.set", `{"slide":1,"id":2,"text":"a\u0001b"}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonInvalid || !strings.Contains(fmt.Sprint(out.Refusal.Detail), "control character") || len(r.engine.scripts) != 0 {
		t.Errorf("%+v %+v", out, out.Refusal)
	}
}

// The outline says what no save would keep, before anything is changed.
func TestTheOutlineSaysWhatASaveWouldNotKeep(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	if out := r.call("document.inspect", `{}`); strings.Contains(string(out.Result), "not_kept") {
		t.Errorf("nothing is lost: %s", out.Result)
	}
	r.engine.spoil = func(_ bool, b []byte) []byte { return cut(t, b, "ppt/slides/slide3.xml", "<p:timing>", "</p:timing>") }
	if out := r.call("document.inspect", `{}`); out.Status != craftagent.StatusRead || !strings.Contains(string(out.Result), "Slide 3") || !strings.Contains(string(out.Result), "would lose 1 animation") {
		t.Errorf("%+v %s", out, out.Result)
	}
	r.engine.spoil = func(bool, []byte) []byte { return []byte("no presentation") }
	if out := r.call("document.inspect", `{}`); out.Status != craftagent.StatusRead || !strings.Contains(string(out.Result), "not_kept_unknown") || !strings.Contains(string(out.Result), `"slide":1`) {
		t.Errorf("%+v %s", out, out.Result)
	}
}

// A check that ran out of time is no verdict about the presentation.
func TestAnOutlineThatRanOutOfTimeIsBusy(t *testing.T) {
	r := newRig(t, "testdata/notes.pptx")
	for range cap(inspecting) {
		inspecting <- struct{}{}
	}
	defer func() {
		for range cap(inspecting) {
			<-inspecting
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	out := r.service.Call(ctx, r.adapter, r.binding, craftagent.Call{Tool: "document.inspect", Params: json.RawMessage(`{}`)})
	if out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonBusy {
		t.Errorf("%+v %+v %s", out, out.Refusal, out.Result)
	}
}

func TestADamagedOrTooLargePresentationSaysSo(t *testing.T) {
	r := rigOf(t, []byte("PK\x03\x04 nothing"))
	if out := r.call("slide.delete", `{"slide":1}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonNotSavable || !strings.Contains(out.Refusal.Message, "damaged") || len(r.engine.scripts) != 0 {
		t.Errorf("damaged: %+v %+v", out, out.Refusal)
	}
	big := replaced(t, testFile(t, "testdata/notes.pptx"), "ppt/slides/slide1.xml", "</p:spTree>", strings.Repeat(" ", maxPartXML)+"</p:spTree>")
	r = rigOf(t, big)
	if out := r.call("slide.delete", `{"slide":1}`); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonTooLarge || !strings.Contains(out.Refusal.Message, "too large for agents") || out.Refusal.Retry != craftagent.RetryNever {
		t.Errorf("too large: %+v %+v", out, out.Refusal)
	}
}

// A person's open editor and their saved work come first; undo is a new version of what was before.
func TestThePersonComesFirst(t *testing.T) {
	raw := testFile(t, "testdata/notes.pptx")
	r := rigOf(t, raw)
	leases := r.service.Leases.(*craftagenttest.Leases)
	const title = `{"slide":1,"id":2,"text":"Nový nadpis"}`
	head := func() int64 {
		n, _, err := r.store.Head(t.Context(), r.binding)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	leases.HumanHolds = true
	if out := r.call("text.set", title); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonHolderHuman || head() != 1 {
		t.Errorf("unsaved work: %+v %+v", out, out.Refusal)
	}
	leases.HumanHolds = false
	theirs := replaced(t, raw, "ppt/slides/slide1.xml", "Co říct na začátku", "Práce člověka")
	leases.OnAcquire = func() { leases.OnAcquire = nil; r.store.HumanSave(theirs) }
	if out := r.call("text.set", title); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonVersionMoved || head() != 2 {
		t.Errorf("saved while handing over: %+v %+v", out, out.Refusal)
	}
	r.binding.Write = false
	if out := r.call("text.set", title); out.Refusal == nil || out.Refusal.Reason != craftagent.ReasonConsent || head() != 2 {
		t.Errorf("without the right: %+v %+v", out, out.Refusal)
	}
	r.binding.Write = true
	out, _ := r.saved("text.set", title)
	if undo := r.service.Undo(t.Context(), r.adapter, r.binding, out.Version, "undo"); undo.Status != craftagent.StatusSaved || !bytes.Equal(r.store.Versions[undo.Version-1], theirs) {
		t.Errorf("undo: %+v %+v", undo, undo.Refusal)
	}
	if leases.Held != 0 {
		t.Errorf("%d leases left", leases.Held)
	}
}

var _ craftengine.Engine = (*standIn)(nil)
