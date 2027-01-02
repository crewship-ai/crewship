// Package contentpreview prepares the small data a browser draws as a preview
// of stored content. Its input is untrusted: every reader is bounded in size
// and stops when the job's context ends.
package contentpreview

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

// SheetRenderer names this renderer and its version. A change of what it
// produces needs a new number, so that older rows are made again.
const SheetRenderer = "sheet/2"

const (
	// MaxSource is the largest file a preview is made from.
	MaxSource = 20 << 20
	// MaxBody is the largest prepared preview, as JSON.
	MaxBody = 64 << 10

	sheetRows     = 12
	sheetColumns  = 6
	sheetCellText = 80       // characters
	sheetPart     = 16 << 20 // the worksheet and the shared strings
	stylesPart    = 4 << 20
	formatLength  = 255     // of one number format
	bookPart      = 1 << 20 // the workbook's own list of sheets, and its links
)

var (
	// ErrUnsupported: a valid file this renderer has no preview for.
	ErrUnsupported = errors.New("contentpreview: no preview for this content")
	// ErrTooLarge: the file exceeds a preview or archive limit.
	ErrTooLarge = errors.New("contentpreview: content exceeds a preview limit")
	// ErrInvalid: the file is damaged or is not what it says.
	ErrInvalid = errors.New("contentpreview: unreadable content")
)

// Sheet is the top left corner of a workbook's first visible worksheet. Every
// cell is text as its number format shows it, in English and with a decimal
// point. A formula shows the value saved with the file, or its own text when the
// file has none: programs that write workbooks often leave it out.
type Sheet struct {
	Sheet     string     `json:"sheet"`
	Rows      [][]string `json:"rows"`
	Truncated bool       `json:"truncated"`
}

// RenderSheet returns the JSON of a Sheet for an xlsx or xlsm file. It opens
// no external link and calculates nothing.
func RenderSheet(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) > MaxSource {
		return nil, ErrTooLarge
	}
	// All reads, the archive check's included, go through this reader, so the
	// job's deadline reaches into them.
	source := contextReader{ctx, bytes.NewReader(data)}
	out, err := renderSheet(source, int64(len(data)))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	if len(body) > MaxBody {
		return nil, ErrTooLarge
	}
	return body, nil
}

type contextReader struct {
	ctx context.Context
	r   io.ReaderAt
}

func (c contextReader) ReadAt(p []byte, off int64) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.ReadAt(p, off)
}

func renderSheet(source io.ReaderAt, size int64) (*Sheet, error) {
	// Only the parts of the first sheet are read below, each with its own limit.
	if _, err := craftsession.CheckArchiveAt(source, size, craftsession.ArchiveLimits{DirectoryOnly: true}); err != nil {
		if errors.Is(err, craftsession.ErrTooLarge) {
			return nil, ErrTooLarge
		}
		return nil, ErrInvalid
	}
	zr, err := zip.NewReader(source, size)
	if err != nil {
		return nil, ErrInvalid
	}
	parts := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		parts[f.Name] = f
	}
	book, err := openWorkbook(parts)
	if err != nil {
		return nil, err
	}
	cells, truncated, err := readCells(book.sheet)
	if err != nil {
		return nil, err
	}
	if err := resolveSharedStrings(book.shared, cells); err != nil {
		return nil, err
	}
	formats := readFormats(book.styles, cells)
	rows := make([][]string, 0, sheetRows)
	height := 0
	for r := range cells {
		row := make([]string, sheetColumns)
		for c := range cells[r] {
			if row[c] = cells[r][c].display(formats, book.date1904); row[c] != "" {
				height = r + 1
			}
		}
		rows = append(rows, row)
	}
	if height == 0 {
		// A grid of empty cells would look like an empty workbook.
		return nil, ErrUnsupported
	}
	return &Sheet{Sheet: clip(book.name, 31), Rows: rows[:height], Truncated: truncated}, nil
}

type workbookParts struct {
	name                  string
	sheet, shared, styles *zip.File // shared and styles may be missing
	date1904              bool      // days are counted from 1904, not 1900
}

// openWorkbook finds the first worksheet a person sees when the workbook
// opens, and the parts its cells refer to.
func openWorkbook(parts map[string]*zip.File) (out workbookParts, err error) {
	var workbook struct {
		Properties struct {
			Date1904 string `xml:"date1904,attr"`
		} `xml:"workbookPr"`
		Sheets []struct {
			Name  string     `xml:"name,attr"`
			State string     `xml:"state,attr"`
			Attrs []xml.Attr `xml:",any,attr"`
		} `xml:"sheets>sheet"`
	}
	var links struct {
		Items []struct {
			ID     string `xml:"Id,attr"`
			Type   string `xml:"Type,attr"`
			Target string `xml:"Target,attr"`
			Mode   string `xml:"TargetMode,attr"`
		} `xml:"Relationship"`
	}
	if err = decodePart(parts["xl/workbook.xml"], bookPart, &workbook); err != nil {
		return out, err
	}
	if err = decodePart(parts["xl/_rels/workbook.xml.rels"], bookPart, &links); err != nil {
		return out, err
	}
	out.date1904 = workbook.Properties.Date1904 == "1" || workbook.Properties.Date1904 == "true"
	worksheets := map[string]*zip.File{}
	for _, link := range links.Items {
		if strings.EqualFold(link.Mode, "External") {
			continue
		}
		target := path.Join("xl", link.Target)
		if strings.HasPrefix(link.Target, "/") {
			target = strings.TrimPrefix(path.Clean(link.Target), "/")
		}
		// The transitional and the strict format differ only in the prefix.
		switch {
		case strings.HasSuffix(link.Type, "/worksheet"):
			worksheets[link.ID] = parts[target]
		case strings.HasSuffix(link.Type, "/sharedStrings"):
			out.shared = parts[target]
		case strings.HasSuffix(link.Type, "/styles"):
			out.styles = parts[target]
		}
	}
	for _, s := range workbook.Sheets {
		if s.State != "" && s.State != "visible" {
			continue
		}
		for _, a := range s.Attrs {
			if a.Name.Local == "id" && a.Name.Space != "" && worksheets[a.Value] != nil {
				out.name, out.sheet = s.Name, worksheets[a.Value]
				return out, nil
			}
		}
	}
	return out, ErrUnsupported
}

type cell struct {
	kind, value string
	shared      int // index into the shared strings, or -1
	style       int // index into the cell formats of the styles part
}

type grid [sheetRows][sheetColumns]cell

// readCells reads the corner and stops at the first row below it, so a long
// sheet costs no more than a short one.
func readCells(f *zip.File) (*grid, bool, error) {
	d, part, err := openPart(f, sheetPart)
	if err != nil {
		return nil, false, err
	}
	defer part.rc.Close()
	var out grid
	for r := range out {
		for c := range out[r] {
			out[r][c].shared = -1
		}
	}
	truncated := false
	row, column := 0, 0
	for {
		token, err := d.Token()
		if err == io.EOF {
			return &out, truncated, nil
		}
		if err != nil {
			return nil, false, part.fail()
		}
		if end, ok := token.(xml.EndElement); ok && end.Name.Local == "sheetData" {
			return &out, truncated, nil
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch start.Name.Local {
		case "row":
			row, column = row+1, 0
			if n, err := strconv.Atoi(attribute(start, "r")); err == nil && n > 0 {
				row = n
			}
		case "c":
			column++
			if n, ok := columnOf(attribute(start, "r")); ok {
				column = n
			}
			var stored struct {
				Value   cellText  `xml:"v"`
				Inline  richText  `xml:"is"`
				Formula *cellText `xml:"f"`
			}
			if err := d.DecodeElement(&stored, &start); err != nil {
				return nil, false, part.fail()
			}
			value := cell{kind: attribute(start, "t"), shared: -1}
			if value.kind == "inlineStr" {
				value.value = stored.Inline.text()
			} else {
				value.value = string(stored.Value)
			}
			// An empty text ("str") is a result of its own.
			if value.value == "" && stored.Formula != nil && value.kind != "str" {
				value.kind, value.value = "str", "="+string(*stored.Formula)
				if value.value == "=" {
					value.value = "=…" // the text is with another cell of the same formula
				}
			}
			if value.value == "" {
				continue // only a format
			}
			if row > sheetRows {
				return &out, true, nil
			}
			if row < 1 || column < 1 {
				return nil, false, ErrInvalid
			}
			if column > sheetColumns {
				truncated = true
				continue
			}
			value.style, _ = strconv.Atoi(attribute(start, "s"))
			if value.kind == "s" {
				index, err := strconv.Atoi(strings.TrimSpace(value.value))
				if err != nil || index < 0 {
					return nil, false, ErrInvalid
				}
				value.shared = index
			}
			out[row-1][column-1] = value
		}
	}
}

// keptText is how much of one text is kept: enough for clip to see that more
// was there.
const keptText = 8*sheetCellText*utf8.UTFMax + utf8.UTFMax

// cellText is the start of an element's own text. The decoder would first join
// all of it, however many pieces it comes in.
type cellText string

func (t *cellText) UnmarshalXML(d *xml.Decoder, _ xml.StartElement) error {
	var kept []byte
	for {
		token, err := d.Token()
		if err != nil {
			return err
		}
		switch token := token.(type) {
		case xml.CharData:
			kept = append(kept, token[:min(len(token), keptText-len(kept))]...)
		case xml.StartElement:
			if err := d.Skip(); err != nil {
				return err
			}
		case xml.EndElement:
			*t = cellText(kept)
			return nil
		}
	}
}

// richText is a string item: plain text, or runs with formatting. Phonetic
// hints (rPh) are not part of the text.
type richText struct {
	Text cellText `xml:"t"`
	Runs textRuns `xml:"r"`
}

func (t richText) text() string { return string(t.Text) + string(t.Runs) }

// textRuns joins the text of all runs of one string, as far as a cell can show
// it, instead of keeping every run.
type textRuns []byte

// UnmarshalXML adds one run; the decoder calls it for each of them.
func (t *textRuns) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var run struct {
		Text cellText `xml:"t"`
	}
	if err := d.DecodeElement(&run, &start); err != nil {
		return err
	}
	*t = append(*t, run.Text[:min(len(run.Text), keptText-len(*t))]...)
	return nil
}

// resolveSharedStrings reads the shared strings only as far as the last one
// the corner uses.
func resolveSharedStrings(f *zip.File, cells *grid) error {
	wanted := map[int][]*cell{}
	for r := range cells {
		for c := range cells[r] {
			if at := &cells[r][c]; at.shared >= 0 {
				wanted[at.shared] = append(wanted[at.shared], at)
			}
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	if f == nil {
		return ErrInvalid
	}
	d, part, err := openPart(f, sheetPart)
	if err != nil {
		return err
	}
	defer part.rc.Close()
	for index := 0; len(wanted) > 0; {
		token, err := d.Token()
		if err != nil {
			// The end of the part too: a cell names a string that is not there.
			return part.fail()
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "si" {
			continue
		}
		if users := wanted[index]; users != nil {
			var item richText
			if err := d.DecodeElement(&item, &start); err != nil {
				return part.fail()
			}
			text := item.text()
			for _, at := range users {
				at.value = text
			}
			delete(wanted, index)
		} else if err := d.Skip(); err != nil {
			return part.fail()
		}
		index++
	}
	return nil
}

// readFormats returns the number formats the corner uses, by style index. A
// styles part that cannot be read costs the formats, not the preview.
func readFormats(f *zip.File, cells *grid) map[int]string {
	wanted := map[int]bool{}
	for r := range cells {
		for _, c := range cells[r] {
			if c.value != "" && (c.kind == "" || c.kind == "n") {
				wanted[c.style] = true
			}
		}
	}
	if f == nil || len(wanted) == 0 {
		return nil
	}
	d, part, err := openPart(f, stylesPart)
	if err != nil {
		return nil
	}
	defer part.rc.Close()
	out, custom := map[int]string{}, map[int]string{}
	list, index := "", 0
	for {
		token, err := d.Token()
		if err != nil {
			return out
		}
		if end, ok := token.(xml.EndElement); ok && end.Name.Local == list {
			if list == "cellXfs" { // the format's own list comes before it
				return out
			}
			list = ""
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		switch name := start.Name.Local; {
		case name == "numFmts" || name == "cellXfs":
			list = name
		case list == "numFmts" && name == "numFmt":
			if id, err := strconv.Atoi(attribute(start, "numFmtId")); err == nil {
				code := attribute(start, "formatCode")
				if len(code) > formatLength {
					code = "" // shows the plain number, as the long one would
				}
				custom[id] = code
			}
		case list == "cellXfs" && name == "xf":
			if wanted[index] {
				id, _ := strconv.Atoi(attribute(start, "numFmtId"))
				if code, ok := custom[id]; ok {
					out[index] = code
				} else {
					out[index] = builtinFormats[id]
				}
			}
			index++
		}
	}
}

func (c cell) display(formats map[int]string, date1904 bool) string {
	switch c.kind {
	case "b":
		if v := strings.TrimSpace(c.value); v == "1" || v == "true" {
			return "TRUE"
		}
		return "FALSE"
	case "", "n":
		v := strings.TrimSpace(c.value)
		// Spreadsheets show 15 digits; the file stores 0.1+0.2 with 17.
		if number, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(number) && !math.IsInf(number, 0) {
			if text, ok := formatNumber(number, formats[c.style], date1904); ok {
				return clip(text, sheetCellText)
			}
			if number == 0 {
				number = 0 // the file may store -0
			}
			return clip(strconv.FormatFloat(number, 'g', 15, 64), sheetCellText)
		}
		return clip(v, sheetCellText)
	}
	return clip(c.value, sheetCellText)
}

// clipBytes bounds the work on a very long cell; one character has at most
// four bytes.
func clipBytes(n int) int { return 8 * n * utf8.UTFMax }

// clip makes one line of printable text of at most n characters.
func clip(s string, n int) string {
	if limit := clipBytes(n); len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "")
	}
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
			return -1 // would reorder the text around it
		}
		return r
	}, s)), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

func attribute(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name && a.Name.Space == "" {
			return a.Value
		}
	}
	return ""
}

// columnOf returns the column number of a cell reference such as AB12.
func columnOf(reference string) (int, bool) {
	n := 0
	for i := 0; i < len(reference); i++ {
		c := reference[i]
		if c < 'A' || c > 'Z' {
			return n, n > 0
		}
		if n = n*26 + int(c-'A') + 1; n > 1<<14 {
			return 0, false
		}
	}
	return 0, false
}
