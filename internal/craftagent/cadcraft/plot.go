package cadcraft

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// A drawing plotted for people who have no CAD: one PDF of the model and of
// every sheet that has something on it, in black on white.
//
// A drawing that looks whole and is not is worse than none, so Plot compares
// what the engine read with the host's own count of the file, names what the
// engine cannot draw, and checks that nothing reaches past the edge.

const (
	// plotFont comes with the engine and has the accented letters its stroke
	// font lacks. Left alone, the engine takes just those letters from it, so
	// a Czech word would be drawn in two fonts.
	plotFont = "BIZ UDPGothic"
	// MaxPlot is the largest PDF Plot returns.
	MaxPlot = 8 << 20
	// maxSheets bounds the layouts plotted besides the model.
	maxSheets = 40
	// maxPlotText bounds one text of the drawing, and maxCompared all the texts
	// looked for in the PDF. A file past them is refused as too large: a
	// comparison cut short would pass a drawing nobody has checked.
	maxPlotText = 256 << 10
	maxCompared = 16 << 20
	// checkEvery is how many steps a loop over the file makes between two looks
	// at whether its time is up.
	checkEvery = 4096
	// plotMargin is the free edge around the model, as a part of its longer side.
	plotMargin = 0.03
)

// ErrPlotIncomplete means the plot would lack a dimension or a text, or cut
// something off. The drawing itself may be fine.
var ErrPlotIncomplete = errors.New("the plot would not show the whole drawing")

// ErrPlotDimension means a dimension would show another number than the
// drawing's own CAD gives it.
var ErrPlotDimension = errors.New("the plot would show a dimension wrong")

// ErrPlotSource means the bytes are not a drawing that can be plotted.
var ErrPlotSource = errors.New("not a drawing that can be plotted")

// ErrPlotTooLarge means the drawing or its PDF is too large.
var ErrPlotTooLarge = errors.New("the drawing is too large to plot")

// What a plot can lack.
const (
	MissingImage    = "image"    // a picture or an underlay: only its frame is drawn, or nothing
	MissingSolid    = "solid"    // a 3D body
	MissingExternal = "external" // another drawing this one refers to
	MissingOther    = "other"    // an object the engine does not draw
	MissingSheet    = "sheet"    // a layout past maxSheets
)

// Plotted is a drawing as a PDF.
type Plotted struct {
	PDF   []byte
	Pages int
	// Missing counts what the file has and the PDF does not show.
	Missing map[string]int
	// Unchecked counts the dimensions whose number the file gives nothing to
	// compare with. They show what the engine measured.
	Unchecked int
}

// Plot makes the PDF. ctx bounds its whole time; the engine's memory is the
// engine's own limit.
func Plot(ctx context.Context, e craftengine.Engine, dxf []byte) (Plotted, error) {
	has, err := tallyDXF(ctx, dxf)
	switch {
	case ctx.Err() != nil:
		return Plotted{}, ctx.Err()
	case errors.Is(err, ErrPlotTooLarge):
		return Plotted{}, err
	case err != nil:
		return Plotted{}, fmt.Errorf("%w: %w", ErrPlotSource, err)
	}
	shown, wanted, unchecked, err := has.expected(ctx)
	if err != nil {
		return Plotted{}, err
	}
	a := New(e)
	stdout, _, err := a.run(ctx, e, dxf, []string{"run", "{doc}", "--cmd", "style.list {}", "--cmd", `drawing.inspect {"entities":false}`})
	if err != nil {
		return Plotted{}, plotFailure(ctx, err)
	}
	var styles struct {
		Styles []struct {
			Name string `json:"name"`
		} `json:"styles"`
	}
	var read struct {
		Counts  map[string]int `json:"counts"`
		Extents [][]float64    `json:"extents"`
		Layouts []string       `json:"layouts"`
	}
	inspected := result(e, stdout, 1)
	if json.Unmarshal(result(e, stdout, 0), &styles) != nil || json.Unmarshal(inspected, &read) != nil {
		return Plotted{}, errors.New("the engine did not describe the drawing")
	}
	if len(readLosses(inspected)) != 0 || read.Counts["Dimension"] < has.dimensions || read.Counts["Text"]+read.Counts["MText"] < has.texts {
		return Plotted{}, ErrPlotIncomplete
	}
	wrong := &DimensionError{}
	for _, d := range has.dimensioned {
		if !d.measures() {
			wrong.add(d, d.stored())
		}
	}
	if len(wrong.Dimensions) > 0 {
		return Plotted{}, wrong
	}
	missing := has.missing
	if n := read.Counts["Proxy"]; n > missing[MissingSolid]+missing[MissingOther] {
		missing[MissingOther] = n - missing[MissingSolid]
	}
	sheets := []string{"Model"}
	for _, name := range read.Layouts {
		if len(sheets) > maxSheets {
			missing[MissingSheet]++
			continue
		}
		sheets = append(sheets, name)
	}
	steps := []string{"run", "{doc}"}
	for _, s := range styles.Styles {
		if s.Name == "" { // a shape file, not a text style
			continue
		}
		args, err := json.Marshal(map[string]string{"name": s.Name, "font": plotFont})
		if err != nil {
			return Plotted{}, err
		}
		steps = append(steps, "--cmd", "style "+string(args))
	}
	export := func(sheets []string, window *box) ([]byte, []plotPage, error) {
		p := map[string]any{"layouts": sheets, "plotStyleTable": "monochrome.ctb"}
		if window != nil {
			p["window"] = [][]float64{{window.x0, window.y0}, {window.x1, window.y1}}
		}
		args, err := json.Marshal(p)
		if err != nil {
			return nil, nil, err
		}
		stdout, _, err := a.run(ctx, e, dxf, append(slices.Clone(steps), "--cmd", "exportpdf "+string(args)))
		if err != nil {
			return nil, nil, plotFailure(ctx, err)
		}
		var out struct {
			Data string `json:"data"`
		}
		lines := bytes.Split(bytes.TrimSpace(stdout), []byte("\n"))
		if json.Unmarshal(lines[len(lines)-1], &out) != nil {
			return nil, nil, errors.New("the engine returned no PDF")
		}
		pdf, err := base64.StdEncoding.DecodeString(out.Data)
		if err != nil {
			return nil, nil, errors.New("the PDF is damaged")
		}
		if len(pdf) > MaxPlot {
			return nil, nil, ErrPlotTooLarge
		}
		pages, err := readPlot(ctx, pdf)
		if err == nil && len(pages) != len(sheets) {
			err = fmt.Errorf("the PDF has %d pages for %d sheets", len(pages), len(sheets))
		}
		return pdf, pages, err
	}

	// The engine fits the page to the drawing's own extents, which leave out
	// the text of dimensions. The first plot is measured, the second fits.
	var window *box
	if len(read.Extents) == 2 && len(read.Extents[0]) == 2 && len(read.Extents[1]) == 2 {
		window = (&box{read.Extents[0][0], read.Extents[0][1], read.Extents[1][0], read.Extents[1][1]}).grown(plotMargin)
	}
	_, pages, err := export(sheets, window)
	if err != nil {
		return Plotted{}, err
	}
	var drawn []string
	for i, page := range pages {
		if page.drawn {
			drawn = append(drawn, sheets[i])
		}
	}
	if len(drawn) == 0 {
		return Plotted{}, fmt.Errorf("%w: it is empty", ErrPlotSource)
	}
	if drawn[0] == "Model" && window != nil {
		window = pages[0].source(*window).grown(plotMargin)
	}
	pdf, pages, err := export(drawn, window)
	if err != nil {
		return Plotted{}, err
	}
	if drawn[0] == "Model" && !pages[0].clip.holds(pages[0].ink) {
		return Plotted{}, ErrPlotIncomplete
	}
	var lines []string
	for _, page := range pages {
		lines = append(lines, page.lines...)
	}
	absent := lacking(ctx, lines, slices.Concat(wanted...))
	if ctx.Err() != nil {
		return Plotted{}, ctx.Err()
	}
	if len(absent) > 0 {
		for i, d := range shown {
			for _, text := range wanted[i] {
				if absent[text] {
					wrong.add(d, text)
					break
				}
			}
		}
		return Plotted{}, wrong
	}
	return Plotted{PDF: pdf, Pages: len(pages), Missing: missing, Unchecked: unchecked}, nil
}

// plotFailure tells a drawing the engine refuses from an engine that failed.
func plotFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var refusal *craftagent.Refusal
	if errors.As(err, &refusal) && (refusal.Reason == craftagent.ReasonInvalid || refusal.Reason == craftagent.ReasonTooLarge) {
		return fmt.Errorf("%w: %w", ErrPlotSource, err)
	}
	return err
}

// tally is the host's own count of a DXF.
type tally struct {
	// dimensions and texts are those of model space, which the engine counts too.
	dimensions, texts int
	missing           map[string]int
	// dimensioned are the dimensions of model space and of the sheets, drawn
	// the texts of the blocks their CAD drew them in, and hidden the layers
	// that are off or frozen.
	dimensioned []dimension
	drawn       map[string][]string
	hidden      map[string]bool
}

// drawnTypes are the records the engine draws, with those that only end or
// continue another one.
var drawnTypes = map[string]bool{
	"LINE": true, "LWPOLYLINE": true, "POLYLINE": true, "VERTEX": true, "SEQEND": true, "CIRCLE": true, "ARC": true,
	"ELLIPSE": true, "SPLINE": true, "POINT": true, "RAY": true, "XLINE": true, "SOLID": true, "TRACE": true, "3DFACE": true,
	"HATCH": true, "TEXT": true, "MTEXT": true, "ATTRIB": true, "ATTDEF": true, "INSERT": true, "DIMENSION": true, "LEADER": true,
	"MULTILEADER": true, "MLEADER": true, "MLINE": true, "TOLERANCE": true, "ACAD_TABLE": true, "WIPEOUT": true, "REGION": true,
	"VIEWPORT": true, "BLOCK": true, "ENDBLK": true, "SECTION": true, "ENDSEC": true,
}

var missingTypes = map[string]string{
	"IMAGE": MissingImage, "OLE2FRAME": MissingImage, "OLEFRAME": MissingImage,
	"PDFUNDERLAY": MissingImage, "DWFUNDERLAY": MissingImage, "DGNUNDERLAY": MissingImage,
	"3DSOLID": MissingSolid, "BODY": MissingSolid, "SURFACE": MissingSolid, "MESH": MissingSolid,
	"EXTRUDEDSURFACE": MissingSolid, "LOFTEDSURFACE": MissingSolid, "REVOLVEDSURFACE": MissingSolid, "SWEPTSURFACE": MissingSolid,
}

// expected are the dimensions a reader sees, the texts each has to show in the
// PDF, and how many of them the file gives nothing to compare with.
func (t tally) expected(ctx context.Context) (shown []dimension, wanted [][]string, unchecked int, err error) {
	size := 0
	for _, d := range t.dimensioned {
		if d.hidden || t.hidden[d.layer] {
			continue
		}
		if ctx.Err() != nil {
			return nil, nil, 0, ctx.Err()
		}
		// Any number of dimensions can name the same block.
		for _, text := range d.source(t.drawn) {
			if size += len(text) + 1; size > maxCompared {
				return nil, nil, 0, ErrPlotTooLarge
			}
		}
		shown, wanted = append(shown, d), append(wanted, d.shows(t.drawn))
		if d.unchecked(t.drawn) {
			unchecked++
		}
	}
	return shown, wanted, unchecked, nil
}

func tallyDXF(ctx context.Context, dxf []byte) (tally, error) {
	t := tally{missing: map[string]int{}, drawn: map[string][]string{}, hidden: map[string]bool{}}
	var section, block string
	sections, groups := 0, 0
	// The record being read.
	var kind, name, layer string
	var text strings.Builder
	var paper, invisible bool
	flags, color := 0, 0
	at := map[int]float64{}
	flush := func() {
		switch {
		case section == "TABLES" && kind == "LAYER":
			t.hidden[name] = flags&1 != 0 || color < 0
			return
		case section != "ENTITIES" && section != "BLOCKS":
			return
		}
		if m := missingTypes[kind]; m != "" {
			t.missing[m]++
		} else if kind != "" && !drawnTypes[kind] {
			t.missing[MissingOther]++
		}
		switch kind {
		case "BLOCK":
			block = strings.ToUpper(name)
			if flags&12 != 0 { // stands for another file
				t.missing[MissingExternal]++
			}
		case "ENDBLK":
			block = ""
		case "TEXT", "MTEXT":
			if strings.HasPrefix(block, "*D") {
				t.drawn[block] = append(t.drawn[block], text.String())
			}
			if section == "ENTITIES" && !paper {
				t.texts++
			}
		case "DIMENSION":
			if section == "ENTITIES" && !paper {
				t.dimensions++
			}
			// One inside a block shows only where the block is used.
			d := dimension{kind: flags, at: at, text: text.String(), block: name, layer: layer, hidden: invisible || section == "BLOCKS"}
			t.dimensioned = append(t.dimensioned, d)
		}
	}
	for rest := bytes.TrimRightFunc(dxf, unicode.IsSpace); len(rest) != 0; groups++ {
		if groups > maxGroups {
			return t, errNotDXF
		}
		if groups%checkEvery == 0 && ctx.Err() != nil {
			return t, ctx.Err()
		}
		var line, value []byte
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
		value, rest, _ = bytes.Cut(rest, []byte("\n"))
		code, err := strconv.Atoi(string(bytes.TrimSpace(line)))
		if err != nil {
			return t, errNotDXF
		}
		v := string(bytes.TrimSpace(value))
		if real(code) {
			// The engine draws a number it cannot read somewhere else, without a word.
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return t, errNotDXF
			}
			if kind == "DIMENSION" {
				at[code] = f
			}
			continue
		}
		switch code {
		case 0:
			flush()
			kind, name, layer, paper, invisible, flags, color = strings.ToUpper(v), "", "", false, false, 0, 0
			text = strings.Builder{}
			switch kind {
			case "DIMENSION":
				at = map[int]float64{}
			case "ENDSEC":
				section, block = "", ""
			}
		case 1, 3:
			// 3 is an earlier part of a long MTEXT, and the style of a dimension.
			// Other records keep data of any length under 1, such as a 3D body.
			if kind == "MTEXT" || code == 1 && (kind == "TEXT" || kind == "DIMENSION") {
				if text.Len()+len(v) > maxPlotText {
					return t, ErrPlotTooLarge
				}
				text.WriteString(v)
			}
		case 2:
			if name = v; kind == "SECTION" {
				section = strings.ToUpper(v)
				sections++
			}
		case 8:
			layer = v
		case 60:
			invisible = v == "1"
		case 62:
			color, _ = strconv.Atoi(v)
		case 67:
			paper = v == "1"
		case 70:
			flags, _ = strconv.Atoi(v)
		}
	}
	if sections == 0 {
		return t, errNotDXF
	}
	return t, nil
}

// box is a rectangle; the zero value of an empty one is emptyBox.
type box struct{ x0, y0, x1, y1 float64 }

func emptyBox() box { return box{math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)} }

func (b *box) add(x, y float64) {
	b.x0, b.y0, b.x1, b.y1 = min(b.x0, x), min(b.y0, y), max(b.x1, x), max(b.y1, y)
}

func (b *box) grown(part float64) *box {
	by := max(b.x1-b.x0, b.y1-b.y0) * part
	if by <= 0 {
		by = 1
	}
	return &box{b.x0 - by, b.y0 - by, b.x1 + by, b.y1 + by}
}

// holds allows for the rounding of coordinates.
func (b box) holds(o box) bool {
	const slack = 0.05
	return o.x0 >= b.x0-slack && o.y0 >= b.y0-slack && o.x1 <= b.x1+slack && o.y1 <= b.y1+slack
}
