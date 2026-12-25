package sheetproof

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// facets of a cell format, compared one by one so that a change of one of them
// proves nothing else changed.
const (
	facetNumber = iota
	facetFont
	facetFill
	facetBorder
	facetAlign
	facetProtect
	facetStyle // the named cell style, and anything else
	facets
)

type format [facets]string

type cell struct {
	value   string // "" when empty; otherwise its kind and content
	formula *node
	first   ref    // the cell a shared formula is written in
	text    string // what a text cell shows, without its formatting
	format  int    // index into book.formats
	other   string
}

type row struct {
	attrs  string
	format int
	styled bool
	height string // ht and customHeight
}

type column struct {
	min, max int
	width    string // width, customWidth, bestFit
	chars    float64
	attrs    string
	format   int
}

type sheet struct {
	name, state string
	id          string // sheetId, the same as long as the sheet exists
	attrs       string
	part        *part
	cells       map[ref]*cell
	rows        map[int]*row
	cols        []column
	groups      []group
	rest        map[string][]*node // the other top-level elements, by name
	moved       map[ref]bool       // cells whose results may differ after lines came or went
}

// group is a formula that several cells share, or that fills them.
type group struct {
	area  Area
	first ref
	cells []ref // the cells of a shared formula
}

type ref struct{ col, row int }

func (r ref) String() string { return ColumnName(r.col) + strconv.Itoa(r.row) }

type book struct {
	*pkg
	main     *part
	styles   *part
	formats  []format
	looks    []look
	off      [][facets]bool // the parts of a format its xf says not to apply
	open     []bool         // formats of cells that a protected sheet lets a person change
	index    map[format]int
	xfs      []int // cellXfs index → formats
	named    []string
	sheets   []*sheet
	names    []definedName
	reserved map[*part]bool // the parts compared as something other than a tree
	copied   int            // see maxCopied
	above    map[int]int    // see lastFilled; for the rows being put in
}

type definedName struct {
	name, sheet, attrs, text string
}

// ColumnName is the letters of a 1-based column.
func ColumnName(n int) string {
	s := ""
	for ; n > 0; n = (n - 1) / 26 {
		s = string(rune('A'+(n-1)%26)) + s
	}
	return s
}

func parseRef(s string) (ref, bool) {
	i, col := 0, 0
	for ; i < len(s) && s[i] >= 'A' && s[i] <= 'Z'; i++ {
		if col = col*26 + int(s[i]-'A') + 1; col > 16384 {
			return ref{}, false
		}
	}
	n, err := strconv.Atoi(s[i:])
	if i == 0 || err != nil || n < 1 || n > 1048576 || s[i] == '0' || s[i] == '+' {
		return ref{}, false
	}
	return ref{col, n}, true
}

// Area is a rectangle of cells, 1-based and inclusive.
type Area struct{ Col1, Row1, Col2, Row2 int }

func (a Area) holds(r ref) bool {
	return r.col >= a.Col1 && r.col <= a.Col2 && r.row >= a.Row1 && r.row <= a.Row2
}

// ParseArea reads "B2" or "B2:C5".
func ParseArea(s string) (Area, bool) {
	from, to, two := strings.Cut(s, ":")
	a, ok := parseRef(from)
	b := a
	if two {
		var ok2 bool
		b, ok2 = parseRef(to)
		ok = ok && ok2
	}
	if !ok || b.col < a.col || b.row < a.row {
		return Area{}, false
	}
	return Area{a.col, a.row, b.col, b.row}, true
}

// plain writes a node as text: equal text is an equal element. It refuses an
// element that points to another part, which text cannot compare.
func plain(n *node) (string, error) {
	var b strings.Builder
	var walk func(*node) error
	walk = func(n *node) error {
		fmt.Fprintf(&b, "<%s %s", n.space, n.name)
		for _, a := range n.attrs {
			if a.space == nsRel {
				return errors.New("an unexpected reference")
			}
			fmt.Fprintf(&b, " %s:%s=%q", a.space, a.name, a.value)
		}
		fmt.Fprintf(&b, ">%q", n.text)
		for _, k := range n.kids {
			if err := walk(k); err != nil {
				return err
			}
		}
		b.WriteString("</>")
		return nil
	}
	if n == nil {
		return "", nil
	}
	err := walk(n)
	return b.String(), err
}

func attrsWithout(n *node, drop ...string) string {
	var b strings.Builder
next:
	for _, a := range n.attrs {
		if a.space == "" {
			for _, d := range drop {
				if a.name == d {
					continue next
				}
			}
		}
		fmt.Fprintf(&b, " %s:%s=%q", a.space, a.name, a.value)
	}
	return b.String()
}

func attrsOnly(n *node, keep ...string) string {
	var b strings.Builder
	for _, k := range keep {
		if v, ok := n.attr(k); ok {
			fmt.Fprintf(&b, " %s=%q", k, v)
		}
	}
	return b.String()
}

func readBook(ctx context.Context, file []byte) (*book, error) {
	p, err := open(ctx, file)
	if err != nil {
		return nil, err
	}
	return bookOf(p)
}

func bookOf(p *pkg) (*book, error) {
	var err error
	b := &book{pkg: p, index: map[format]int{}, reserved: map[*part]bool{}}
	if b.main, err = p.one(p.root, "officeDocument"); err != nil {
		return nil, err
	}
	if b.main == nil || b.main.doc == nil || !b.main.doc.is("workbook") {
		return nil, errors.New("no workbook")
	}
	if b.styles, err = p.one(b.main.rels, "styles"); err != nil {
		return nil, err
	}
	if err := b.readStyles(); err != nil {
		return nil, fmt.Errorf("styles: %w", err)
	}
	shared, err := p.one(b.main.rels, "sharedStrings")
	if err != nil {
		return nil, err
	}
	fonts := b.styles.doc.child("fonts").list()
	for _, p := range b.parts {
		if p.doc == nil || p == b.styles {
			continue
		}
		if err := b.nameFonts(p.doc, fonts); err != nil {
			return nil, fmt.Errorf("%s: %w", p.name, err)
		}
	}
	var strs, texts []string
	if shared != nil {
		b.reserved[shared] = true
		if !shared.doc.is("sst") || len(shared.rels) > 0 {
			return nil, errors.New("shared strings")
		}
		for _, k := range shared.doc.kids {
			if !k.is("si") {
				return nil, errors.New("shared strings")
			}
			s, err := richText(k)
			if err != nil {
				return nil, err
			}
			strs, texts = append(strs, s), append(texts, visible(k))
		}
	}
	seen, numbers := map[string]bool{}, map[string]bool{}
	for _, k := range b.main.doc.child("sheets").list() {
		s := &sheet{name: k.get("name"), state: k.get("state")}
		var id string
		for _, a := range k.attrs {
			if a.space == nsRel && a.name == "id" {
				id = a.value
			}
		}
		if n := k.get("sheetId"); n == "" || numbers[n] || attrsWithout(k, "name", "state", "sheetId") != " "+nsRel+":id="+strconv.Quote(id) {
			return nil, errors.New("sheets")
		} else {
			numbers[n], s.id = true, n
		}
		if s.state == "visible" {
			s.state = ""
		}
		r, ok := b.main.relOf[id]
		if !k.is("sheet") || !ok || r.external || s.name == "" || seen[strings.ToLower(s.name)] {
			return nil, errors.New("sheets")
		}
		if r.kind != relDoc+"worksheet" {
			return nil, errors.New("a sheet that is not a worksheet")
		}
		seen[strings.ToLower(s.name)] = true
		s.part = p.parts[r.target]
		if b.reserved[s.part] {
			return nil, errors.New("sheets")
		}
		b.reserved[s.part] = true
		if err := b.readSheet(s, strs, texts); err != nil {
			return nil, fmt.Errorf("sheet %q: %w", s.name, err)
		}
		b.sheets = append(b.sheets, s)
	}
	if len(b.sheets) == 0 {
		return nil, errors.New("sheets")
	}
	for _, k := range b.main.doc.child("definedNames").list() {
		if !k.is("definedName") || len(k.kids) > 0 {
			return nil, errors.New("defined names")
		}
		d := definedName{name: k.get("name"), text: k.text, attrs: attrsWithout(k, "name", "localSheetId")}
		if v, ok := k.attr("localSheetId"); ok {
			i, err := strconv.Atoi(v)
			if err != nil || i < 0 || i >= len(b.sheets) {
				return nil, errors.New("defined names")
			}
			d.sheet = b.sheets[i].name
		}
		b.names = append(b.names, d)
	}
	sort.SliceStable(b.names, func(i, j int) bool {
		return strings.ToLower(b.names[i].name)+"\x00"+b.names[i].sheet < strings.ToLower(b.names[j].name)+"\x00"+b.names[j].sheet
	})
	return b, nil
}

func (n *node) list() []*node {
	if n == nil {
		return nil
	}
	return n.kids
}

// richText is the content of a string item: the same for a shared string and a
// string in the cell.
func richText(n *node) (string, error) {
	if len(n.attrs) > 0 {
		return "", errors.New("string item")
	}
	var out strings.Builder
	out.WriteString("text")
	for _, k := range n.kids {
		s, err := plain(k)
		if err != nil {
			return "", err
		}
		out.WriteString(s)
	}
	return out.String(), nil
}

// visible is the text of a string item without its formatting and phonetics.
func visible(n *node) string {
	if n.is("t") {
		return n.text
	}
	var out strings.Builder
	for _, k := range n.kids {
		if !k.is("rPh") {
			out.WriteString(visible(k))
		}
	}
	return out.String()
}

// nameFonts puts the font itself where phonetics name one by its number.
func (b *book) nameFonts(n *node, fonts []*node) error {
	if n.is("phoneticPr") {
		for i := range n.attrs {
			if n.attrs[i].space != "" || n.attrs[i].name != "fontId" {
				continue
			}
			id, err := strconv.Atoi(n.attrs[i].value)
			if err != nil || id < 0 || id >= len(fonts) {
				return errors.New("a font that does not exist")
			}
			if n.attrs[i].value, err = plain(fonts[id]); err != nil {
				return err
			}
			if b.copied += len(n.attrs[i].value); b.copied > maxCopied {
				return ErrTooLarge
			}
		}
	}
	for _, k := range n.kids {
		if err := b.nameFonts(k, fonts); err != nil {
			return err
		}
	}
	return nil
}

func (b *book) readStyles() error {
	if b.styles == nil {
		return errors.New("missing")
	}
	b.reserved[b.styles] = true
	if len(b.styles.rels) > 0 || !b.styles.doc.is("styleSheet") {
		return errors.New("unexpected")
	}
	doc := b.styles.doc
	texts := func(list string) ([]string, error) {
		var out []string
		for _, k := range doc.child(list).list() {
			s, err := plain(k)
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		return out, nil
	}
	fonts, err := texts("fonts")
	if err != nil {
		return err
	}
	fills, err := texts("fills")
	if err != nil {
		return err
	}
	borders, err := texts("borders")
	if err != nil {
		return err
	}
	codes, numbers, extended := map[string]string{}, map[string]string{}, map[string]bool{}
	for _, k := range doc.child("numFmts").list() {
		id := k.get("numFmtId")
		if _, twice := codes[id]; twice || !k.is("numFmt") {
			return errors.New("number formats")
		}
		rest := *k
		rest.attrs = nil
		for _, a := range k.attrs {
			if a.space != "" || a.name != "numFmtId" {
				rest.attrs = append(rest.attrs, a)
			}
		}
		text, err := plain(&rest)
		if err != nil {
			return err
		}
		numbers[id] = k.get("formatCode")
		codes[id], extended[id] = "code:"+text, len(rest.attrs) != 1 || len(rest.kids) > 0
	}
	read := func(xf *node, base string) (format, error) {
		var f format
		if !xf.is("xf") {
			return f, errors.New("cell formats")
		}
		pick := func(list []string, name string) (string, error) {
			i, err := strconv.Atoi(xf.get(name))
			if v, ok := xf.attr(name); !ok {
				i, err = 0, nil
			} else if v != strconv.Itoa(i) {
				return "", errors.New("cell formats")
			}
			if err != nil || i < 0 || i >= len(list) {
				return "", errors.New("cell formats")
			}
			return list[i], nil
		}
		id := xf.get("numFmtId")
		if id == "" {
			id = "0"
		}
		code, ok := codes[id]
		if !ok {
			n, err := strconv.Atoi(id)
			if err != nil || n < 0 || n >= 164 {
				return f, errors.New("number format")
			}
			code = "built in " + id
		}
		var err1, err2, err3 error
		f[facetNumber] = code + attrsOnly(xf, "applyNumberFormat")
		f[facetFont], err1 = pick(fonts, "fontId")
		f[facetFill], err2 = pick(fills, "fillId")
		f[facetBorder], err3 = pick(borders, "borderId")
		if err := errors.Join(err1, err2, err3); err != nil {
			return f, err
		}
		f[facetFont] += attrsOnly(xf, "applyFont")
		f[facetFill] += attrsOnly(xf, "applyFill")
		f[facetBorder] += attrsOnly(xf, "applyBorder")
		f[facetAlign] = attrsOnly(xf, "applyAlignment")
		f[facetProtect] = attrsOnly(xf, "applyProtection")
		f[facetStyle] = base + attrsWithout(xf, "numFmtId", "fontId", "fillId", "borderId", "xfId",
			"applyNumberFormat", "applyFont", "applyFill", "applyBorder", "applyAlignment", "applyProtection")
		for _, k := range xf.kids {
			s, err := plain(k)
			if err != nil {
				return f, err
			}
			switch {
			case k.is("alignment"):
				f[facetAlign] += s
			case k.is("protection"):
				f[facetProtect] += s
			default:
				f[facetStyle] += s
			}
		}
		for _, s := range f {
			b.copied += len(s)
		}
		if b.copied > maxCopied {
			return f, ErrTooLarge
		}
		return f, nil
	}
	var bases []string
	var styles []*node
	for _, k := range doc.child("cellStyleXfs").list() {
		f, err := read(k, "")
		if err != nil {
			return err
		}
		styles = append(styles, k)
		bases = append(bases, strings.Join(f[:], "\x1f"))
	}
	styleOf := map[int]string{}
	for _, k := range doc.child("cellStyles").list() {
		i, err := strconv.Atoi(k.get("xfId"))
		if err != nil || i < 0 || i >= len(bases) || !k.is("cellStyle") || len(k.kids) > 0 {
			return errors.New("named styles")
		}
		s := attrsWithout(k, "xfId") + "\x1e" + bases[i]
		b.named = append(b.named, s)
		if b.copied += len(s) + len(styleOf[i]); b.copied > maxCopied {
			return ErrTooLarge
		}
		styleOf[i] += s
	}
	for _, k := range doc.child("cellXfs").list() {
		i := 0
		if v, ok := k.attr("xfId"); ok {
			if i, err = strconv.Atoi(v); err != nil {
				return errors.New("cell formats")
			}
		}
		base := ""
		if len(bases) > 0 {
			if i < 0 || i >= len(bases) {
				return errors.New("cell formats")
			}
			if b.copied += len(bases[i]) + len(styleOf[i]); b.copied > maxCopied {
				return ErrTooLarge
			}
			base = bases[i] + "\x1d" + styleOf[i]
		}
		f, err := read(k, base)
		if err != nil {
			return err
		}
		n, ok := b.index[f]
		if !ok {
			n = len(b.formats)
			b.index[f] = n
			b.formats = append(b.formats, f)
			id := k.get("numFmtId")
			if id == "" {
				id = "0"
			}
			at := func(list, name string) *node { // read checked the numbers
				i, _ := strconv.Atoi(k.get(name))
				return doc.child(list).kids[i]
			}
			l := look{number: "built in " + id, extended: extended[id], font: at("fonts", "fontId"), fill: at("fills", "fillId"), border: at("borders", "borderId"), align: k.child("alignment")}
			if code, ok := numbers[id]; ok {
				l.number = code
			}
			b.looks = append(b.looks, l)
			var style *node
			if len(styles) > 0 {
				style = styles[i]
			}
			b.open = append(b.open, unlocked(k, style))
			b.off = append(b.off, [facets]bool{facetNumber: !applied(k, "applyNumberFormat"), facetFont: !applied(k, "applyFont"), facetFill: !applied(k, "applyFill"),
				facetBorder: !applied(k, "applyBorder"), facetAlign: !applied(k, "applyAlignment")})
		}
		b.xfs = append(b.xfs, n)
	}
	if len(b.xfs) == 0 {
		return errors.New("cell formats")
	}
	return nil
}

func (b *book) xf(n *node, name string) (int, error) {
	v, ok := n.attr(name)
	if !ok {
		return b.xfs[0], nil
	}
	i, err := strconv.Atoi(v)
	if err != nil || i < 0 || i >= len(b.xfs) {
		return 0, errors.New("a format that does not exist")
	}
	return b.xfs[i], nil
}

// sheetDefaults are top-level elements that say what leaving them out says.
var sheetDefaults = map[string]string{
	"sheetFormatPr": `<` + nsMain + ` sheetFormatPr :defaultRowHeight="15">""</>`,
	"pageMargins":   `<` + nsMain + ` pageMargins :bottom="0.75" :footer="0.3" :header="0.3" :left="0.7" :right="0.7" :top="0.75">""</>`,
	"pageSetup":     `<` + nsMain + ` pageSetup :orientation="portrait">""</>`,
}

func (b *book) readSheet(s *sheet, strs, texts []string) error {
	doc := s.part.doc
	if !doc.is("worksheet") {
		return errors.New("not a worksheet")
	}
	s.attrs = attrsWithout(doc)
	s.cells, s.rows, s.rest = map[ref]*cell{}, map[int]*row{}, map[string][]*node{}
	var dimension string
	last := map[string]bool{}
	for _, k := range doc.kids {
		key := k.name
		if k.space != nsMain {
			key = k.space + " " + k.name
		}
		if last[key] && key != "conditionalFormatting" {
			return errors.New(key + " given twice")
		}
		last[key] = true
		switch key {
		case "dimension":
			dimension = k.get("ref")
		case "sheetData":
			if err := b.readRows(s, k, strs, texts); err != nil {
				return err
			}
		case "cols":
			if err := b.readCols(s, k); err != nil {
				return err
			}
		case "sheetFormatPr", "pageMargins", "pageSetup":
			if text, err := plain(k); err == nil && text == sheetDefaults[key] {
				continue
			}
			s.rest[key] = append(s.rest[key], k)
		case "sheetViews":
			for _, v := range k.kids {
				// The cursor in A1 is where it is when nothing says so.
				if len(v.kids) == 1 && v.kids[0].is("selection") && attrsWithout(v.kids[0]) == ` :activeCell="A1" :sqref="A1"` && len(v.kids[0].kids) == 0 {
					v.kids = nil
				}
			}
			if len(k.kids) == 1 && k.kids[0].is("sheetView") && len(k.kids[0].kids) == 0 && attrsWithout(k.kids[0]) == ` :workbookViewId="0"` {
				continue
			}
			s.rest[key] = append(s.rest[key], k)
		default:
			s.rest[key] = append(s.rest[key], k)
		}
	}
	if dimension != "" {
		area, ok := ParseArea(dimension)
		if !ok {
			return errors.New("dimension")
		}
		for r := range s.cells {
			if !area.holds(r) {
				return errors.New("the dimension leaves out " + r.String())
			}
		}
	}
	if err := s.readGroups(); err != nil {
		return err
	}
	b.dropBlank(s)
	return nil
}

// readGroups ties every cell of a shared formula to the cell that holds it.
func (s *sheet) readGroups() error {
	shared := map[string]int{}
	refs := make([]ref, 0, len(s.cells))
	for r, c := range s.cells {
		if c.formula == nil {
			continue
		}
		switch c.formula.get("t") {
		case "", "normal":
			continue
		case "shared":
			if _, ok := c.formula.attr("ref"); !ok {
				refs = append(refs, r)
				continue
			}
		}
		a, ok := ParseArea(c.formula.get("ref"))
		if !ok || !a.holds(r) {
			return errors.New(r.String() + ": a formula for no cells")
		}
		s.groups = append(s.groups, group{area: a, first: r})
		if c.formula.get("t") == "shared" {
			si := c.formula.get("si")
			if _, twice := shared[si]; twice || c.formula.text == "" {
				return errors.New(r.String() + ": a shared formula given twice")
			}
			shared[si] = len(s.groups) - 1
			s.groups[len(s.groups)-1].cells = []ref{r}
		}
	}
	for _, r := range refs {
		i, ok := shared[s.cells[r].formula.get("si")]
		if !ok || !s.groups[i].area.holds(r) {
			return errors.New(r.String() + ": a shared formula nobody holds")
		}
		s.cells[r].first = s.groups[i].first
		s.groups[i].cells = append(s.groups[i].cells, r)
	}
	return nil
}

// hidesRest: rows that the sheet does not list are hidden, so an empty one it
// lists is seen.
func (s *sheet) hidesRest() bool {
	v := strings.TrimSpace(s.part.doc.child("sheetFormatPr").get("zeroHeight"))
	return v != "" && v != "0" && v != "false"
}

func (b *book) readRows(s *sheet, data *node, strs, texts []string) error {
	rest := s.hidesRest()
	at := 0
	for _, k := range data.kids {
		if !k.is("row") {
			return errors.New("row")
		}
		at++
		if v, ok := k.attr("r"); ok {
			n, err := strconv.Atoi(v)
			if err != nil || n < at || n > 1048576 {
				return errors.New("row")
			}
			at = n
		}
		f, err := b.xf(k, "s")
		if err != nil {
			return err
		}
		r := &row{format: f, styled: k.get("customFormat") == "1" || k.get("customFormat") == "true",
			height: attrsOnly(k, "ht", "customHeight"), attrs: attrsWithout(k, "r", "spans", "s", "ht", "customHeight", "customFormat")}
		if rest {
			r.attrs += " listed"
		}
		if r.attrs != "" || r.height != "" || r.styled || r.format != b.xfs[0] {
			s.rows[at] = r
		}
		col := 0
		for _, c := range k.kids {
			if !c.is("c") {
				return errors.New("cell")
			}
			col++
			if v, ok := c.attr("r"); ok {
				p, ok := parseRef(v)
				if !ok || p.row != at || p.col < col {
					return errors.New("cell")
				}
				col = p.col
			}
			x, err := b.readCell(c, strs, texts)
			if err != nil {
				return fmt.Errorf("%s: %w", ref{col, at}, err)
			}
			s.cells[ref{col, at}] = x
		}
	}
	return nil
}

func (b *book) readCell(c *node, strs, texts []string) (*cell, error) {
	f, err := b.xf(c, "s")
	if err != nil {
		return nil, err
	}
	x := &cell{format: f, other: attrsWithout(c, "r", "s", "t")}
	kind := c.get("t")
	if kind == "" {
		kind = "n"
	}
	seen := map[string]bool{}
	for _, k := range c.kids {
		if seen[k.name] || k.space != nsMain {
			return nil, errors.New("cell content")
		}
		seen[k.name] = true
		switch k.name {
		case "f":
			x.formula = k
		case "v":
			if len(k.kids) > 0 || kind == "inlineStr" {
				return nil, errors.New("cell content")
			}
			if kind != "s" {
				x.value = kind + ":" + k.text
				if kind == "str" {
					x.text = k.text
				}
				continue
			}
			i, err := strconv.Atoi(k.text)
			if err != nil || i < 0 || i >= len(strs) {
				return nil, errors.New("a string that does not exist")
			}
			x.value, x.text = strs[i], texts[i]
		case "is":
			if kind != "inlineStr" {
				return nil, errors.New("cell content")
			}
			if x.value, err = richText(k); err != nil {
				return nil, err
			}
			x.text = visible(k)
		default:
			return nil, errors.New("cell content")
		}
	}
	return x, nil
}

func (b *book) readCols(s *sheet, cols *node) error {
	last := 0
	for _, k := range cols.kids {
		lo, err1 := strconv.Atoi(k.get("min"))
		hi, err2 := strconv.Atoi(k.get("max"))
		f, err := b.xf(k, "style")
		if err := errors.Join(err1, err2, err); err != nil {
			return err
		}
		if !k.is("col") || lo <= last || hi < lo || hi > 16384 || len(k.kids) > 0 {
			return errors.New("columns")
		}
		last = hi
		chars, _ := strconv.ParseFloat(k.get("width"), 64)
		s.cols = append(s.cols, column{min: lo, max: hi, format: f, chars: chars, width: attrsOnly(k, "width", "customWidth", "bestFit"),
			attrs: attrsWithout(k, "min", "max", "style", "width", "customWidth", "bestFit")})
	}
	return nil
}

func (s *sheet) col(n int) column {
	i := sort.Search(len(s.cols), func(i int) bool { return s.cols[i].max >= n })
	if i < len(s.cols) && s.cols[i].min <= n {
		c := s.cols[i]
		return c
	}
	return column{format: -1}
}

// dropBlank forgets cells that hold nothing and look like the place they are in.
func (b *book) dropBlank(s *sheet) {
	for r, c := range s.cells {
		if c.value != "" || c.formula != nil || c.other != "" || c.format != b.xfs[0] {
			continue
		}
		if row := s.rows[r.row]; row != nil && row.format != b.xfs[0] {
			continue
		}
		if f := s.col(r.col).format; f != -1 && f != b.xfs[0] {
			continue
		}
		delete(s.cells, r)
	}
}
