// Package sheetresults finds the formula results a workbook file does not hold,
// and writes calculated ones into it.
//
// Programs that write workbooks do not calculate them. They leave the result of
// a formula out, or store 0, and ask the reader to calculate the whole workbook
// when it opens (fullCalcOnLoad). An editor that trusts the stored results
// shows wrong totals after the first change.
package sheetresults

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Version is raised with every change that can turn an unreadable workbook, or a
// formula that counts as not calculated, into another answer. What was found out
// about a workbook by another version is found out again.
const Version = 3

// ErrUnreadable: the file is not a workbook this package can read.
var ErrUnreadable = errors.New("sheetresults: unreadable workbook")

// The namespaces of a worksheet: the usual one, and that of a file saved as
// "Strict Open XML".
const (
	mainNS   = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	strictNS = "http://purl.oclc.org/ooxml/spreadsheetml/main"
)

// Sheet is one worksheet and the cells whose results have to be calculated.
type Sheet struct {
	Name  string
	Cells []string // A1 addresses, in file order
}

// Report says what a workbook needs.
type Report struct {
	// Requested: the file asks for a full calculation, so no stored result counts.
	Requested bool
	// Formulas is the number of cells with a formula or a part of an array result.
	Formulas int
	// Missing is how many of them have no stored result.
	Missing int
	// Sheets lists the cells to calculate: all of them when Requested or Show, else the missing ones.
	Sheets []Sheet
	// Show: a person decided to edit the workbook although it calls functions the
	// engine does not know. The engine can only save it with the results it has
	// itself, so they are written: #NAME?, and whatever is made from that.
	Show bool
}

// Needed reports whether the stored results cannot be used as they are.
func (r Report) Needed() bool { return r.Missing > 0 || r.Requested && r.Formulas > 0 }

// Kind is the type of a result.
type Kind byte

const (
	Number Kind = iota + 1
	Text
	Bool
	Error
	// Unknown: the engine does not know a name in the formula, so it has no
	// result. The stored one is kept, and the formula counts as not calculated.
	Unknown
)

// Value is one calculated result. Text holds a text or an error such as #DIV/0!.
type Value struct {
	Kind   Kind
	Number float64
	Text   string
	Bool   bool
}

// Written says what Write did.
type Written struct {
	Changed int // results that differ from the stored ones, or had none
	// Kept lists the cells without a calculated result, for example
	// 'Plan 2027'!C5. They are left as they were, except by WriteShown.
	Kept []string
	// Unsaved lists those of them the engine answers #NAME? for while the file
	// holds something else. It cannot save the workbook until that is written.
	Unsaved []string
}

// Scan reads what the workbook needs. The caller has checked the archive's limits.
func Scan(file []byte) (Report, error) { return scan(file, false) }

// ScanToShow is Scan for a workbook a person decided to edit, see Report.Show.
func ScanToShow(file []byte) (Report, error) { return scan(file, true) }

func scan(file []byte, show bool) (Report, error) {
	book, err := openBook(file)
	if err != nil {
		return Report{}, err
	}
	out := Report{Requested: book.requested, Show: show}
	for _, sheet := range book.sheets {
		found := Sheet{Name: sheet.name}
		err := walk(sheet.part, io.Discard, func(ref string, c cellXML) (Value, bool) {
			out.Formulas++
			if !c.stored() {
				out.Missing++
			}
			if show || book.requested || !c.stored() {
				found.Cells = append(found.Cells, ref)
			}
			return Value{}, false
		}, nil)
		if err != nil {
			return Report{}, err
		}
		if len(found.Cells) > 0 {
			out.Sheets = append(out.Sheets, found)
		}
	}
	return out, nil
}

// Write returns the workbook with the results that result gives for the cells
// Scan lists. A cell without one keeps what it has. The request for a full
// calculation is removed only when every cell got its result. Nothing else in
// the file changes.
func Write(file []byte, result func(sheet, ref string) (Value, bool)) ([]byte, Written, error) {
	return write(file, result, nil, nil)
}

// WriteShown is Write for Report.Show. The cells shown names get what the engine
// has for them, #NAME? for Unknown, and still count as not calculated. So does
// every other cell without a result: it keeps the stored one, and where the file
// holds none it gets what the engine answered. An editor calculates such a cell
// itself and could not save the workbook with a result where there was none. The
// file then asks for a full calculation: another program calculates the cells
// again, and here they stay in doubt in every file saved from this one.
func WriteShown(file []byte, result, answer func(sheet, ref string) (Value, bool), shown func(sheet, ref string) bool) ([]byte, Written, error) {
	return write(file, result, answer, shown)
}

func write(file []byte, result, answer func(sheet, ref string) (Value, bool), shown func(sheet, ref string) bool) ([]byte, Written, error) {
	book, err := openBook(file)
	if err != nil {
		return nil, Written{}, err
	}
	var done Written
	asks := false
	changed := map[string][]byte{}
	for _, sheet := range book.sheets {
		var body bytes.Buffer
		before := done.Changed
		err := walk(sheet.part, &body, func(ref string, c cellXML) (Value, bool) {
			if shown != nil {
				v, ok := result(sheet.name, ref)
				if ok && shown(sheet.name, ref) {
					if v.Kind == Unknown {
						v = Value{Kind: Error, Text: "#NAME?"}
					}
					asks = true
					done.Kept = append(done.Kept, cellName(sheet.name, ref))
					return v, v.valid()
				}
				if !c.stored() && (!ok || !v.valid()) {
					if v, ok = answer(sheet.name, ref); ok && v.valid() {
						asks = true
						done.Kept = append(done.Kept, cellName(sheet.name, ref))
						return v, true
					}
				}
				if c.stored() && !book.requested && (!ok || !v.valid()) {
					done.Kept = append(done.Kept, cellName(sheet.name, ref))
				}
			}
			if c.stored() && !book.requested {
				return Value{}, false
			}
			v, ok := result(sheet.name, ref)
			if ok && v.Kind == Unknown && !c.unnamed() {
				done.Unsaved = append(done.Unsaved, cellName(sheet.name, ref))
			}
			if !ok || !v.valid() {
				done.Kept = append(done.Kept, cellName(sheet.name, ref))
				return Value{}, false
			}
			return v, true
		}, &done.Changed)
		if err != nil {
			return nil, Written{}, err
		}
		if done.Changed != before {
			changed[sheet.part.Name] = body.Bytes()
		}
	}
	if book.requested && len(done.Kept) == 0 {
		body, err := book.withoutRequest()
		if err != nil {
			return nil, Written{}, err
		}
		changed[book.part.Name] = body
	} else if !book.requested && asks {
		body, err := book.withRequest()
		if err != nil {
			return nil, Written{}, err
		}
		changed[book.part.Name] = body
	}
	if len(changed) == 0 {
		return file, done, nil
	}
	out, err := book.with(changed)
	if err != nil {
		return nil, Written{}, err
	}
	return out, done, nil
}

// RequestCalculation returns the workbook asking for a full calculation when it
// opens, so that no program takes its stored results for the final ones.
// Nothing else in the file changes.
func RequestCalculation(file []byte) ([]byte, error) {
	book, err := openBook(file)
	if err != nil || book.requested {
		return file, err
	}
	body, err := book.withRequest()
	if err != nil {
		return nil, err
	}
	return book.with(map[string][]byte{book.part.Name: body})
}

// with is the file with other content in some of its parts.
func (b *book) with(changed map[string][]byte) ([]byte, error) {
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, part := range b.archive.File {
		body, ok := changed[part.Name]
		if !ok {
			if err := zw.Copy(part); err != nil {
				return nil, err
			}
			continue
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: part.Name, Method: zip.Deflate, Modified: part.Modified})
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(body); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (v Value) valid() bool {
	switch v.Kind {
	case Number:
		return !math.IsNaN(v.Number) && !math.IsInf(v.Number, 0)
	case Error:
		return strings.HasPrefix(v.Text, "#")
	case Text, Bool:
		return true
	}
	return false
}

// cell is the value as a cell holds it: its type and its text.
func (v Value) cell() (kind, text string) {
	switch v.Kind {
	case Text:
		return "str", v.Text
	case Error:
		return "e", v.Text
	case Bool:
		if v.Bool {
			return "b", "1"
		}
		return "b", "0"
	}
	return "", strconv.FormatFloat(v.Number, 'g', -1, 64)
}

type bookSheet struct {
	name string
	part *zip.File
	// index is its place among all sheets, those without cells too.
	index int
}

type book struct {
	archive   *zip.Reader
	part      *zip.File
	body      []byte
	requested bool
	calc      [2]int64 // the calcPr tag in body
	calcAt    int64    // where one belongs when there is none
	sheets    []bookSheet
	names     []definedName
}

func openBook(file []byte) (*book, error) {
	archive, err := zip.NewReader(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		return nil, ErrUnreadable
	}
	parts := make(map[string]*zip.File, len(archive.File))
	for _, part := range archive.File {
		if parts[part.Name] != nil {
			return nil, ErrUnreadable
		}
		parts[part.Name] = part
	}
	out := &book{archive: archive, part: parts["xl/workbook.xml"]}
	if parts["_rels/.rels"] != nil {
		main, err := relations(parts["_rels/.rels"], "")
		if err != nil {
			return nil, err
		}
		for _, r := range main {
			if strings.HasSuffix(r.kind, "/officeDocument") {
				out.part = parts[r.target]
			}
		}
	}
	if out.part == nil {
		return nil, ErrUnreadable
	}
	dir, base := path.Split(out.part.Name)
	targets, err := relations(parts[dir+"_rels/"+base+".rels"], dir)
	if err != nil {
		return nil, err
	}
	if out.body, err = read(out.part); err != nil {
		return nil, err
	}
	d, index := xml.NewDecoder(bytes.NewReader(out.body)), -1
	for {
		from := d.InputOffset()
		token, err := d.Token()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, ErrUnreadable
		}
		if end, ok := token.(xml.EndElement); ok && beforeCalc[end.Name.Local] {
			out.calcAt = d.InputOffset()
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "calcPr":
			on := attribute(start, "fullCalcOnLoad")
			out.requested, out.calc = on == "1" || on == "true", [2]int64{from, d.InputOffset()}
		case "definedName":
			name, err := readName(d, start)
			if err != nil {
				return nil, err
			}
			out.names = append(out.names, name)
		case "sheet":
			index++
			for _, a := range start.Attr {
				// The relationship id is the only attribute named id with a namespace.
				if a.Name.Local != "id" || a.Name.Space == "" {
					continue
				}
				r, ok := targets[a.Value]
				if !ok {
					return nil, ErrUnreadable
				}
				if !strings.HasSuffix(r.kind, "/worksheet") {
					continue // a chart or macro sheet has no cells
				}
				part := parts[r.target]
				if part == nil {
					return nil, ErrUnreadable
				}
				out.sheets = append(out.sheets, bookSheet{attribute(start, "name"), part, index})
			}
		}
	}
}

func (b *book) withoutRequest() ([]byte, error) {
	tag, ok := withoutAttribute(b.body[b.calc[0]:b.calc[1]], "fullCalcOnLoad")
	if !ok {
		return nil, ErrUnreadable
	}
	return bytes.Join([][]byte{b.body[:b.calc[0]], tag, b.body[b.calc[1]:]}, nil), nil
}

// beforeCalc are the parts of a workbook that come before calcPr.
var beforeCalc = map[string]bool{"sheets": true, "functionGroups": true, "externalReferences": true, "definedNames": true}

func (b *book) withRequest() ([]byte, error) {
	from, to := b.calc[0], b.calc[1]
	var tag []byte
	if to == 0 {
		from, to = b.calcAt, b.calcAt
		name := b.body[:from]
		name = name[bytes.LastIndexByte(name, '<')+1:]
		prefix := ""
		if i := bytes.IndexAny(name, ": \t\r\n>"); i >= 0 && name[i] == ':' {
			prefix = string(bytes.TrimPrefix(name[:i+1], []byte("/")))
		}
		tag = fmt.Appendf(nil, `<%scalcPr fullCalcOnLoad="1"/>`, prefix)
	} else {
		tag = b.body[from:to]
		if rest, ok := withoutAttribute(tag, "fullCalcOnLoad"); ok {
			tag = rest
		}
		end := []byte(">")
		if bytes.HasSuffix(tag, []byte("/>")) {
			end = []byte("/>")
		}
		tag = append(bytes.TrimRight(bytes.TrimSuffix(bytes.Clone(tag), end), " \t\r\n"), ` fullCalcOnLoad="1"`...)
		tag = append(tag, end...)
	}
	if to == 0 {
		return nil, ErrUnreadable
	}
	return bytes.Join([][]byte{b.body[:from], tag, b.body[to:]}, nil), nil
}

type relation struct{ kind, target string }

func relations(part *zip.File, dir string) (map[string]relation, error) {
	if part == nil {
		return nil, ErrUnreadable
	}
	body, err := read(part)
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			ID     string `xml:"Id,attr"`
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	if xml.Unmarshal(body, &list) != nil {
		return nil, ErrUnreadable
	}
	out := make(map[string]relation, len(list.Items))
	for _, item := range list.Items {
		target := item.Target
		if strings.HasPrefix(target, "/") {
			target = target[1:]
		} else {
			target = path.Join(dir, target)
		}
		out[item.ID] = relation{item.Type, target}
	}
	return out, nil
}

func read(part *zip.File) ([]byte, error) {
	r, err := part.Open()
	if err != nil {
		return nil, ErrUnreadable
	}
	defer r.Close()
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, ErrUnreadable
	}
	return body, nil
}

func attribute(el xml.StartElement, name string) string {
	for _, a := range el.Attr {
		if a.Name.Space == "" && a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// walk copies a worksheet to out and asks result for every cell that holds the
// result of a formula. changed counts the results that are not what the cell
// had.
func walk(part *zip.File, out io.Writer, result func(ref string, c cellXML) (Value, bool), changed *int) error {
	body, err := read(part)
	if err != nil {
		return err
	}
	d := xml.NewDecoder(bytes.NewReader(body))
	var copied int64
	var arrays arrayAreas
	row, column, root := 0, 0, ""
	for {
		from := d.InputOffset()
		token, err := d.Token()
		if err == io.EOF && root != "" {
			_, err = out.Write(body[copied:])
			return err
		}
		if err != nil {
			return ErrUnreadable
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if root == "" {
			// Cells in a namespace nobody knows must not pass for a sheet without formulas.
			if root = start.Name.Space; start.Name.Local != "worksheet" || root != mainNS && root != strictNS {
				return ErrUnreadable
			}
			continue
		}
		if start.Name.Space != root {
			continue
		}
		switch start.Name.Local {
		case "row":
			last := row
			row, column = row+1, 0
			if n, err := strconv.Atoi(attribute(start, "r")); err == nil {
				row = n
			}
			if row <= last {
				return ErrUnreadable
			}
		case "c":
			column++
			if ref := attribute(start, "r"); ref != "" {
				at := 0
				if column, at, ok = position(ref); !ok || at != row {
					return ErrUnreadable
				}
			}
			c, err := readCell(d, start, from)
			if err != nil {
				return err
			}
			if c.array != "" {
				a, ok := parseArea(c.array)
				if !ok || !arrays.add(a, row) {
					return ErrUnreadable
				}
			}
			if !c.formula && !arrays.cover(column, row) {
				continue
			}
			v, ok := result(address(column, row), c)
			if !ok {
				continue
			}
			kind, text := v.cell()
			if kind == c.kind && text == c.value || kind == "" && c.sameNumber(v.Number) {
				continue
			}
			*changed++
			cell, err := c.with(body, kind, text)
			if err != nil {
				return err
			}
			if _, err := out.Write(body[copied:from]); err != nil {
				return err
			}
			if _, err := out.Write(cell); err != nil {
				return err
			}
			copied = c.end
		}
	}
}

// cellXML is a cell and where its pieces are in the worksheet.
type cellXML struct {
	kind, value          string
	formula              bool
	formulaTag           xml.StartElement
	text                 string // the formula, empty for a copy of a shared one
	array                string // the range of an array formula
	start, inner, end    int64  // the cell, the end of its opening tag, the end of the cell
	formulaEnd           int64
	valueStart, valueEnd int64 // both 0 without a value element
}

func readCell(d *xml.Decoder, el xml.StartElement, from int64) (cellXML, error) {
	c := cellXML{kind: attribute(el, "t"), start: from, inner: d.InputOffset()}
	if c.kind == "n" {
		c.kind = ""
	}
	for {
		at := d.InputOffset()
		token, err := d.Token()
		if err != nil {
			return c, ErrUnreadable
		}
		switch token := token.(type) {
		case xml.EndElement:
			c.end = d.InputOffset()
			return c, nil
		case xml.StartElement:
			switch token.Name.Local {
			case "f":
				c.formula = true
				if attribute(token, "t") == "array" {
					c.array = attribute(token, "ref")
				}
				if c.formulaTag = token; d.DecodeElement(&c.text, &token) != nil {
					return c, ErrUnreadable
				}
				c.formulaEnd = d.InputOffset()
			case "v":
				if d.DecodeElement(&c.value, &token) != nil {
					return c, ErrUnreadable
				}
				c.valueStart, c.valueEnd = at, d.InputOffset()
			default:
				if d.Skip() != nil {
					return c, ErrUnreadable
				}
			}
		}
	}
}

// stored reports whether the cell has a result. An empty text is one.
func (c cellXML) stored() bool { return c.value != "" || c.kind == "str" && c.formula }

func (c cellXML) sameNumber(n float64) bool {
	if c.kind != "" {
		return false
	}
	old, err := strconv.ParseFloat(strings.TrimSpace(c.value), 64)
	return err == nil && old == n
}

// with returns the cell with another result. Its style, formula and any other
// content keep their bytes.
func (c cellXML) with(body []byte, kind, text string) ([]byte, error) {
	open := body[c.start:c.inner]
	if c.inner == c.end || bytes.HasSuffix(open, []byte("/>")) {
		// A part of an array result without a value yet.
		open = append(bytes.Clone(bytes.TrimRight(bytes.TrimSuffix(open, []byte("/>")), " ")), '>')
	}
	name := open[1:]
	if i := bytes.IndexAny(name, " \t\r\n>"); i > 0 {
		name = name[:i]
	}
	if tag, ok := withoutAttribute(open, "t"); ok {
		open = tag
	}
	if kind != "" {
		open = fmt.Appendf(bytes.TrimSuffix(bytes.Clone(open), []byte(">")), ` t="%s">`, kind)
	}
	prefix := ""
	if i := bytes.IndexByte(name, ':'); i >= 0 {
		prefix = string(name[:i+1])
	}
	var out bytes.Buffer
	out.Write(open)
	before, after := c.valueStart, c.valueEnd
	if after == 0 {
		before = max(c.formulaEnd, c.inner)
		after = before
	}
	if before > c.inner {
		out.Write(body[c.inner:before])
	}
	fmt.Fprintf(&out, "<%sv>", prefix)
	if err := xml.EscapeText(&out, []byte(text)); err != nil {
		return nil, err
	}
	fmt.Fprintf(&out, "</%sv>", prefix)
	if rest := body[after:c.end]; after < c.end && len(rest) > 0 {
		out.Write(rest)
	} else {
		fmt.Fprintf(&out, "</%s>", name)
	}
	return out.Bytes(), nil
}

// withoutAttribute removes an attribute without a namespace from a raw tag.
func withoutAttribute(tag []byte, name string) ([]byte, bool) {
	var quote byte
	for i := 0; i < len(tag); i++ {
		switch b := tag[i]; {
		case quote != 0:
			if b == quote {
				quote = 0
			}
		case b == '"' || b == '\'':
			quote = b
		case b == ' ' || b == '\t' || b == '\r' || b == '\n':
			rest := bytes.TrimLeft(tag[i:], " \t\r\n")
			if !bytes.HasPrefix(rest, []byte(name)) {
				continue
			}
			value := bytes.TrimLeft(rest[len(name):], " \t\r\n")
			if len(value) == 0 || value[0] != '=' {
				continue
			}
			value = bytes.TrimLeft(value[1:], " \t\r\n")
			if len(value) == 0 {
				return nil, false
			}
			end := bytes.IndexByte(value[1:], value[0])
			if end < 0 {
				return nil, false
			}
			return append(bytes.Clone(tag[:i]), value[end+2:]...), true
		}
	}
	return nil, false
}

type area struct{ left, top, right, bottom int }

func parseArea(s string) (area, bool) {
	from, to, two := strings.Cut(s, ":")
	if !two {
		to = from
	}
	left, top, ok := position(from)
	right, bottom, ok2 := position(to)
	return area{left, top, right, bottom}, ok && ok2
}

// arrayAreas holds the ranges of array formulas that reach the current row,
// ordered by column. They cannot overlap, so one search answers for a cell
// however many arrays a file has.
type arrayAreas []area

// after is the index of the first area that starts right of the column.
func (l arrayAreas) after(column int) int {
	return sort.Search(len(l), func(i int) bool { return l[i].left > column })
}

func (l arrayAreas) cover(column, row int) bool {
	i := l.after(column) - 1
	return i >= 0 && column <= l[i].right && row >= l[i].top && row <= l[i].bottom
}

// add reports false for an area that is not one, or that overlaps another.
func (l *arrayAreas) add(a area, row int) bool {
	if a.right < a.left || a.bottom < a.top || a.top != row {
		return false
	}
	from := l.after(a.left)
	if from > 0 && (*l)[from-1].right >= a.left {
		from--
	}
	to := from
	for ; to < len(*l) && (*l)[to].left <= a.right; to++ {
		if (*l)[to].bottom >= row {
			return false
		}
	}
	*l = slices.Replace(*l, from, to, a)
	return true
}

// position reads an address such as AB12.
func position(ref string) (column, row int, ok bool) {
	i := 0
	for ; i < len(ref) && i < 4 && ref[i] >= 'A' && ref[i] <= 'Z'; i++ {
		column = column*26 + int(ref[i]-'A') + 1
	}
	row, err := strconv.Atoi(ref[i:])
	return column, row, err == nil && row > 0 && row <= 1<<20 && column > 0 && column <= 1<<14
}

func address(column, row int) string {
	var letters []byte
	for ; column > 0; column = (column - 1) / 26 {
		letters = append([]byte{byte('A' + (column-1)%26)}, letters...)
	}
	return string(letters) + strconv.Itoa(row)
}

// Block is a range that holds some of a sheet's cells.
type Block struct {
	Ref       string
	Left, Top int
}

// Blocks groups cells, given in file order, into ranges of at most limit cells.
func Blocks(cells []string, limit int) []Block {
	var out []Block
	var a area
	for i, ref := range cells {
		column, row, ok := position(ref)
		if !ok {
			continue
		}
		grown := area{min(a.left, column), min(a.top, row), max(a.right, column), max(a.bottom, row)}
		if i == 0 || a == (area{}) {
			grown = area{column, row, column, row}
		} else if (grown.right-grown.left+1)*(grown.bottom-grown.top+1) > limit {
			out = append(out, a.block())
			grown = area{column, row, column, row}
		}
		a = grown
	}
	if a != (area{}) {
		out = append(out, a.block())
	}
	return out
}

func (a area) block() Block {
	ref := address(a.left, a.top)
	if a.right != a.left || a.bottom != a.top {
		ref += ":" + address(a.right, a.bottom)
	}
	return Block{ref, a.left, a.top}
}

// cellName is a cell as a formula on another sheet would write it.
func cellName(sheet, ref string) string {
	for i, r := range sheet {
		if r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return "'" + strings.ReplaceAll(sheet, "'", "''") + "'!" + ref
	}
	return sheet + "!" + ref
}

// Address is the A1 address of a cell; both numbers start at 1.
func Address(column, row int) string { return address(column, row) }
