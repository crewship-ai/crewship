package sheetpatch

import (
	"bytes"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// maxFormats is how many cell formats Excel takes in a workbook.
const maxFormats = 64000

type line struct{ style, color string }

// wish is what the formats asked for make of one cell. The zero wish is none.
type wish struct {
	number, color, fill, font  string
	numbered, filled           bool
	bold, italic, underline    int8 // 1 on, -1 off
	wrap                       int8
	size                       float64
	left, right, top, bottom   line
	horizontal, vertical       string
	fonts, borders, alignments bool
}

func flag(v bool) int8 {
	if v {
		return 1
	}
	return -1
}

func (w *wish) take(f sheetproof.Format, col, row int) {
	if f.Number != nil {
		w.number, w.numbered = *f.Number, true
	}
	for v, to := range map[*bool]*int8{f.Bold: &w.bold, f.Italic: &w.italic, f.Underline: &w.underline} {
		if v != nil {
			*to, w.fonts = flag(*v), true
		}
	}
	if f.Color != nil {
		w.color, w.fonts = *f.Color, true
	}
	if f.FontName != nil {
		w.font, w.fonts = *f.FontName, true
	}
	if f.Size != nil {
		w.size, w.fonts = *f.Size, true
	}
	if f.Fill != nil {
		w.fill, w.filled = *f.Fill, true
	}
	if b := f.Border; b != nil {
		l := line{b.Style, b.Color}
		for _, e := range []struct {
			name string
			edge bool
			to   *line
		}{{"left", col == f.Col1, &w.left}, {"right", col == f.Col2, &w.right}, {"top", row == f.Row1, &w.top}, {"bottom", row == f.Row2, &w.bottom}} {
			if b.Edges == "all" || e.edge && (b.Edges == "outside" || b.Edges == e.name) {
				*e.to, w.borders = l, true
			}
		}
	}
	if f.Horizontal != nil {
		w.horizontal, w.alignments = *f.Horizontal, true
	}
	if f.Vertical != nil {
		w.vertical, w.alignments = *f.Vertical, true
	}
	if f.Wrap != nil {
		w.wrap, w.alignments = flag(*f.Wrap), true
	}
}

// styles adds cell formats to the end of the lists of a styles part. What is
// there keeps its place and its bytes, so no other cell can change.
type styles struct {
	root *element
	// lists are fonts, fills, borders and cellXfs, with what is added to each.
	lists map[string]*list
	codes map[string]string // the number of each format code of the file
	next  int
	codex []string // number formats added
	made  map[styled]int
}

type styled struct {
	from int
	wish wish
}

type list struct {
	*element
	added [][]byte
	index map[string]int
}

func (l *list) add(raw []byte) int {
	if i, ok := l.index[string(raw)]; ok {
		return i
	}
	i := len(l.kids) + len(l.added)
	l.added = append(l.added, raw)
	l.index[string(raw)] = i
	return i
}

func readStyles(body []byte) (*styles, error) {
	root, err := parse(body, 4)
	if err != nil {
		return nil, err
	}
	if !root.is("styleSheet") {
		return nil, ErrUnreadable
	}
	s := &styles{root: root, lists: map[string]*list{}, codes: map[string]string{}, next: 164, made: map[styled]int{}}
	for name, item := range map[string]string{"fonts": "font", "fills": "fill", "borders": "border", "cellXfs": "xf"} {
		e := root.child(name)
		if e == nil || len(e.kids) == 0 {
			return nil, ErrUnreadable
		}
		l := &list{element: e, index: map[string]int{}}
		for i, k := range e.kids {
			if !k.is(item) {
				return nil, ErrUnreadable
			}
			if _, twice := l.index[string(k.raw())]; !twice {
				l.index[string(k.raw())] = i
			}
		}
		s.lists[name] = l
	}
	// Numbers whose meaning does not depend on the language of the program.
	for id, code := range map[string]string{"0": "General", "1": "0", "2": "0.00", "3": "#,##0", "4": "#,##0.00", "9": "0%", "10": "0.00%", "49": "@"} {
		s.codes[code] = id
	}
	if formats := root.child("numFmts"); formats != nil {
		for _, k := range formats.kids {
			id, err := strconv.Atoi(k.get("numFmtId"))
			if err != nil || !k.is("numFmt") {
				return nil, ErrUnreadable
			}
			s.next = max(s.next, id+1)
			for code, known := range s.codes { // the file's own meaning of a number wins
				if known == k.get("numFmtId") {
					delete(s.codes, code)
				}
			}
			if len(k.attrs) == 2 && len(k.kids) == 0 {
				s.codes[k.get("formatCode")] = k.get("numFmtId")
			}
		}
	}
	return s, nil
}

// from is the element of a list an xf points to.
func (s *styles) from(xf *element, name, id string) (*element, error) {
	n := 0
	if v, ok := xf.attr(id); ok {
		var err error
		if n, err = strconv.Atoi(v); err != nil {
			return nil, ErrUnreadable
		}
	}
	if l := s.lists[name]; n >= 0 && n < len(l.kids) {
		return l.kids[n], nil
	}
	return nil, ErrUnreadable
}

// format is the number of the cell format old becomes.
func (s *styles) format(old int, w wish) (int, error) {
	xfs := s.lists["cellXfs"]
	if old < 0 || old >= len(xfs.kids) {
		return 0, ErrUnreadable
	}
	if n, ok := s.made[styled{old, w}]; ok {
		return n, nil
	}
	xf := xfs.kids[old]
	p := xf.prefix()
	var set [][2]string
	put := func(id string, n int, apply string) {
		set = append(set, [2]string{id, strconv.Itoa(n)}, [2]string{apply, "1"})
	}
	if w.numbered {
		id, ok := s.codes[w.number]
		if !ok {
			id = strconv.Itoa(s.next)
			s.next++
			s.codes[w.number] = id
			s.codex = append(s.codex, `numFmt numFmtId="`+id+`" formatCode="`+escape(w.number)+`"/>`)
		}
		n, _ := strconv.Atoi(id)
		put("numFmtId", n, "applyNumberFormat")
	}
	if w.fonts {
		e, err := s.from(xf, "fonts", "fontId")
		if err != nil {
			return 0, err
		}
		put("fontId", s.lists["fonts"].add(w.newFont(e)), "applyFont")
	}
	if w.filled {
		fill := `<` + p + `fill><` + p + `patternFill patternType="none"/></` + p + `fill>`
		if w.fill != "" {
			fill = `<` + p + `fill><` + p + `patternFill patternType="solid"><` + p + `fgColor rgb="FF` + w.fill + `"/><` + p + `bgColor indexed="64"/></` + p + `patternFill></` + p + `fill>`
		}
		put("fillId", s.lists["fills"].add([]byte(fill)), "applyFill")
	}
	if w.borders {
		e, err := s.from(xf, "borders", "borderId")
		if err != nil {
			return 0, err
		}
		put("borderId", s.lists["borders"].add(w.newBorder(e)), "applyBorder")
	}
	align := xf.child("alignment")
	if w.alignments {
		set = append(set, [2]string{"applyAlignment", "1"})
	}
	var kids bytes.Buffer
	if w.alignments {
		var values [][2]string
		if w.horizontal != "" {
			values = append(values, [2]string{"horizontal", w.horizontal})
		}
		if w.vertical != "" {
			values = append(values, [2]string{"vertical", w.vertical})
		}
		if w.wrap != 0 {
			values = append(values, [2]string{"wrapText", map[int8]string{1: "1", -1: "0"}[w.wrap]})
		}
		if align != nil {
			kids.Write(align.with(values...))
		} else {
			kids.WriteString("<" + p + "alignment")
			for _, v := range values {
				kids.WriteString(` ` + v[0] + `="` + escape(v[1]) + `"`)
			}
		}
		kids.WriteString("/>")
	}
	for _, k := range xf.kids {
		if k != align || !w.alignments {
			kids.Write(k.raw())
		}
	}
	raw := xf.with(set...)
	if kids.Len() == 0 {
		raw = append(raw, "/>"...)
	} else {
		raw = slices.Concat(raw, []byte(">"), kids.Bytes(), []byte("</"+xf.tag()+">"))
	}
	n := xfs.add(raw)
	if n >= maxFormats {
		return 0, refuse("this workbook already has as many cell formats as Excel takes")
	}
	s.made[styled{old, w}] = n
	return n, nil
}

// parts are the children of a font or a border, in the order the format gives.
type parts struct {
	order []string
	raw   map[string][]byte
	other []byte
}

func partsOf(e *element, order ...string) parts {
	out := parts{order: order, raw: map[string][]byte{}}
	for _, k := range e.kids {
		if slices.Contains(order, k.name.Local) && k.name.Space == nsMain {
			out.raw[k.name.Local] = k.raw()
		} else {
			out.other = append(out.other, k.raw()...)
		}
	}
	return out
}

func (p parts) in(e *element) []byte {
	out := append(e.open(), '>')
	out = slices.Clone(out)
	for _, name := range p.order {
		out = append(out, p.raw[name]...)
	}
	out = append(out, p.other...)
	return append(out, "</"+e.tag()+">"...)
}

func (w wish) newFont(e *element) []byte {
	p := e.prefix()
	out := partsOf(e, "b", "i", "strike", "condense", "extend", "outline", "shadow", "u", "vertAlign", "sz", "color", "name", "family", "charset", "scheme")
	for name, on := range map[string]int8{"b": w.bold, "i": w.italic, "u": w.underline} {
		if on > 0 {
			out.raw[name] = []byte("<" + p + name + "/>")
		} else if on < 0 {
			delete(out.raw, name)
		}
	}
	if w.size > 0 {
		out.raw["sz"] = []byte(`<` + p + `sz val="` + strconv.FormatFloat(w.size, 'f', -1, 64) + `"/>`)
	}
	if w.color != "" {
		out.raw["color"] = []byte(`<` + p + `color rgb="FF` + w.color + `"/>`)
	}
	if w.font != "" {
		out.raw["name"] = []byte(`<` + p + `name val="` + escape(w.font) + `"/>`)
		// They describe the font there was.
		for _, name := range []string{"family", "charset", "scheme"} {
			delete(out.raw, name)
		}
	}
	return out.in(e)
}

func (w wish) newBorder(e *element) []byte {
	p := e.prefix()
	out := partsOf(e, "start", "left", "end", "right", "top", "bottom", "diagonal", "vertical", "horizontal")
	for name, l := range map[string]line{"left": w.left, "right": w.right, "top": w.top, "bottom": w.bottom} {
		if l.style == "" {
			continue
		}
		color := `indexed="64"`
		if l.color != "" {
			color = `rgb="FF` + l.color + `"`
		}
		out.raw[name] = []byte(`<` + p + name + ` style="` + escape(l.style) + `"><` + p + `color ` + color + `/></` + p + name + `>`)
	}
	return out.in(e)
}

// file is the styles part with the formats added.
func (s *styles) file() []byte {
	var out []splice
	add := func(e *element, added []byte, n int) {
		out = append(out, splice{e.start, e.inner, append(e.with([2]string{"count", strconv.Itoa(len(e.kids) + n)}), '>')})
		if e.selfClosed() {
			out[len(out)-1].text = slices.Concat(out[len(out)-1].text, added, []byte("</"+e.tag()+">"))
			return
		}
		out = append(out, splice{e.closing, e.closing, added})
	}
	for _, name := range []string{"fonts", "fills", "borders", "cellXfs"} {
		if l := s.lists[name]; len(l.added) > 0 {
			add(l.element, bytes.Join(l.added, nil), len(l.added))
		}
	}
	if len(s.codex) > 0 {
		p := s.root.prefix()
		added := []byte("<" + p + strings.Join(s.codex, "<"+p))
		if e := s.root.child("numFmts"); e != nil {
			add(e, added, len(s.codex))
		} else {
			out = append(out, splice{s.root.inner, s.root.inner, slices.Concat([]byte(`<`+p+`numFmts count="`+strconv.Itoa(len(s.codex))+`">`), added, []byte(`</`+p+`numFmts>`))})
		}
	}
	return spliced(s.root.body, out)
}

func (s *styles) changed() bool {
	n := len(s.codex)
	for _, l := range s.lists {
		n += len(l.added)
	}
	return n > 0
}
