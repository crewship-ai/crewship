package deckcraft

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	"io"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// insertSlides writes whole slides in one call, as one version with one undo. The engine has no such command:
// it makes the slides, says where their layouts have room, and gets the rest in a second run.
const insertSlides = "slides.insert"

// setTheme is the engine's own command, with single colours of the theme beside it.
const setTheme = "design.theme"

// insertNeeds are the engine's commands insertSlides is made of.
var insertNeeds = []string{setTheme, "design.colors", "slide.new", "slide.delete", "slide.notes", "slide.inspect", "slide.go", "edit.select", "edit.selectAll", "edit.delete", "format.autofit", "format.size", "insert.table", "insert.chart", "insert.picture", "shape.altText"}

// Limits of one call, checked before the engine starts.
const (
	maxNewSlides     = 50
	maxTitleRunes    = 300
	maxBodyRunes     = 4_000
	maxNotesRunes    = 10_000
	maxTableRows     = 20
	maxTableColumns  = 10
	maxCellRunes     = 500
	maxChartPoints   = 50 // categories of one chart
	maxChartSeries   = 10
	maxInsertedBytes = 200_000 // text of all slides together
)

// A subtitle is a few short lines; more, or a longer one, is a list.
const (
	maxSubtitleLines = 3
	maxSubtitleRunes = 90
)

// themes are the engine's own. Another name is refused here, with the list in the schema.
var themes = []string{"DeckCraft", "Harbor", "Ember", "Meadow", "Nocturne", "Paper", "Coral Reef", "Slate"}

var (
	themeColors = []string{"dk1", "lt1", "dk2", "lt2", "accent1", "accent2", "accent3", "accent4", "accent5", "accent6", "hlink", "folHlink"}
	hexColor    = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
	chartTypes  = []string{"column", "stackedColumn", "bar", "stackedBar", "line", "area", "pie", "doughnut"}
)

// The look of a new presentation: change defaultTheme to give it another one. Colours the person gave
// are meant for a light page.
const (
	defaultTheme      = "Nocturne"
	defaultLightTheme = "DeckCraft"
)

// ownFont are the themes whose font the engine and the browser editor carry. In any other the text is shown in
// a substitute, and design.theme says so.
var ownFont = []string{"Nocturne", "DeckCraft"}

type (
	table [][]string
	// theme is what a presentation's master looks like: the theme's name and its colours, RRGGBB.
	theme struct {
		name   string
		colors map[string]string
	}
	chart struct {
		Type       string   `json:"type"`
		Title      string   `json:"title"`
		Categories []string `json:"categories"`
		Series     []series `json:"series"`
	}
	series struct {
		Name   string    `json:"name"`
		Values []float64 `json:"values"`
	}
	picture struct {
		Source string `json:"source"`
		Alt    string `json:"alt"`
	}
	newSlide struct {
		Title   string   `json:"title"`
		Body    string   `json:"body"`
		Notes   string   `json:"notes"`
		Layout  string   `json:"layout"`
		Table   table    `json:"table"`
		Chart   *chart   `json:"chart"`
		Picture *picture `json:"picture"`
	}
	slidesParams struct {
		At *int `json:"at"`
		// Theme is not offered and not used: an agent fills it in unasked. insert says so.
		Theme  json.RawMessage   `json:"theme"`
		Colors map[string]string `json:"colors"`
		Slides []newSlide        `json:"slides"`
	}
	// tooLong is a text that does not fit its place even when it is made smaller.
	tooLong struct {
		Slide int    `json:"slide"`
		Part  string `json:"part"`
	}
)

func (s newSlide) object() string {
	switch {
	case s.Table != nil:
		return "table"
	case s.Chart != nil:
		return "chart"
	case s.Picture != nil:
		return "picture"
	}
	return ""
}

func colorProperties() map[string]any {
	out := map[string]any{}
	for _, c := range themeColors {
		out[c] = map[string]string{"type": "string"}
	}
	return out
}

func slidesSchema() json.RawMessage {
	text := func(max int, about string) map[string]any {
		return map[string]any{"type": "string", "maxLength": max, "description": about}
	}
	strings := func(max int) map[string]any {
		return map[string]any{"type": "array", "minItems": 1, "maxItems": max, "items": map[string]string{"type": "string"}}
	}
	object := func(needed []string, properties map[string]any) map[string]any {
		o := map[string]any{"type": "object", "additionalProperties": false, "properties": properties}
		if needed != nil {
			o["required"] = needed
		}
		return o
	}
	rows := map[string]any{"type": "array", "minItems": 1, "maxItems": maxTableRows, "items": strings(maxTableColumns), "description": "rows of cells, all as long as the first, which is the header"}
	raw, _ := json.Marshal(object([]string{"slides"}, map[string]any{
		"at":     describes["at"],
		"colors": map[string]any{"type": "object", "additionalProperties": false, "properties": colorProperties(), "description": "only colours the person gave, otherwise leave out: #RRGGBB; dk1 text, lt1 background, accent1 the main colour"},
		"slides": map[string]any{"type": "array", "minItems": 1, "maxItems": maxNewSlides, "items": object(nil, map[string]any{
			"title":  text(maxTitleRunes, "keep it to one line"),
			"body":   text(maxBodyRunes, "one point a line, about 6 short ones; a tab at its start makes it a sub-point"),
			"notes":  text(maxNotesRunes, "speaker notes"),
			"layout": map[string]string{"type": "string", "description": "layout name from document.inspect; chosen for you when left out"},
			"table":  rows,
			"chart": object([]string{"type", "categories", "series"}, map[string]any{
				"type": map[string]any{"enum": chartTypes}, "title": map[string]string{"type": "string"}, "categories": strings(maxChartPoints),
				"series": map[string]any{"type": "array", "minItems": 1, "maxItems": maxChartSeries, "items": object([]string{"name", "values"}, map[string]any{
					"name": map[string]string{"type": "string"}, "values": map[string]any{"type": "array", "items": map[string]string{"type": "number"}, "description": "one for each category"},
				})},
			}),
			"picture": object([]string{"source", "alt"}, map[string]any{"source": describes["source"], "alt": describes["alt"]}),
		}), "description": "each with a title, a body or both, and at most one of table, chart and picture"},
	}))
	return raw
}

func checkLook(name *string, colors map[string]string) error {
	if name != nil && !slices.Contains(themes, *name) {
		return invalid("`theme` is one of %s", strings.Join(themes, ", "))
	}
	for k, v := range colors {
		if !slices.Contains(themeColors, k) {
			return invalid("`colors` takes %s", strings.Join(themeColors, ", "))
		}
		if !hexColor.MatchString(v) {
			return invalid("the colour %s is #RRGGBB", k)
		}
	}
	return nil
}

func decodeSlides(raw json.RawMessage) (*slidesParams, error) {
	p := &slidesParams{}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(p); err != nil {
		return nil, invalid("%s: %s", insertSlides, clip(err.Error(), 200))
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, invalid("%s: params must be one JSON object", insertSlides)
	}
	if len(p.Slides) == 0 || len(p.Slides) > maxNewSlides {
		return nil, invalid("%s needs 1 to %d slides", insertSlides, maxNewSlides)
	}
	if err := checkLook(nil, p.Colors); err != nil {
		return nil, err
	}
	total := 0
	for i := range p.Slides {
		if err := p.Slides[i].check(&total); err != nil {
			return nil, invalid("slide %d of the call: %v", i+1, err)
		}
	}
	if total > maxInsertedBytes {
		return nil, invalid("the slides hold more than %d bytes of text; send them in more than one call", maxInsertedBytes)
	}
	return p, nil
}

// check refuses what cannot become a slide, and adds its text to total.
func (s *newSlide) check(total *int) error {
	text := func(name, v string, max int) error {
		if !utf8.ValidString(v) || strings.ContainsFunc(v, unprintable) {
			return fmt.Errorf("%s has a control character a presentation cannot hold", name)
		}
		if n := utf8.RuneCountInString(v); n > max {
			return fmt.Errorf("%s has %d characters; at most %d", name, n, max)
		}
		*total += len(v)
		return nil
	}
	for _, t := range []struct {
		name string
		v    *string
		max  int
	}{{"title", &s.Title, maxTitleRunes}, {"body", &s.Body, maxBodyRunes}, {"notes", &s.Notes, maxNotesRunes}, {"layout", &s.Layout, maxTitleRunes}} {
		if err := text(t.name, *t.v, t.max); err != nil {
			return err
		}
		if strings.TrimSpace(*t.v) == "" {
			*t.v = ""
		}
	}
	objects := 0
	for _, has := range []bool{s.Table != nil, s.Chart != nil, s.Picture != nil} {
		if has {
			objects++
		}
	}
	if objects > 1 {
		return errors.New("give at most one of table, chart and picture; put the other on a slide of its own")
	}
	if s.Title == "" && s.Body == "" && objects == 0 {
		return errors.New("it is empty; give a title, a body, a table, a chart or a picture")
	}
	if s.Table != nil {
		if len(s.Table) == 0 || len(s.Table) > maxTableRows || len(s.Table[0]) == 0 || len(s.Table[0]) > maxTableColumns {
			return fmt.Errorf("a table has 1 to %d rows and 1 to %d columns; split a longer one between slides", maxTableRows, maxTableColumns)
		}
		for r, row := range s.Table {
			if len(row) != len(s.Table[0]) {
				return fmt.Errorf("table row %d has %d cells, the first has %d", r+1, len(row), len(s.Table[0]))
			}
			for _, cell := range row {
				if err := text(fmt.Sprintf("a cell in table row %d", r+1), cell, maxCellRunes); err != nil {
					return err
				}
			}
		}
	}
	if c := s.Chart; c != nil {
		if !slices.Contains(chartTypes, c.Type) {
			return fmt.Errorf("a chart's type is one of %s", strings.Join(chartTypes, ", "))
		}
		if len(c.Categories) == 0 || len(c.Categories) > maxChartPoints || len(c.Series) == 0 || len(c.Series) > maxChartSeries {
			return fmt.Errorf("a chart has 1 to %d categories and 1 to %d series", maxChartPoints, maxChartSeries)
		}
		if (c.Type == "pie" || c.Type == "doughnut") && len(c.Series) != 1 {
			return fmt.Errorf("a %s chart shows one series", c.Type)
		}
		names := append([]string{c.Title}, c.Categories...)
		for _, one := range c.Series {
			if len(one.Values) != len(c.Categories) {
				return fmt.Errorf("the chart's series %q has %d values for %d categories", clip(one.Name, 40), len(one.Values), len(c.Categories))
			}
			names = append(names, one.Name)
		}
		for i, name := range names {
			if err := text("a name in the chart", name, maxTitleRunes); err != nil {
				return err
			}
			if i > 0 && strings.TrimSpace(name) == "" {
				return errors.New("a chart's categories and series need names")
			}
		}
	}
	if s.Picture != nil {
		if s.Picture.Source == "" || strings.TrimSpace(s.Picture.Alt) == "" {
			return errors.New("a picture needs source and alt, which says what it shows")
		}
		return text("alt", s.Picture.Alt, maxNotesRunes)
	}
	return nil
}

// look adds the commands that change the theme of every master the slides use.
func (p *plan) look(was *inventory, name *string, colors map[string]string, step int) {
	if name == nil && len(colors) == 0 {
		return
	}
	if name != nil {
		p.theme, p.colors = name, nil
	}
	p.colors = maps.Clone(p.colors)
	if p.colors == nil {
		p.colors = map[string]string{}
	}
	maps.Copy(p.colors, colors)
	seen := map[string]bool{}
	for i, s := range p.slides {
		master := ""
		if s.from >= 0 {
			master = was.masters[s.from]
		} else if i > 0 || len(seen) != 0 {
			continue // it took the master of another slide
		}
		if seen[master] {
			continue
		}
		seen[master] = true
		add := func(id string, params map[string]any) {
			p.commands = append(p.commands, command{id: id, params: params, step: step})
		}
		add("slide.go", map[string]any{"index": i})
		if name != nil {
			add(setTheme, map[string]any{"name": *name})
		}
		if len(colors) != 0 {
			add("design.colors", map[string]any{"colors": colors})
		}
	}
}

// looks refuses a result that does not look as the steps say.
func (p *plan) looks(result *inventory) error {
	if p.theme == nil && len(p.colors) == 0 {
		return nil
	}
	for i, master := range result.masters {
		is := result.themes[master]
		if p.theme != nil && is.name != *p.theme {
			return invalid("slide %d would not have the theme %s; nothing was saved", i+1, *p.theme)
		}
		for k, v := range p.colors {
			if !strings.EqualFold(is.colors[k], v[1:]) {
				return invalid("slide %d would not have the new colour %s; nothing was saved", i+1, k)
			}
		}
	}
	return nil
}

// theme reads the name and the colours of a theme part.
func (p *pptx) theme(name string) (theme, error) {
	t := theme{colors: map[string]string{}}
	slot, in := "", false
	err := p.each(name, func(tok xml.Token, depth int) error {
		switch el := tok.(type) {
		case xml.StartElement:
			switch local := el.Name.Local; {
			case depth == 1:
				t.name = attr(el, "name")
			case local == "clrScheme":
				in = true
			case in && slices.Contains(themeColors, local):
				slot = local
			case in && slot != "" && local == "srgbClr":
				t.colors[slot] = attr(el, "val")
			case in && slot != "" && local == "sysClr":
				t.colors[slot] = attr(el, "lastClr")
			}
		case xml.EndElement:
			switch el.Name.Local {
			case "clrScheme":
				in = false
			case slot:
				slot = ""
			}
		}
		return nil
	})
	return t, err
}

// blank: one slide with nothing on it but empty places, as a new presentation is.
func (inv *inventory) blank() bool {
	if len(inv.slides) != 1 {
		return false
	}
	for f := range inv.slides[0] {
		if f.kind != kindLayout && (f.kind != kindObject || f.value != "sp") {
			return false
		}
	}
	return true
}

// insert plans the slides with their texts. What needs the room of a layout comes with arrange.
func (p *plan) insert(in *slidesParams, was *inventory, untouched bool) error {
	replace := untouched && was.blank() && (in.At == nil || *in.At == 1)
	at := len(p.slides)
	if replace {
		at = 0
	} else if in.At != nil {
		if at = *in.At - 1; at < 0 || at > len(p.slides) {
			return invalid("%s: `at` is 1 to %d", insertSlides, len(p.slides)+1)
		}
	}
	var look *string
	if replace {
		name := defaultTheme
		if len(in.Colors) != 0 {
			name = defaultLightTheme
		}
		look = &name
	}
	p.look(was, look, in.Colors, 0)
	if len(in.Theme) != 0 {
		has := "keeps its theme"
		if look != nil {
			has = "has the theme " + *look
		}
		p.warnings = append(p.warnings, "`theme` was not used, the presentation "+has+". Only if the person asked for a look, change it with "+setTheme+".")
	}
	p.first, p.inserted = at, in.Slides
	add := func(slide int, id string, params map[string]any) {
		p.commands = append(p.commands, command{id: id, params: params, slide: slide})
	}
	// New slides take the master of the slide the engine is on.
	add(0, "slide.go", map[string]any{"index": max(at-1, 0)})
	planned := make([]planned, len(in.Slides))
	for i, s := range in.Slides {
		set := map[string]any{"at": at + i, "layout": s.layout(replace && i == 0, replace && i == len(in.Slides)-1)}
		planned[i].from = -1
		if s.Title != "" {
			set["title"], planned[i].title = s.Title, &s.Title
		}
		if s.Body != "" {
			set["body"], planned[i].body = s.Body, &s.Body
		}
		planned[i].table, planned[i].chart = s.Table, s.Chart
		if s.Picture != nil {
			planned[i].added, planned[i].alt = 1, s.Picture.Alt
		}
		add(i+1, "slide.new", set)
	}
	p.slides = slices.Insert(p.slides, at, planned...)
	if replace {
		add(0, "slide.delete", map[string]any{"index": len(in.Slides)})
		p.slides = p.slides[:len(in.Slides)]
	}
	for i, s := range in.Slides {
		if s.Notes != "" {
			add(i+1, "slide.notes", map[string]any{"index": at + i, "text": s.Notes})
			p.slides[at+i].notes = &s.Notes
		}
	}
	return nil
}

// layout is the engine's name of a layout that has room for what the slide holds.
// opening and closing are the ends of a presentation the agent writes whole.
func (s newSlide) layout(opening, closing bool) string {
	lines := s.shortLines()
	switch {
	case s.Layout != "":
		return s.Layout
	case s.object() != "" && s.Body != "":
		return "twoContent"
	case s.object() != "":
		return "titleOnly"
	case opening && lines <= maxSubtitleLines:
		return "title"
	case s.Body == "" || closing && lines <= 1:
		return "sectionHeader"
	}
	return "titleAndContent"
}

// shortLines counts the lines of the body, or says more than a subtitle has when one is long or
// indented: that is a list.
func (s newSlide) shortLines() int {
	if strings.TrimSpace(s.Body) == "" {
		return 0
	}
	lines := strings.Split(strings.TrimRight(s.Body, "\n"), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "\t") || utf8.RuneCountInString(line) > maxSubtitleRunes {
			return maxSubtitleLines + 1
		}
	}
	return len(lines)
}

// sources are the commands with a picture to read: the planned ones and those of new slides.
func (p *plan) sources() []command {
	if len(p.inserted) == 0 {
		return p.commands
	}
	out := make([]command, len(p.inserted))
	for i, s := range p.inserted {
		if s.Picture != nil {
			out[i].source = s.Picture.Source
		}
	}
	return out
}

// spot is an object of a slide as slide.inspect gives it.
type spot struct {
	ID          int64      `json:"id"`
	Box         [4]float64 `json:"box"`
	Placeholder string     `json:"placeholder"`
	Text        string     `json:"text"`
}

func spots(raw json.RawMessage) ([]spot, error) {
	var v struct {
		Shapes []spot `json:"shapes"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return nil, craftagent.Refusef(craftagent.ReasonEngine, "unreadable engine output")
	}
	return v.Shapes, nil
}

const (
	fits      = 1.02 // of its place; less than a line over is none
	shrinks   = 1.5  // up to here a smaller size makes the text fit and it still reads well
	pointsEMU = 12700
)

// arrange runs the planned commands without saving, to learn which places the new slides have and how high
// their texts are, and then plans the rest: tables, charts and pictures, and smaller texts. Ids are given in
// the order of the commands, so the second run, which begins the same, gives the same ones. pictures come by
// the place of their slide and return by the place of their command.
func (a *Adapter) arrange(ctx context.Context, doc craftagent.Document, base []byte, p *plan, was *inventory, pictures map[int][]byte) (map[int][]byte, error) {
	trial := slices.Clone(p.commands)
	before, after := make([]int, len(p.inserted)), make([]int, len(p.inserted))
	for i, s := range p.inserted {
		at := map[string]any{"index": p.first + i}
		ask := func(id string, params map[string]any) int {
			trial = append(trial, command{id: id, params: params, slide: i + 1})
			return len(trial) - 1
		}
		before[i] = ask("slide.inspect", at)
		if s.Title != "" || s.Body != "" {
			// A box that grows with its text says how high the text is.
			ask("slide.go", at)
			ask("edit.selectAll", map[string]any{})
			ask("format.autofit", map[string]any{"mode": "resize"})
			after[i] = ask("slide.inspect", at)
		}
	}
	results, _, err := a.script(ctx, doc, base, trial, nil, false)
	if r := craftagent.AsRefusal(err); r != nil && r.Reason == craftagent.ReasonInvalid {
		if d, ok := r.Detail.(map[string]any); ok && d["command"] == "format.autofit" {
			return nil, invalid("slide %v of the call: its layout has no place for text; choose another from document.inspect", d["new_slide"])
		}
	}
	if err != nil {
		return nil, err
	}
	size := was.size()
	put := map[int][]byte{}
	for i, s := range p.inserted {
		at, slide := map[string]any{"index": p.first + i}, p.first+i+1
		add := func(id string, params map[string]any) {
			p.commands = append(p.commands, command{id: id, params: params, slide: i + 1})
		}
		shapes, err := spots(results[before[i]])
		if err != nil {
			return nil, err
		}
		if after[i] != 0 {
			grown, err := spots(results[after[i]])
			if err != nil {
				return nil, err
			}
			var smaller []int64
			for _, x := range shapes {
				k := slices.IndexFunc(grown, func(g spot) bool { return g.ID == x.ID })
				if x.Text == "" || k < 0 || x.Box[3] <= 0 {
					continue
				}
				over := grown[k].Box[3] / x.Box[3]
				if over > fits {
					smaller = append(smaller, x.ID)
				}
				if over > shrinks {
					part := "body"
					if isTitle(x) {
						part = "title"
					}
					p.tooLong = append(p.tooLong, tooLong{slide, part})
				}
			}
			if len(smaller) != 0 {
				add("slide.go", at)
				add("edit.select", map[string]any{"ids": smaller})
				add("format.autofit", map[string]any{"mode": "shrink"})
			}
		}
		if s.object() == "" {
			continue
		}
		box, taken, ok := room(shapes, size)
		if !ok {
			return nil, invalid("slide %d of the call: its layout has no free place for the %s beside the text; leave `layout` out, or choose one with two places", i+1, s.object())
		}
		add("slide.go", at)
		if taken != 0 {
			add("edit.delete", map[string]any{"ids": []int64{taken}})
		}
		switch {
		case s.Table != nil:
			font, height, ok := tableSize(s.Table, box[2], box[3])
			if !ok {
				p.tooLong = append(p.tooLong, tooLong{slide, "table"})
			}
			box[3] = height
			add("insert.table", map[string]any{"rows": len(s.Table), "cols": len(s.Table[0]), "rect": box, "data": s.Table})
			if font != tableFonts[0] {
				add("format.size", map[string]any{"size": font}) // the new table is selected
			}
		case s.Chart != nil:
			set := map[string]any{"type": s.Chart.Type, "rect": box, "categories": s.Chart.Categories, "series": s.Chart.Series, "title": nil}
			if strings.TrimSpace(s.Chart.Title) != "" {
				set["title"] = s.Chart.Title
			}
			add("insert.chart", set)
		default:
			header, _, err := image.DecodeConfig(bytes.NewReader(pictures[i]))
			if err != nil {
				return nil, invalid("slide %d of the call: the picture cannot be read", i+1)
			}
			put[len(p.commands)] = pictures[i]
			add("insert.picture", map[string]any{"rect": inside(box, float64(header.Width), float64(header.Height))})
			add("shape.altText", map[string]any{"text": s.Picture.Alt})
		}
	}
	return put, nil
}

func isTitle(x spot) bool { return x.Placeholder == "title" || x.Placeholder == "ctrTitle" }

// size is the slides' width and height in points.
func (inv *inventory) size() [2]float64 {
	for f := range inv.whole {
		if f.kind != kindSize {
			continue
		}
		cx, cy, _ := strings.Cut(f.value, "x")
		w, _ := strconv.ParseFloat(cx, 64)
		h, _ := strconv.ParseFloat(cy, 64)
		if w > 0 && h > 0 {
			return [2]float64{w / pointsEMU, h / pointsEMU}
		}
	}
	return [2]float64{960, 540}
}

// room is where a table, chart or picture goes: the largest empty place of the layout, whose id it takes, or
// the free part of a slide that has no text but its title.
func room(shapes []spot, size [2]float64) (box [4]float64, taken int64, ok bool) {
	top, text := size[1]*0.08, false
	left, width := size[0]*0.07, size[0]*0.86
	for _, x := range shapes {
		switch {
		case isTitle(x):
			if x.Text != "" || x.Box[1] < size[1]/3 {
				top = max(top, x.Box[1]+x.Box[3]+size[1]*0.02)
			}
			if x.Box[2] > size[0]/2 {
				left, width = x.Box[0], x.Box[2]
			}
		case x.Text != "":
			text = true
		case slices.Contains([]string{"obj", "body", "tbl", "chart", "pic"}, x.Placeholder) && x.Box[2]*x.Box[3] > box[2]*box[3]:
			box, taken = x.Box, x.ID
		}
	}
	if taken != 0 {
		return box, taken, true
	}
	box = [4]float64{left, top, width, size[1]*0.9 - top}
	return box, 0, !text && box[3] > size[1]/4
}

// inside is the largest rectangle of the picture's shape in the middle of box. A small picture is not blown
// up beyond twice its size.
func inside(box [4]float64, width, height float64) [4]float64 {
	k := min(box[2]/width, box[3]/height, 1.5) // a pixel is 0.75 points
	w, h := width*k, height*k
	return [4]float64{round(box[0] + (box[2]-w)/2), round(box[1] + (box[3]-h)/2), round(w), round(h)}
}

func round(v float64) float64 { return math.Round(v*100) / 100 }

// tableFonts are the sizes a table may have, the engine's own first.
var tableFonts = []float64{18, 16, 14, 12, 11, 10}

// tableSize chooses the size of a table's text and its height. The engine cannot be asked how high a table
// becomes, so this is an estimate, on the safe side for ordinary text; false when no size fits.
func tableSize(t table, width, height float64) (font, high float64, ok bool) {
	column := width/float64(len(t[0])) - 14.4 // the margins of a cell
	for _, font = range tableFonts {
		high = 0
		for _, row := range t {
			lines := 1
			for _, cell := range row {
				n := 0
				for l := range strings.SplitSeq(cell, "\n") {
					n += max(1, int(math.Ceil(float64(utf8.RuneCountInString(l))*font*0.55/max(column, 1))))
				}
				lines = max(lines, n)
			}
			high += float64(lines)*font*1.2 + 7.2
		}
		if high <= height {
			return font, round(min(height, max(high, 40*float64(len(t))))), true
		}
	}
	return font, round(height), false
}

// holdsObjects refuses a new slide without the table, chart or picture description asked for.
func (want planned) holdsObjects(result *inventory, i int) error {
	if want.table != nil && !slices.ContainsFunc(result.tables[i], want.table.same) {
		return invalid("slide %d would not hold the whole table; nothing was saved", i+1)
	}
	if want.chart != nil && !slices.ContainsFunc(slices.Collect(maps.Keys(result.slides[i])), func(f fact) bool { return f.kind == kindChart && want.chart.same(f.value) }) {
		return invalid("slide %d would not hold the chart with all its numbers; nothing was saved", i+1)
	}
	if want.alt != "" && result.slides[i][fact{kindAlt, tidy(want.alt)}] == 0 {
		return invalid("slide %d would not keep the description of the picture; nothing was saved", i+1)
	}
	return nil
}

func (t table) same(is table) bool {
	return slices.EqualFunc(t, is, func(a, b []string) bool {
		return slices.EqualFunc(a, b, func(x, y string) bool { return slices.Equal(strings.Fields(x), strings.Fields(y)) })
	})
}

// same reports whether the words of a saved chart have every name and number of c, as often as c does.
func (c *chart) same(words string) bool {
	names, numbers := map[string]int{}, map[float64]int{}
	for l := range strings.Lines(words) {
		l = strings.Join(strings.Fields(l), " ")
		names[l]++
		if v, err := strconv.ParseFloat(l, 64); err == nil {
			numbers[v]++
		}
	}
	for _, name := range append([]string{c.Title}, c.Categories...) {
		if name = strings.Join(strings.Fields(name), " "); name != "" && names[name] == 0 {
			return false
		}
	}
	for _, s := range c.Series {
		if names[strings.Join(strings.Fields(s.Name), " ")] == 0 {
			return false
		}
		for _, v := range s.Values {
			if numbers[v]--; numbers[v] < 0 {
				return false
			}
		}
	}
	return true
}

// maxStoredBytes bounds what the answer says about the slides.
const maxStoredBytes = 1 << 10

type storedSlide struct {
	Slide  int    `json:"slide"`
	Layout string `json:"layout"`
	Holds  string `json:"holds"`
}

// stored tells the agent what the saved presentation holds, so it need not read it again: what landed and
// check compared with the result, and which texts do not fit.
func (p *plan) stored(result *inventory) json.RawMessage {
	if len(p.inserted) == 0 || len(result.slides) < p.first+len(p.inserted) {
		return nil
	}
	list := make([]storedSlide, len(p.inserted))
	for i, s := range p.inserted {
		at := p.first + i
		list[i].Slide = at + 1
		for f := range result.slides[at] {
			if f.kind == kindLayout {
				list[i].Layout = clip(f.value, 40)
			}
		}
		var holds []string
		for _, part := range []struct {
			name string
			has  bool
		}{{"title", s.Title != ""}, {"body", s.Body != ""}, {s.object(), s.object() != ""}, {"notes", s.Notes != ""}} {
			if part.has {
				holds = append(holds, part.name)
			}
		}
		list[i].Holds = strings.Join(holds, ", ")
	}
	out := map[string]any{"first": p.first + 1, "last": p.first + len(p.inserted), "slides": list,
		"checked": "Texts, notes, table cells, chart numbers and pictures match the saved presentation. No need to read it again."}
	if p.theme != nil {
		out["theme"] = *p.theme
	}
	if len(p.tooLong) != 0 {
		out["too_long"] = p.tooLong[:min(len(p.tooLong), 10)]
		out["too_long_count"] = len(p.tooLong)
		out["next"] = "These do not fit their slide. Split each: delete the slide and insert two in its place, or shorten the text."
	}
	raw, err := json.Marshal(out)
	if err == nil && len(raw) > maxStoredBytes {
		delete(out, "slides")
		raw, err = json.Marshal(out)
	}
	if err != nil {
		return nil
	}
	return raw
}
