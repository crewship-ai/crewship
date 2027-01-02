package wordcraft

import (
	"encoding/json"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

type formatParams struct {
	Paragraph  *int     `json:"paragraph"`
	Text       *string  `json:"text"`
	Occurrence int      `json:"occurrence"`
	Bold       *bool    `json:"bold"`
	Italic     *bool    `json:"italic"`
	Underline  *bool    `json:"underline"`
	Strike     *bool    `json:"strike"`
	Highlight  *string  `json:"highlight"`
	Font       *string  `json:"font"`
	Size       *float64 `json:"size"`
	Color      *string  `json:"color"`
	Align      *string  `json:"align"`
}

var (
	highlights = []string{"none", "yellow", "brightGreen", "turquoise", "pink", "blue", "red", "green", "gray25"}
	hexColour  = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
)

// textFormat is what a format_text call asks for on the text it was read for.
type textFormat struct {
	paragraph, start, end int            // the text, in bytes of the paragraph
	props                 map[string]any // format.set's; none when only align is asked for
	align                 string
}

// formatOf reads and checks a call against the base. verifyFormat reads the
// same call again, so what is planned and what is checked can't differ.
func formatOf(m *model, raw json.RawMessage) (textFormat, error) {
	var p formatParams
	var f textFormat
	if err := decodeParams(raw, &p); err != nil {
		return f, err
	}
	if p.Paragraph == nil {
		return f, invalid("paragraph is required")
	}
	props := map[string]any{}
	if p.Bold != nil {
		props["bold"] = *p.Bold
	}
	if p.Italic != nil {
		props["italic"] = *p.Italic
	}
	if p.Underline != nil {
		props["underline"] = map[bool]string{true: "single", false: "none"}[*p.Underline]
	}
	if p.Strike != nil {
		props["strike"] = *p.Strike
		if !*p.Strike {
			// Text struck through twice is still struck through.
			props["doubleStrike"] = false
		}
	}
	if p.Highlight != nil {
		if !slices.Contains(highlights, *p.Highlight) {
			return f, invalid("unknown highlight")
		}
		props["highlight"] = *p.Highlight
	}
	if p.Font != nil {
		if !textOK(*p.Font, false) || strings.TrimSpace(*p.Font) != *p.Font || len(*p.Font) > 64 {
			return f, invalid("font is the name of a font, such as Arial")
		}
		props["font"] = *p.Font
	}
	if p.Size != nil {
		if *p.Size < 1 || *p.Size > 400 || math.Trunc(*p.Size*2) != *p.Size*2 {
			return f, invalid("size is 1 to 400 points, whole or half")
		}
		props["size"] = *p.Size
	}
	if p.Color != nil {
		switch {
		case *p.Color == "auto":
			props["color"] = "auto"
		case hexColour.MatchString(*p.Color):
			props["color"] = strings.ToUpper((*p.Color)[1:])
		default:
			return f, invalid("color is #RRGGBB, such as #1F4E79, or auto")
		}
	}
	if p.Align != nil {
		if !slices.Contains([]string{"left", "center", "right", "justify"}, *p.Align) {
			return f, invalid("align is left, center, right or justify")
		}
		f.align = *p.Align
	}
	if len(props) == 0 && f.align == "" {
		return f, invalid("name at least one format")
	}
	if len(props) == 0 && p.Text != nil {
		return f, invalid("align is for the whole paragraph; leave text out")
	}
	b, err := m.paragraph(*p.Paragraph)
	if err != nil {
		return f, err
	}
	f.paragraph, f.props, f.end = *p.Paragraph, props, len(b.Text)
	if p.Text != nil {
		if !textOK(*p.Text, false) || len(*p.Text) > maxFind {
			return f, invalid("text must be 1 to 1000 characters")
		}
		from := 0
		for range max(p.Occurrence, 1) {
			at := strings.Index(b.Text[from:], *p.Text)
			if at < 0 {
				return f, invalid("the paragraph does not contain that text that many times")
			}
			f.start = from + at
			from = f.start + len(*p.Text)
		}
		f.end = from
	}
	if len(props) > 0 && f.start >= f.end {
		return f, invalid("nothing to format in an empty paragraph")
	}
	return f, nil
}

func planFormat(m *model, raw json.RawMessage) (plan, error) {
	f, err := formatOf(m, raw)
	if err != nil {
		return plan{}, err
	}
	i := f.paragraph
	out := plan{changes: []craftagent.Change{{Kind: "text_format", Target: target(i), Count: 1}}}
	if len(f.props) > 0 {
		out.commands = append(out.commands,
			cmd("select.range", map[string]any{"anchor": pos(i, f.start), "focus": pos(i, f.end)}),
			cmd("format.set", map[string]any{"props": f.props}))
	}
	if f.align != "" {
		out.commands = append(out.commands,
			cmd("caret.set", map[string]any{"pos": pos(i, 0)}),
			cmd("para.align", map[string]any{"value": f.align}))
	}
	return out, nil
}

// verifyFormat is the further rule of format_text: the text named has the look
// asked for, and nothing else of the paragraph differs.
func verifyFormat(params json.RawMessage, base, candidate []byte) error {
	a, err := parseModel(base)
	if err != nil {
		return lostFidelity("base unreadable")
	}
	b, err := parseModel(candidate)
	if err != nil {
		return lostFidelity("result unreadable")
	}
	f, err := formatOf(a, params)
	if err != nil {
		return err
	}
	var bodies [2][]map[string]any
	for k, m := range []*model{a, b} {
		v, err := semantic(m.top["body"])
		list, ok := v.([]any)
		if err != nil || !ok || len(list) != len(a.body) {
			return lostFidelity("the number of blocks changed")
		}
		for _, item := range list {
			block, _ := item.(map[string]any)
			bodies[k] = append(bodies[k], block)
		}
	}
	for i := range bodies[0] {
		if i != f.paragraph && !reflect.DeepEqual(bodies[0][i], bodies[1][i]) {
			return lostFidelity("more than the named paragraph changed")
		}
	}
	was, is := bodies[0][f.paragraph], bodies[1][f.paragraph]
	if err := f.verifyRuns(&a.body[f.paragraph], &b.body[f.paragraph]); err != nil {
		return err
	}
	wasProps, isProps := object(was["props"]), object(is["props"])
	if f.align != "" {
		if isProps["align"] != f.stored(isProps) {
			return lostFidelity("the paragraph does not have the alignment asked for")
		}
		delete(wasProps, "align")
		delete(isProps, "align")
	}
	wasMark, isMark := object(was["mark"]), object(is["mark"])
	if len(f.props) > 0 && f.start == 0 && f.end == len(a.body[f.paragraph].Text) {
		// The paragraph's mark takes the look of a paragraph formatted whole.
		if !f.has(isMark) {
			return lostFidelity("the paragraph's mark does not have the look asked for")
		}
		f.strip(wasMark)
		f.strip(isMark)
	}
	if !reflect.DeepEqual(wasProps, isProps) || !reflect.DeepEqual(wasMark, isMark) {
		return lostFidelity("more than the look asked for changed")
	}
	for _, block := range []map[string]any{was, is} {
		for _, key := range []string{"runs", "props", "mark"} {
			delete(block, key)
		}
	}
	if !reflect.DeepEqual(was, is) {
		return lostFidelity("more than the look of the paragraph changed")
	}
	return nil
}

// verifyRuns compares the character formats piece by piece: the engine splits
// and joins runs where the text named begins and ends.
func (f textFormat) verifyRuns(was, is *block) error {
	a, okA := was.formats()
	b, okB := is.formats()
	if was.Text != is.Text || !okA || !okB {
		return lostFidelity("formatting changed the text")
	}
	for i, j, at := 0, 0, 0; at < len(was.Text); {
		end := min(a[i].end, b[j].end)
		if f.start > at {
			end = min(end, f.start)
		} else if f.end > at {
			end = min(end, f.end)
		}
		x, y := object(a[i].props), object(b[j].props)
		if len(f.props) > 0 && at >= f.start && at < f.end {
			if !f.has(y) {
				return lostFidelity("the text does not have the look asked for")
			}
			f.strip(x)
			f.strip(y)
		}
		if !reflect.DeepEqual(x, y) {
			return lostFidelity("more than the look asked for changed")
		}
		at = end
		if a[i].end == at {
			i++
		}
		if b[j].end == at {
			j++
		}
	}
	return nil
}

type formatPiece struct {
	end   int
	props any
}

func (b *block) formats() ([]formatPiece, bool) {
	if b.Text == "" {
		return nil, true
	}
	lens := b.runLens()
	if lens == nil {
		return nil, false
	}
	out := make([]formatPiece, len(lens))
	end := 0
	for i, n := range lens {
		v, err := semantic(b.Runs[i])
		if err != nil {
			return nil, false
		}
		end += n
		out[i] = formatPiece{end, object(v)["props"]}
	}
	return out, true
}

// object is a copy of a JSON object, empty when there is none: the engine
// writes no properties as none.
func object(v any) map[string]any {
	out := map[string]any{}
	m, _ := v.(map[string]any)
	for k, x := range m {
		out[k] = x
	}
	return out
}

// strip leaves out what the call sets, which has checks. Any other property has
// to be as it was, those of the font for other scripts too.
func (f textFormat) strip(props map[string]any) {
	for k := range f.props {
		delete(props, k)
		if forComplexScripts(k) {
			delete(props, k+"Cs")
		}
	}
}

// forComplexScripts reports whether the engine sets the property a second
// time, under its name and Cs, for scripts such as Arabic and Hebrew.
func forComplexScripts(k string) bool { return k == "bold" || k == "italic" || k == "size" }

// has reports whether properties are exactly as asked. The engine writes what
// is turned off too: left out, it would be as the paragraph's style has it.
func (f textFormat) has(props map[string]any) bool {
	for k, want := range f.props {
		if !stores(k, props[k], want) || forComplexScripts(k) && !stores(k, props[k+"Cs"], want) {
			return false
		}
	}
	return true
}

func stores(k string, got, want any) bool {
	switch {
	case k == "size":
		n, _ := got.(json.Number)
		size, err := n.Float64()
		return err == nil && size == want
	case k == "color" && want == "auto":
		return got == "Auto"
	case k == "color":
		return rgb(got) == want
	}
	return got == want
}

// rgb is a stored colour, {"Rgb":[31,78,121]}, as RRGGBB, or "".
func rgb(v any) string {
	list, _ := object(v)["Rgb"].([]any)
	if len(list) != 3 {
		return ""
	}
	n := 0
	for _, item := range list {
		part, _ := item.(json.Number)
		x, err := strconv.ParseUint(part.String(), 10, 8)
		if err != nil {
			return ""
		}
		n = n<<8 | int(x)
	}
	hex := strings.ToUpper(strconv.FormatInt(int64(n), 16))
	return strings.Repeat("0", 6-len(hex)) + hex
}

// stored is the alignment as the document holds it: by the reading direction,
// so left and right change places in a right-to-left paragraph.
func (f textFormat) stored(props map[string]any) string {
	if props["bidi"] == true {
		switch f.align {
		case "left":
			return "right"
		case "right":
			return "left"
		}
	}
	return f.align
}
