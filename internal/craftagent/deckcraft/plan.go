package deckcraft

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// batch is the tool Crewship puts together from single commands; the engine has none.
const batch = "command.batch"

// maxSteps bounds one command.batch.
const maxSteps = 100

// params are everything a tool may be given. An unknown key is refused. Source is read by the host with the
// run's rights and never reaches the engine: documents and files are read and written only by Crewship.
type params struct {
	Slide  *int    `json:"slide,omitempty"` // from 1, as people count
	At     *int    `json:"at,omitempty"`
	To     *int    `json:"to,omitempty"`
	Hidden *bool   `json:"hidden,omitempty"`
	ID     *int64  `json:"id,omitempty"`
	Row    *int    `json:"row,omitempty"` // from 1
	Column *int    `json:"column,omitempty"`
	Text   *string `json:"text,omitempty"`
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
	Layout *string `json:"layout,omitempty"`
	Source *string `json:"source,omitempty"`
	Alt    *string `json:"alt,omitempty"`
	// Rect is left, top, width and height in points.
	Rect   []float64         `json:"rect,omitempty"`
	Theme  *string           `json:"theme,omitempty"`
	Colors map[string]string `json:"colors,omitempty"`
}

// takes are the parameters of each tool: the needed ones, then the optional.
var takes = map[string][2][]string{
	"document.inspect": {},
	"slide.inspect":    {{"slide"}, nil},
	"text.set":         {{"slide", "id", "text"}, {"row", "column"}},
	"slide.notes":      {{"slide", "text"}, nil},
	"slide.new":        {nil, {"layout", "at", "title", "body"}},
	"slide.duplicate":  {{"slide"}, nil},
	"slide.hide":       {{"slide", "hidden"}, nil},
	"slide.move":       {{"slide", "to"}, nil},
	"slide.delete":     {{"slide"}, nil},
	"insert.picture":   {{"slide", "source", "alt"}, {"rect"}},
	setTheme:           {nil, {"theme", "colors"}},
}

// step is one call of the agent's, checked.
type step struct {
	tool string
	params
	insert *slidesParams // of insertSlides
}

func decode(tool string, raw json.RawMessage) (step, error) {
	want, ok := takes[tool]
	if !ok {
		return step{}, invalid("%q is not a tool for presentations", tool)
	}
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	var given map[string]json.RawMessage
	if json.Unmarshal(raw, &given) != nil || given == nil {
		return step{}, invalid("%s: params must be a JSON object", tool)
	}
	for k := range given {
		if !slices.Contains(want[0], k) && !slices.Contains(want[1], k) {
			return step{}, invalid("%s does not take %q", tool, clip(k, 40))
		}
	}
	for _, k := range want[0] {
		if v, ok := given[k]; !ok || string(v) == "null" {
			return step{}, invalid("%s needs `%s`", tool, k)
		}
	}
	s := step{tool: tool}
	if err := json.Unmarshal(raw, &s.params); err != nil {
		return step{}, invalid("%s: slide, at, to, id, row and column are whole numbers, hidden is true or false, rect is four numbers, the rest is text", tool)
	}
	if (s.Row == nil) != (s.Column == nil) {
		return step{}, invalid("%s needs `row` and `column` together: they name one cell of a table", tool)
	}
	if s.Row != nil && (*s.Row < 1 || *s.Column < 1) {
		return step{}, invalid("rows and columns count from 1")
	}
	if s.ID != nil && *s.ID < 0 {
		return step{}, invalid("`id` is an object's id from slide.inspect")
	}
	if s.Rect != nil && (len(s.Rect) != 4 || s.Rect[2] <= 0 || s.Rect[3] <= 0) {
		return step{}, invalid("`rect` is [left, top, width, height] in points")
	}
	for name, v := range map[string]*string{"text": s.Text, "title": s.Title, "body": s.Body, "alt": s.Alt} {
		if v != nil && strings.ContainsFunc(*v, unprintable) {
			return step{}, invalid("%s: `%s` has a control character a presentation cannot hold; only line breaks and tabs are allowed", tool, name)
		}
	}
	if s.Alt != nil && strings.TrimSpace(*s.Alt) == "" {
		return step{}, invalid("`alt` says what the picture shows, for people who can't see it")
	}
	if tool == setTheme && s.Theme == nil && len(s.Colors) == 0 {
		return step{}, invalid("%s needs `theme`, `colors` or both", tool)
	}
	if err := checkLook(s.Theme, s.Colors); err != nil {
		return step{}, err
	}
	return s, nil
}

// unprintable reports a character XML has no way to write.
func unprintable(r rune) bool {
	return r < ' ' && r != '\n' && r != '\r' && r != '\t' || r == 0xFFFE || r == 0xFFFF
}

// stepsOf are the steps of one write call.
func stepsOf(tool string, raw json.RawMessage) ([]step, error) {
	if tool == insertSlides {
		in, err := decodeSlides(raw)
		return []step{{tool: tool, insert: in}}, err
	}
	if tool != batch {
		s, err := decode(tool, raw)
		return []step{s}, err
	}
	var b struct {
		Commands []struct {
			Command string          `json:"command"`
			Params  json.RawMessage `json:"params"`
		} `json:"commands"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&b) != nil {
		return nil, invalid("%s takes only `commands`: a list of {command, params}", batch)
	}
	if len(b.Commands) == 0 || len(b.Commands) > maxSteps {
		return nil, invalid("%s needs 1 to %d commands", batch, maxSteps)
	}
	writes := craftagent.MustPolicy(App).Allowed(craftagent.AccessWrite)
	steps := make([]step, 0, len(b.Commands))
	for i, c := range b.Commands {
		if c.Command == insertSlides {
			return nil, invalid("command %d: call %s on its own; it already is one version", i+1, insertSlides)
		}
		if c.Command == batch || !slices.Contains(writes, c.Command) {
			return nil, invalid("command %d: %q is not a tool that changes a presentation", i+1, clip(c.Command, 40))
		}
		s, err := decode(c.Command, c.Params)
		if err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}
	return steps, nil
}

// planned is one slide as it should be after the steps.
type planned struct {
	from   int       // the slide of the base, from 0; -1 for a new one
	texts  []textSet // the objects and cells whose text was set
	notes  *string   // set by slide.notes
	hidden *bool     // set by slide.hide
	added  int       // pictures put on it
	// title and body of a new slide. Its layout may have no place for them, and the engine then drops them
	// without a word.
	title, body *string
	table       table
	chart       *chart
	alt         string
}

// textSet is the last text set on one object or table cell.
type textSet struct {
	id          int64
	row, column int
	text        string
	// empty: there was no text before, so none may go missing for it. Known once the engine answered.
	empty *bool
}

func (p *planned) setText(s step) *bool {
	t := textSet{id: *s.ID, text: *s.Text, empty: new(bool)}
	if s.Row != nil {
		t.row, t.column = *s.Row, *s.Column
	}
	p.title, p.body = nil, nil // the text may have replaced either
	// A copied slide shares the list it was copied with.
	p.texts = slices.Clone(p.texts)
	for i, was := range p.texts {
		if was.id == t.id && was.row == t.row && was.column == t.column {
			p.texts[i].text = t.text
			return nil // what is there now is the text of the step before
		}
	}
	p.texts = append(p.texts, t)
	return t.empty
}

// command is one line for the engine. asks marks one that only reads, for step.
type command struct {
	id     string
	params map[string]any
	step   int
	asks   bool
	slide  int    // the new slide it is for, from 1; 0 for none
	empty  *bool  // takes from the answer whether the text to be replaced is empty
	source string // the run's file that becomes params.path
}

// plan is what the steps do to a presentation of so many slides: the engine's commands, and what the result
// must be. The engine skips a slide that is not there, so every number is checked here first.
type plan struct {
	slides   []planned
	commands []command
	changes  []craftagent.Change
	warnings []string
	// What the whole presentation should look like afterwards.
	theme  *string
	colors map[string]string
	// The slides of insertSlides, from place first on.
	first    int
	inserted []newSlide
	tooLong  []tooLong
}

func planOf(steps []step, was *inventory, untouched bool) (*plan, error) {
	p := &plan{}
	for i := range was.slides {
		p.slides = append(p.slides, planned{from: i})
	}
	for n, s := range steps {
		i := 0
		if s.Slide != nil {
			if i = *s.Slide - 1; i < 0 || i >= len(p.slides) {
				return nil, invalid("%s: there is no slide %d; the presentation has %d at that point", s.tool, *s.Slide, len(p.slides))
			}
		}
		target := "slide:" + strconv.Itoa(i+1)
		run := func(id string, params map[string]any) {
			p.commands = append(p.commands, command{id: id, params: params, step: n})
		}
		switch s.tool {
		case "text.set":
			// Object ids resolve only on the slide the engine is on.
			run("slide.go", map[string]any{"index": i})
			p.commands = append(p.commands, command{id: "shape.inspect", params: map[string]any{"id": *s.ID}, step: n, asks: true, empty: p.slides[i].setText(s)})
			set := map[string]any{"id": *s.ID, "text": *s.Text}
			if s.Row != nil {
				set["cell"] = []int{*s.Row - 1, *s.Column - 1}
			}
			run(s.tool, set)
			target += "/object:" + strconv.FormatInt(*s.ID, 10)
		case "slide.notes":
			run(s.tool, map[string]any{"index": i, "text": *s.Text})
			p.slides[i].notes = s.Text
		case "slide.hide":
			run(s.tool, map[string]any{"index": i, "hidden": *s.Hidden})
			p.slides[i].hidden = s.Hidden
		case "slide.new":
			at := len(p.slides)
			if s.At != nil {
				if at = *s.At - 1; at < 0 || at > len(p.slides) {
					return nil, invalid("slide.new: `at` is 1 to %d at that point", len(p.slides)+1)
				}
			}
			set := map[string]any{"at": at}
			for k, v := range map[string]*string{"layout": s.Layout, "title": s.Title, "body": s.Body} {
				if v != nil {
					set[k] = *v
				}
			}
			run(s.tool, set)
			p.slides = slices.Insert(p.slides, at, planned{from: -1, title: s.Title, body: s.Body})
			target = "slide:" + strconv.Itoa(at+1)
		case "insert.picture":
			run("slide.go", map[string]any{"index": i})
			set := map[string]any{}
			if s.Rect != nil {
				set["rect"] = s.Rect
			}
			p.commands = append(p.commands, command{id: s.tool, params: set, step: n, source: *s.Source})
			run("shape.altText", map[string]any{"text": *s.Alt}) // the new picture is selected
			p.slides[i].added++
		case setTheme:
			p.look(was, s.Theme, s.Colors, n)
			if s.Theme != nil && !slices.Contains(ownFont, *s.Theme) {
				p.warnings = append(p.warnings, "The font of the theme "+*s.Theme+" is not available here; the text is shown in a similar one. Tell the person.")
			}
			target = "theme"
		case insertSlides:
			if err := p.insert(s.insert, was, untouched); err != nil {
				return nil, err
			}
			p.changes = append(p.changes, craftagent.Change{Kind: s.tool, Target: "slide:" + strconv.Itoa(p.first+1), Count: len(p.inserted)})
			continue
		case "slide.duplicate":
			run(s.tool, map[string]any{"index": i})
			p.slides = slices.Insert(p.slides, i+1, p.slides[i])
		case "slide.move":
			to := *s.To - 1
			if to < 0 || to >= len(p.slides) {
				return nil, invalid("slide.move: `to` is 1 to %d", len(p.slides))
			}
			run(s.tool, map[string]any{"from": i, "to": to})
			moved := p.slides[i]
			p.slides = slices.Insert(slices.Delete(p.slides, i, i+1), to, moved)
			target += ">" + strconv.Itoa(to+1)
		case "slide.delete":
			if len(p.slides) == 1 {
				return nil, invalid("slide.delete: a presentation keeps at least one slide")
			}
			run(s.tool, map[string]any{"index": i})
			p.slides = slices.Delete(p.slides, i, i+1)
			warning := fmt.Sprintf("Tell the person that you deleted slide %d.", i+1)
			if len(steps) > 1 {
				warning = fmt.Sprintf("Tell the person that you deleted slide %d, as numbered at step %d of the batch.", i+1, n+1)
			}
			p.warnings = append(p.warnings, warning)
		default:
			return nil, invalid("%q does not change a presentation", s.tool)
		}
		p.changes = append(p.changes, craftagent.Change{Kind: s.tool, Target: target, Count: 1})
	}
	return p, nil
}

// landed refuses a result that lacks a text the steps put in: the engine says nothing when it has no place
// for one.
func (p *plan) landed(result *inventory) error {
	if len(result.slides) != len(p.slides) {
		return nil // check says it
	}
	if err := p.looks(result); err != nil {
		return err
	}
	for i, want := range p.slides {
		is := result.slides[i]
		if err := want.holdsObjects(result, i); err != nil {
			return err
		}
		for _, t := range want.texts {
			if !holds(is, kindText, t.text) {
				return invalid("slide %d would not show the new text of object %d; nothing was saved. Read the slide again: the object may hold no text of its own (a table needs row and column)", i+1, t.id)
			}
		}
		if want.notes != nil && !holds(is, kindNotes, *want.notes) {
			return invalid("slide %d would not keep the new speaker notes; nothing was saved", i+1)
		}
		if want.title != nil && !holds(is, kindText, *want.title) {
			return invalid("the layout of the new slide %d has no place for a title; nothing was saved. Choose another layout from document.inspect, or leave the title out", i+1)
		}
		if want.body != nil && !holds(is, kindText, *want.body) {
			return invalid("the layout of the new slide %d has no place for a body; nothing was saved. Choose another layout from document.inspect, or leave the body out", i+1)
		}
	}
	return nil
}

// holds reports whether one of the texts says what text says. Spaces do not count: a tab at the start of a
// line becomes its level.
func holds(f facts, k kind, text string) bool {
	words := strings.Join(strings.Fields(text), " ")
	if words == "" {
		return true
	}
	for x := range f {
		if x.kind == k && strings.Join(strings.Fields(x.value), " ") == words {
			return true
		}
	}
	return false
}

// check compares the engine's result with the plan: every slide is where it should be and holds all it held,
// but for what the steps change on it.
func (p *plan) check(base, result *inventory) []craftagent.Loss {
	if len(result.slides) != len(p.slides) {
		return []craftagent.Loss{{Part: "The presentation", Reason: fmt.Sprintf("should have %s after the change, the save has %d", count(kindSlide, len(p.slides)), len(result.slides))}}
	}
	losses := missing("The presentation", base.whole, result.whole)
	kept := map[int]bool{}
	for _, s := range p.slides {
		kept[s.from] = true
	}
	for i, want := range p.slides {
		before := 0
		if want.from >= 0 {
			before = total(base.slides[want.from], kindPicture)
		}
		if want.added > 0 && total(result.slides[i], kindPicture) < before+want.added {
			losses = append(losses, craftagent.Loss{Part: "Slide " + strconv.Itoa(i+1), Reason: "would not show the new picture"})
		}
		if want.from < 0 {
			continue
		}
		was, is := base.slides[want.from], result.slides[i]
		part := "Slide " + strconv.Itoa(want.from+1)
		hidden := total(was, kindHidden) > 0
		if want.hidden != nil {
			hidden = *want.hidden
		}
		if hidden != (total(is, kindHidden) > 0) {
			losses = append(losses, craftagent.Loss{Part: part, Reason: "would not be hidden or shown as it should"})
		}
		replaced := 0
		for _, t := range want.texts {
			if !*t.empty {
				replaced++
			}
		}
		for _, l := range missingBy(was, is) {
			// A text that was set replaces one; notes that were set replace the notes.
			switch {
			case l.kind == kindHidden, (l.kind == kindNotes || l.kind == kindNotesLink) && want.notes != nil:
				continue
			case l.kind == kindAnimation:
				if l.count -= fewerEffects(want, base.objects[want.from], was, is); l.count <= 0 {
					continue
				}
			case l.kind == kindLink:
				// A link to a slide the steps deleted has nowhere to go (deadLinks).
				for to, n := range base.links[want.from] {
					if !kept[to] {
						l.count -= n
					}
				}
				if l.count <= 0 {
					continue
				}
			case l.kind == kindText:
				if l.count -= replaced; l.count <= 0 {
					continue
				}
			}
			losses = append(losses, craftagent.Loss{Part: part, Reason: "would lose " + count(l.kind, l.count)})
		}
		for _, l := range missingBy(is, was) {
			if l.kind == kindText && l.count > len(want.texts) || l.kind == kindNotes && want.notes == nil {
				losses = append(losses, craftagent.Loss{Part: part, Reason: "would change in a place the edit did not name"})
				break
			}
		}
	}
	return bounded(losses)
}

// fewerEffects is how many effects of the objects whose text was set are gone while one of each is left.
// Points that appear one by one have an effect each: fewer points, fewer effects (sideEffects). An effect
// that is gone altogether, or one of another object, is a loss.
func fewerEffects(want planned, objects map[int64]int, was, is facts) int {
	fewer := 0
	for x, n := range was {
		if x.kind != kindAnimation || is[x] == 0 || is[x] >= n {
			continue
		}
		_, target, _ := strings.Cut(x.value, "@")
		if slices.ContainsFunc(want.texts, func(t textSet) bool {
			place, ok := objects[t.id]
			return ok && strconv.Itoa(place) == target
		}) {
			fewer += n - is[x]
		}
	}
	return fewer
}

// sideEffects says what a change took along that it could not keep: effects of points that are gone and links
// in replaced notes.
func (p *plan) sideEffects(base, result *inventory) []string {
	var out []string
	for i, want := range p.slides {
		if want.from < 0 || i >= len(result.slides) {
			continue
		}
		was, is := base.slides[want.from], result.slides[i]
		if n := fewerEffects(want, base.objects[want.from], was, is); n != 0 {
			out = append(out, fmt.Sprintf("On slide %d the new text has fewer animated points: %s gone. Tell the person.", i+1, count(kindAnimation, n)))
		}
		if n := total(was, kindNotesLink) - total(is, kindNotesLink); want.notes != nil && n > 0 {
			out = append(out, fmt.Sprintf("The speaker notes you replaced on slide %d had %s; the new notes do not. Tell the person.", i+1, count(kindNotesLink, n)))
		}
	}
	return out
}

// deadLinks says which slides linked to one the steps deleted.
func (p *plan) deadLinks(base *inventory) []string {
	kept := map[int]bool{}
	for _, s := range p.slides {
		kept[s.from] = true
	}
	var out []string
	for i, s := range p.slides {
		if s.from < 0 {
			continue
		}
		for to := range base.links[s.from] {
			if !kept[to] {
				out = append(out, fmt.Sprintf("Slide %d has a link to a slide you deleted; the link no longer works. Tell the person.", i+1))
				break
			}
		}
	}
	return out
}

func total(f facts, k kind) int {
	n := 0
	for x, c := range f {
		if x.kind == k {
			n += c
		}
	}
	return n
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// invalid refuses the agent's params and says why, so the agent can fix the call.
func invalid(format string, args ...any) error {
	return craftagent.Refuse(craftagent.ReasonInvalid, map[string]string{"error": fmt.Sprintf(format, args...)})
}
