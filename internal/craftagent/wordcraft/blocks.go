package wordcraft

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// insert_blocks writes a part of a document in one call: paragraphs, lists and
// tables in order, as one version with one undo.

const (
	// maxBlocks bounds the blocks of one call, maxBlockParagraphs the
	// paragraphs they become (a list is one block of many).
	maxBlocks          = 100
	maxBlockParagraphs = 400
	maxBlockPictures   = 20
	maxAlt             = 1000
	pointsPerCm        = 72 / 2.54
)

const blocksSchema = `{"type":"object","required":["after","blocks"],"additionalProperties":false,"properties":{` +
	`"after":{"type":"integer","minimum":0,"description":"index of the paragraph to insert after; 0 in an empty document, whose empty paragraph the first block then fills"},` +
	`"blocks":{"type":"array","maxItems":100,"description":"empty when only page_header, page_footer or page_number is set","items":{"type":"object","additionalProperties":false,"properties":{` +
	`"text":{"type":"string","minLength":1,"description":"a paragraph"},` +
	`"items":{"type":"array","minItems":1,"items":{"type":"string","minLength":1},"description":"a list, one entry per item"},` +
	`"rows":{"type":"array","minItems":1,"maxItems":200,"items":{"type":"array","minItems":1,"maxItems":20,"items":{"type":"string"}},"description":"a table"},` +
	`"picture":{"type":"string","minLength":1,"description":"a picture on a line of its own: ` + craftagent.PictureSource + `"},` +
	`"alt":{"type":"string","minLength":1,"maxLength":1000,"description":"for picture, required: what it shows, for people who can't see it"},` +
	`"width":{"type":"number","minimum":0.5,"maximum":50,"description":"for picture: centimetres; its own size when left out. Never wider than the text"},` +
	`"caption":{"type":"string","minLength":1,"description":"for picture: a line below it, a paragraph of its own, aligned as the picture, in the style Caption or, in a document without it, small and italic as that style"},` +
	`"style":{"type":"string","description":"paragraph style, for text; Normal when left out"},` +
	`"align":{"enum":["left","center","right","justify"],"description":"for text and picture"},` +
	`"new_page":{"type":"boolean","description":"start this text or picture on a new page"},` +
	`"numbered":{"type":"boolean","description":"for items: numbers instead of bullets"},` +
	`"header":{"type":"boolean","description":"for rows: the first row repeats on each page"},` +
	`"columns":{"type":"array","minItems":1,"maxItems":20,"items":{"enum":["left","center","right"]},"description":"for rows: the alignment of each column; right for amounts and numbers"}}}},` +
	pageSchema + `}}`

type blockParams struct {
	Text     string     `json:"text"`
	Items    []string   `json:"items"`
	Rows     [][]string `json:"rows"`
	Style    string     `json:"style"`
	Align    string     `json:"align"`
	NewPage  bool       `json:"new_page"`
	Numbered bool       `json:"numbered"`
	Header   bool       `json:"header"`
	Columns  []string   `json:"columns"`
	Picture  string     `json:"picture"`
	Alt      string     `json:"alt"`
	Width    float64    `json:"width"` // centimetres
	Caption  string     `json:"caption"`
}

type blocksParams struct {
	After  *int          `json:"after"`
	Blocks []blockParams `json:"blocks"`
	pageParams
}

// newBlock is one body block the call has to produce.
type newBlock struct {
	text    string
	style   string // "" for a list item, whose style is the engine's
	align   string
	newPage bool
	list    string     // the numbering format of a list item
	first   bool       // the first item of its list
	rows    [][]string // a table
	header  bool
	columns []string // the alignment of its columns, or nil
	// A picture: where it comes from, what it shows and its width in points, or
	// 0. captioned: the next block is its caption.
	picture, alt string
	width        float64
	captioned    bool
	// look: a caption in a document without the style Caption, which gets that
	// style's look directly.
	look bool
}

// decode checks the request and returns the paragraph to insert after and the
// blocks the body gains, in order. Every refusal names the block.
func (p *blocksParams) decode(m *model, raw json.RawMessage) (int, []newBlock, error) {
	if err := decodeParams(raw, p); err != nil {
		return 0, nil, err
	}
	if p.After == nil || len(p.Blocks) == 0 && !p.set() || len(p.Blocks) > maxBlocks {
		return 0, nil, invalid("after and 1 to 100 blocks are required")
	}
	if err := p.check(m); err != nil {
		return 0, nil, err
	}
	if _, err := m.paragraph(*p.After); err != nil {
		return 0, nil, err
	}
	var out []newBlock
	total, pictures, table := 0, 0, false
	for i, b := range p.Blocks {
		wrong := func(problem string) error { return invalid("block " + strconv.Itoa(i) + ": " + problem) }
		kinds := 0
		for _, set := range []bool{b.Text != "", b.Items != nil, b.Rows != nil, b.Picture != ""} {
			if set {
				kinds++
			}
		}
		if kinds != 1 {
			return 0, nil, wrong("give exactly one of text, items, rows or picture")
		}
		if b.Text == "" && (b.Style != "" || b.Picture == "" && (b.Align != "" || b.NewPage)) {
			return 0, nil, wrong("style goes with text, align and new_page with text or picture")
		}
		if b.Picture == "" && (b.Alt != "" || b.Width != 0 || b.Caption != "") {
			return 0, nil, wrong("alt, width and caption go with picture")
		}
		switch b.Align {
		case "", "left", "center", "right", "justify":
		default:
			return 0, nil, wrong("align is left, center, right or justify")
		}
		if b.Numbered && b.Items == nil || (b.Header || b.Columns != nil) && b.Rows == nil {
			return 0, nil, wrong("numbered goes with items, header and columns with rows")
		}
		switch {
		case b.Text != "":
			if !textOK(b.Text, false) {
				return 0, nil, wrong("text is a single line; give each paragraph its own block")
			}
			style := "Normal"
			if b.Style != "" {
				if !styleOK(b.Style) {
					return 0, nil, wrong("style is a style name")
				}
				style = m.styleName(b.Style)
			}
			total += len(b.Text)
			out = append(out, newBlock{text: b.Text, style: style, align: b.Align, newPage: b.NewPage})
		case b.Picture != "":
			if pictures++; pictures > maxBlockPictures {
				return 0, nil, wrong("at most " + strconv.Itoa(maxBlockPictures) + " pictures in one call")
			}
			if strings.TrimSpace(b.Alt) == "" || !textOK(b.Alt, false) || utf8.RuneCountInString(b.Alt) > maxAlt {
				return 0, nil, wrong("a picture needs alt: one line of at most 1000 characters that says what it shows")
			}
			if b.Width != 0 && !(b.Width >= 0.5 && b.Width <= 50) {
				return 0, nil, wrong("width is 0.5 to 50 centimetres")
			}
			if b.Caption != "" && (!textOK(b.Caption, false) || strings.TrimSpace(b.Caption) == "") {
				return 0, nil, wrong("caption is a single line of text")
			}
			total += len(b.Alt) + len(b.Caption)
			out = append(out, newBlock{style: "Normal", align: b.Align, newPage: b.NewPage, picture: b.Picture, alt: b.Alt,
				width: math.Round(b.Width*pointsPerCm*100) / 100, captioned: b.Caption != ""})
			if b.Caption != "" {
				style := m.styleName("Caption")
				look := m.unknownStyle([]string{style}) != nil
				if look {
					style = m.styleName("Normal")
				}
				out = append(out, newBlock{text: b.Caption, style: style, align: b.Align, look: look})
			}
		case b.Items != nil:
			if len(b.Items) == 0 {
				return 0, nil, wrong("a list needs an item")
			}
			format := "bullet"
			if b.Numbered {
				format = "decimal"
			}
			for k, item := range b.Items {
				if !textOK(item, false) {
					return 0, nil, wrong("a list item is a single line of text")
				}
				total += len(item)
				out = append(out, newBlock{text: item, list: format, first: k == 0})
			}
		default:
			if table {
				return 0, nil, wrong("put a paragraph between two tables; Word joins tables that touch")
			}
			size, err := tableSize(b.Rows)
			if err != nil {
				return 0, nil, err
			}
			if b.Columns != nil && len(b.Columns) != len(b.Rows[0]) {
				return 0, nil, wrong("columns needs one alignment for each column")
			}
			for _, align := range b.Columns {
				if align != "left" && align != "center" && align != "right" {
					return 0, nil, wrong("columns are left, center or right")
				}
			}
			total += size
			out = append(out, newBlock{rows: b.Rows, header: b.Header, columns: b.Columns})
		}
		table = b.Rows != nil
	}
	if len(out) > maxBlockParagraphs || total > maxText {
		return 0, nil, craftagent.Refuse(craftagent.ReasonTooLarge, map[string]int{"max_paragraphs": maxBlockParagraphs, "max_text_bytes": maxText})
	}
	return *p.After, out, nil
}

// blank: the document is one empty paragraph, as a new one is.
func (m *model) blank() bool {
	return len(m.body) == 1 && m.body[0].Kind == "para" && m.body[0].Text == "" && !m.body[0].hasObjects()
}

func planBlocks(m *model, raw json.RawMessage) (plan, error) {
	var request blocksParams
	after, blocks, err := request.decode(m, raw)
	if err != nil {
		return plan{}, err
	}
	var p plan
	add := func(name string, params map[string]any) { p.commands = append(p.commands, cmd(name, params)) }
	// at is the last paragraph written; open says it is empty and waits to be
	// filled: the only paragraph of a blank document, or the one Word keeps
	// after a table.
	at, open := after, m.blank()
	if !open && len(blocks) != 0 {
		add("caret.set", map[string]any{"pos": pos(at, len(m.body[at].Text))})
	}
	inList, spaced := false, false
	for i, b := range blocks {
		if open {
			add("caret.set", map[string]any{"pos": pos(at, 0)})
		} else {
			add("text.newParagraph", map[string]any{})
			at++
		}
		open = false
		if b.list == "" || b.first || !inList {
			// A new paragraph takes over the formatting of the one before it.
			add("para.reset", map[string]any{})
			add("format.clear", map[string]any{})
			style := b.style
			if style == "" {
				style = "Normal"
			}
			add("para.style", map[string]any{"style": style})
			if b.style != "" {
				p.styles = append(p.styles, b.style)
			}
		}
		inList = b.list != ""
		switch {
		case b.rows != nil:
			params, warnings := m.tableParams(b.rows, b.header)
			add("insert.spreadsheet", params)
			p.warnings = append(p.warnings, warnings...)
			for j, align := range b.columns {
				if align != "left" {
					add("caret.set", map[string]any{"pos": map[string]any{"story": "body", "path": []int{at, 0, j, 0}, "off": 0}})
					add("table.selectColumn", map[string]any{})
					add("para.align", map[string]any{"value": align})
				}
			}
			at, open = at+1, true
			continue
		case b.first && b.list == "bullet":
			add("para.bullets", map[string]any{})
		case b.first:
			add("para.numbering", map[string]any{})
		}
		// A table has no space of its own below it. A heading brings some.
		switch {
		case i > 0 && blocks[i-1].rows != nil && (b.list != "" || b.style == "Normal"):
			add("para.spacing", map[string]any{"before": spaceAfterTable})
			spaced = true
		case spaced:
			if b.list != "" && !b.first {
				add("para.spacing", map[string]any{"before": 0}) // taken over from the item before
			}
			spaced = false
		}
		if b.align != "" {
			add("para.align", map[string]any{"value": b.align})
		}
		if b.newPage {
			add("para.pageBreakBefore", map[string]any{"value": true})
		}
		if b.picture != "" {
			if b.captioned {
				add("para.keepNext", map[string]any{"value": true})
			}
			p.pictures = append(p.pictures, b.picture)
			p.at = append(p.at, at)
			p.commands = append(p.commands, command{name: "insert.picture", picture: len(p.pictures), alt: b.alt, width: b.width})
			continue
		}
		add("text.insert", map[string]any{"text": b.text, "raw": true})
		if b.look {
			add("select.range", map[string]any{"anchor": pos(at, 0), "focus": pos(at, len(b.text))})
			add("format.set", map[string]any{"props": map[string]any{"size": captionSize, "italic": true}})
			add("para.spacing", map[string]any{"after": captionSpace})
			add("caret.set", map[string]any{"pos": pos(at, len(b.text))})
		}
	}
	request.commands(add)
	first := after + 1
	if m.blank() {
		first = after
	}
	if len(blocks) != 0 {
		p.changes = append(p.changes, craftagent.Change{Kind: "blocks_inserted", Target: target(first), Count: len(blocks)})
	}
	if request.set() {
		p.changes = append(p.changes, craftagent.Change{Kind: "page_set", Target: "page"})
	}
	p.stored = storedBlocks(first, blocks, request.pageParams)
	return p, nil
}

// spaceAfterTable is the space above the text that follows a table, in points.
const spaceAfterTable = 12

// The look of Word's own style Caption, in points.
const (
	captionSize  = 9
	captionSpace = 10
)

// maxStoredBytes bounds what the answer says about the inserted blocks.
const maxStoredBytes = 1 << 10

type storedList struct {
	First    int  `json:"first"`
	Items    int  `json:"items"`
	Numbered bool `json:"numbered,omitempty"`
}

type storedTable struct {
	Index   int `json:"index"`
	Rows    int `json:"rows"`
	Columns int `json:"columns"`
}

// storedBlocks tells the agent what the saved document holds from index first
// on. It names only what verifyBlocks compares with the result; a header row is
// not among that. What would be too long is counted instead.
func storedBlocks(first int, blocks []newBlock, page pageParams) json.RawMessage {
	var pages, pictures []int
	var lists []storedList
	var tables []storedTable
	styles := map[string]int{}
	for i, b := range blocks {
		at := first + i
		switch {
		case b.picture != "":
			pictures = append(pictures, at)
		case b.rows != nil:
			tables = append(tables, storedTable{Index: at, Rows: len(b.rows), Columns: len(b.rows[0])})
		case b.first:
			lists = append(lists, storedList{First: at, Items: 1, Numbered: b.list == "decimal"})
		case b.list != "":
			lists[len(lists)-1].Items++
		default:
			styles[b.style]++
		}
		if b.newPage {
			pages = append(pages, at)
		}
	}
	out := map[string]any{"checked": "Text, styles, alignment, page starts, lists, table cells and pictures match the saved document. No need to read it again."}
	if len(blocks) != 0 {
		last := first + len(blocks) - 1
		if blocks[len(blocks)-1].rows != nil {
			last++ // the empty paragraph Word keeps after a table
		}
		out["first"], out["last"] = first, last
	}
	if page.set() {
		out["page"] = map[string]bool{"header": page.Header != "", "footer": page.Footer != "", "number": page.Number != ""}
	}
	encode := func() json.RawMessage {
		raw, err := json.Marshal(out)
		if err != nil {
			return nil
		}
		return raw
	}
	for _, part := range []struct {
		name  string
		count int
		value any
	}{{"new_page", len(pages), pages}, {"styles", len(styles), styles}, {"lists", len(lists), lists}, {"tables", len(tables), tables}, {"pictures", len(pictures), pictures}} {
		if part.count == 0 {
			continue
		}
		out[part.name] = part.value
		// 80 bytes stay free for the counts of the parts still to come.
		if len(encode()) > maxStoredBytes-80 {
			delete(out, part.name)
			out[part.name+"_count"] = part.count
		}
	}
	return encode()
}

// verifyBlocks is the further rule of insert_blocks: the body is the base with
// exactly the blocks asked for at the place asked for, and the styles and lists
// the file had are all still there, unchanged.
func verifyBlocks(ctx context.Context, params json.RawMessage, base, candidate []byte) error {
	a, err := parseModel(base)
	if err != nil {
		return lostFidelity("base unreadable")
	}
	b, err := parseModel(candidate)
	if err != nil {
		return lostFidelity("result unreadable")
	}
	var request blocksParams
	after, want, err := request.decode(a, params)
	if err != nil {
		return err
	}
	if err := request.verify(a, b); err != nil {
		return err
	}
	if len(want) != 0 && want[len(want)-1].rows != nil {
		want = append(want, newBlock{style: "Normal"}) // Word keeps a paragraph after a table
	}
	var ab, bb []json.RawMessage
	if json.Unmarshal(a.top["body"], &ab) != nil || json.Unmarshal(b.top["body"], &bb) != nil {
		return lostFidelity("body unreadable")
	}
	from := after + 1
	if a.blank() && len(want) != 0 {
		ab, from = nil, 0
	}
	if len(bb) != len(ab)+len(want) {
		return lostFidelity("the number of blocks changed unexpectedly")
	}
	for i := range ab {
		j := i
		if i >= from {
			j += len(want)
		}
		if !equalJSON(ab[i], bb[j]) && !(i == after && sameButMark(ab[i], bb[j])) {
			return lostFidelity("the body changed beyond the inserted blocks")
		}
	}
	// Read again, with the right to: the result holds these files and no others.
	sources := make([]string, len(want))
	for k, w := range want {
		sources[k] = w.picture
	}
	pictures, err := craftagent.ReadPictures(ctx, sources)
	if err != nil {
		return err
	}
	media, err := newMedia(a, b, pictures)
	if err != nil {
		return err
	}
	list := -1
	for k, w := range want {
		num, problem := w.differs(b, bb[from+k])
		if problem == "" && w.picture != "" {
			problem = w.pictureDiffers(bb[from+k], pictures[k], media)
		}
		if problem != "" {
			return lostFidelity("inserted block " + strconv.Itoa(k) + ": " + problem)
		}
		// The items of one list share its numbering; the next list has its own.
		if w.list != "" && (w.first == (num == list)) {
			return lostFidelity("inserted block " + strconv.Itoa(k) + ": the list is not one list of its own")
		}
		list = num
	}
	return keptEntries(a, b, "styles", "numbering")
}

// sameButMark: two paragraphs that differ in their paragraph mark alone, which
// the engine may rewrite when a paragraph is added after it.
func sameButMark(a, b json.RawMessage) bool {
	var x, y map[string]json.RawMessage
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	delete(x, "mark")
	delete(y, "mark")
	for key := range union(x, y) {
		if !equalJSON(x[key], y[key]) {
			return false
		}
	}
	return true
}

// differs compares a block of the result with what was asked for; num is its
// list's number, or -1.
func (w newBlock) differs(m *model, raw json.RawMessage) (num int, problem string) {
	var got struct {
		block
		Props struct {
			Style     string `json:"style"`
			Align     string `json:"align"`
			NewPage   bool   `json:"pageBreakBefore"`
			Numbering *struct {
				Num int `json:"num"`
			} `json:"numbering"`
		} `json:"props"`
		Rows []struct {
			Cells []struct {
				Blocks []struct {
					block
					Props struct {
						Align string `json:"align"`
					} `json:"props"`
				} `json:"blocks"`
			} `json:"cells"`
		} `json:"rows"`
	}
	if json.Unmarshal(raw, &got) != nil {
		return -1, "unreadable"
	}
	if w.rows != nil {
		if got.Kind != "table" || len(got.Rows) != len(w.rows) {
			return -1, "not the table asked for"
		}
		for i, row := range w.rows {
			if len(got.Rows[i].Cells) != len(row) {
				return -1, "not the table asked for"
			}
			for j, cell := range row {
				c := got.Rows[i].Cells[j].Blocks
				if len(c) != 1 || c[0].Kind != "para" || c[0].Text != cell || len(c[0].Objects) > 0 {
					return -1, "a table cell differs"
				}
				if w.columns != nil && w.columns[j] != c[0].Props.Align && !(w.columns[j] == "left" && c[0].Props.Align == "") {
					return -1, "the alignment of a column differs"
				}
			}
		}
		return -1, ""
	}
	text, objects := w.text, 0
	if w.picture != "" {
		text, objects = "\ufffc", 1
	}
	switch {
	case got.Kind != "para" || got.Text != text || len(got.Objects) != objects:
		return -1, "the text differs"
	case got.Props.Align != w.align && !(w.align == "left" && got.Props.Align == ""):
		return -1, "the alignment differs"
	case got.Props.NewPage != w.newPage:
		return -1, "the page start differs"
	case (got.Props.Numbering != nil) != (w.list != ""):
		return -1, "the list differs"
	}
	if w.list == "" {
		if !m.isStyle(got.Props.Style, w.style) {
			return -1, "the style differs"
		}
		if w.look {
			runs, ok := got.formatSequence()
			var size float64
			if ok && len(runs) == 1 {
				size, _ = strconv.ParseFloat(fmt.Sprint(runs[0]["size"]), 64)
			}
			if size != captionSize || runs[0]["italic"] != true {
				return -1, "the look of the caption differs"
			}
		}
		return -1, ""
	}
	if format := m.listFormat(got.Props.Numbering.Num); format != w.list {
		return -1, "the kind of list differs"
	}
	return got.Props.Numbering.Num, ""
}

// isStyle: a paragraph's style id is the style named by name or id. No id is
// the default paragraph style.
func (m *model) isStyle(id, named string) bool {
	if id == "" {
		id = "Normal"
	}
	if strings.EqualFold(id, named) {
		return true
	}
	for _, s := range m.styleList {
		if s.ID == id {
			return strings.EqualFold(s.Name, named)
		}
	}
	return false
}

// listFormat is the number format of a list's first level.
func (m *model) listFormat(num int) string {
	var n struct {
		Abstracts []struct {
			ID     int `json:"id"`
			Levels []struct {
				Format string `json:"format"`
			} `json:"levels"`
		} `json:"abstracts"`
		Nums []struct {
			ID         int `json:"id"`
			AbstractID int `json:"abstractId"`
			Abstract   int `json:"abstract"`
		} `json:"nums"`
	}
	if json.Unmarshal(m.top["numbering"], &n) != nil {
		return ""
	}
	for _, x := range n.Nums {
		if x.ID != num {
			continue
		}
		for _, a := range n.Abstracts {
			if a.ID == max(x.Abstract, x.AbstractID) && len(a.Levels) > 0 {
				return a.Levels[0].Format
			}
		}
	}
	return ""
}

// keptEntries: in the native fields named, every list keeps its entries, in
// order and unchanged, and may only gain some; everything else is equal.
func keptEntries(a, b *model, fields ...string) error {
	for _, field := range fields {
		var x, y map[string]json.RawMessage
		if len(a.top[field]) == 0 && len(b.top[field]) == 0 {
			continue
		}
		if json.Unmarshal(a.top[field], &x) != nil || json.Unmarshal(b.top[field], &y) != nil {
			return lostFidelity(field + " unreadable")
		}
		for key := range union(x, y) {
			if equalJSON(x[key], y[key]) {
				continue
			}
			var old, now []json.RawMessage
			if json.Unmarshal(x[key], &old) != nil || json.Unmarshal(y[key], &now) != nil || len(now) < len(old) {
				return lostFidelity("the engine changed " + field)
			}
			for i := range old {
				if !equalJSON(old[i], now[i]) {
					return lostFidelity("the engine changed " + field)
				}
			}
		}
	}
	return nil
}

type style struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Hidden bool   `json:"hidden"`
}

// czechStyles are the names a Czech Word shows for the built-in styles a file
// stores in English.
var czechStyles = map[string]string{
	"normální": "Normal", "název": "Title", "podnadpis": "Subtitle", "podtitul": "Subtitle", "citát": "Quote",
	"bez mezer": "No Spacing", "odstavec se seznamem": "List Paragraph", "titulek": "Caption",
}

// styleName is the name to give the engine for a style the agent named: the
// document's own style first, then a built-in one by its Czech name.
func (m *model) styleName(named string) string {
	named = strings.TrimSpace(named)
	for _, s := range m.styleList {
		if s.ID == named || s.Name == named {
			return named
		}
	}
	for _, s := range m.styleList {
		if s.Kind == "paragraph" && (strings.EqualFold(s.ID, named) || strings.EqualFold(s.Name, named)) {
			return s.ID
		}
	}
	lower := strings.ToLower(named)
	if n, ok := strings.CutPrefix(lower, "nadpis "); ok && len(n) == 1 && n >= "1" && n <= "9" {
		return "Heading " + n
	}
	if english, ok := czechStyles[lower]; ok {
		return english
	}
	return named
}

// unknownStyle is the refusal for a style neither the document nor the engine
// has, or nil when every style named is the document's own.
func (m *model) unknownStyle(named []string) error {
	for _, n := range named {
		known := false
		for _, s := range m.styleList {
			known = known || s.Kind == "paragraph" && m.isStyle(s.ID, n)
		}
		if known {
			continue
		}
		var have []string
		for _, s := range m.styleList {
			if s.Kind == "paragraph" && !s.Hidden && len(have) < 40 {
				have = append(have, s.Name)
			}
		}
		return craftagent.Refuse(craftagent.ReasonInvalid, map[string]any{"problem": "this document has no paragraph style " + strconv.Quote(n), "styles": have})
	}
	return nil
}
