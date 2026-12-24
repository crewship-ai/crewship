package cadcraft

import (
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// The host's own reading of a plotted PDF: where the engine put ink, so that
// nothing is cut off unnoticed. It reads only the PDFs CADCraft writes.

// maxPlotContent bounds one page's operators.
const maxPlotContent = 256 << 20

var errPlotPDF = errors.New("unexpected PDF")

var plotPageObject = regexp.MustCompile(`/Type/Page/[^\n]*?/Contents (\d+) 0 R`)

// plotPage is one page in PDF units.
type plotPage struct {
	// clip is what the page shows of the drawing; ink is all that was drawn.
	clip, ink box
	drawn     bool
	// lines are the texts on the page in comparable form.
	lines []string
}

// source is the ink in drawing units, for a page plotted with window: the
// engine centres the window in the clip and scales both axes alike.
func (p plotPage) source(window box) *box {
	k := min((p.clip.x1-p.clip.x0)/(window.x1-window.x0), (p.clip.y1-p.clip.y0)/(window.y1-window.y0))
	x := func(v float64) float64 { return (window.x0+window.x1)/2 + (v-(p.clip.x0+p.clip.x1)/2)/k }
	y := func(v float64) float64 { return (window.y0+window.y1)/2 + (v-(p.clip.y0+p.clip.y1)/2)/k }
	return &box{x(p.ink.x0), y(p.ink.y0), x(p.ink.x1), y(p.ink.y1)}
}

func readPlot(ctx context.Context, pdf []byte) ([]plotPage, error) {
	fonts, err := plotFonts(ctx, pdf)
	if err != nil {
		return nil, err
	}
	var pages []plotPage
	for _, m := range plotPageObject.FindAllSubmatch(pdf, -1) {
		content, err := plotStream(pdf, m[1])
		if err != nil {
			return nil, err
		}
		page, err := readPlotPage(ctx, content, fonts)
		if err != nil {
			return nil, err
		}
		pages = append(pages, page)
	}
	if len(pages) == 0 {
		return nil, errPlotPDF
	}
	return pages, nil
}

func plotObject(pdf, number []byte) ([]byte, bool) {
	_, object, ok := bytes.Cut(pdf, []byte("\n"+string(number)+" 0 obj"))
	return object, ok
}

func plotStream(pdf, number []byte) ([]byte, error) {
	object, ok := plotObject(pdf, number)
	head, body, stream := bytes.Cut(object, []byte("stream\n"))
	if !ok || !stream || !bytes.Contains(head, []byte("/FlateDecode")) || bytes.Contains(head, []byte("endobj")) {
		return nil, errPlotPDF
	}
	z, err := zlib.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPlotPDF, err)
	}
	content, err := io.ReadAll(io.LimitReader(z, maxPlotContent+1))
	if err != nil || len(content) > maxPlotContent {
		return nil, errPlotPDF
	}
	return content, nil
}

var (
	plotFontList = regexp.MustCompile(`/Font<<([^>]*)>>`)
	plotFontName = regexp.MustCompile(`/(\w+) (\d+) 0 R`)
	plotUnicode  = regexp.MustCompile(`/ToUnicode (\d+) 0 R`)
	plotChars    = regexp.MustCompile(`(?s)beginbf(char|range)(.*?)endbf`)
	plotHex      = regexp.MustCompile(`<([0-9A-Fa-f]{4})>`)
)

// plotFonts maps the glyph codes of every font of the PDF to characters. The
// engine names a font the same on every page.
func plotFonts(ctx context.Context, pdf []byte) (map[string]map[uint16]rune, error) {
	fonts := map[string]map[uint16]rune{}
	for _, list := range plotFontList.FindAllSubmatch(pdf, -1) {
		for _, m := range plotFontName.FindAllSubmatch(list[1], -1) {
			name := string(m[1])
			if fonts[name] != nil {
				continue
			}
			object, ok := plotObject(pdf, m[2])
			object, _, _ = bytes.Cut(object, []byte("endobj"))
			table := plotUnicode.FindSubmatch(object)
			if !ok || table == nil {
				return nil, errPlotPDF
			}
			content, err := plotStream(pdf, table[1])
			if err != nil {
				return nil, err
			}
			chars := map[uint16]rune{}
			for _, part := range plotChars.FindAllSubmatch(content, -1) {
				var n []uint16
				for _, h := range plotHex.FindAllSubmatch(part[2], -1) {
					v, _ := strconv.ParseUint(string(h[1]), 16, 16)
					n = append(n, uint16(v))
				}
				if string(part[1]) == "char" {
					for i := 0; i+1 < len(n); i += 2 {
						chars[n[i]] = rune(n[i+1])
					}
					continue
				}
				for i := 0; i+2 < len(n); i += 3 {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					for c := int(n[i]); c <= int(n[i+1]); c++ {
						chars[uint16(c)] = rune(int(n[i+2]) + c - int(n[i]))
					}
				}
			}
			fonts[name] = chars
		}
	}
	return fonts, nil
}

type matrix [6]float64

// then is the matrix that applies m first and n after it.
func (m matrix) then(n matrix) matrix {
	return matrix{
		m[0]*n[0] + m[1]*n[2], m[0]*n[1] + m[1]*n[3],
		m[2]*n[0] + m[3]*n[2], m[2]*n[1] + m[3]*n[3],
		m[4]*n[0] + m[5]*n[2] + n[4], m[4]*n[1] + m[5]*n[3] + n[5],
	}
}

func (m matrix) at(x, y float64) (float64, float64) {
	return x*m[0] + y*m[2] + m[4], x*m[1] + y*m[3] + m[5]
}

// readPlotPage follows the path and text operators. The first clip is the
// page's own; a later one (a viewport of a layout) does not narrow the ink.
func readPlotPage(ctx context.Context, content []byte, fonts map[string]map[uint16]rune) (plotPage, error) {
	page := plotPage{clip: emptyBox(), ink: emptyBox()}
	identity := matrix{1, 0, 0, 1, 0, 0}
	ctm, text := identity, identity
	var saved []matrix
	var n []float64 // the operands before an operator
	path, clipped, clipping := emptyBox(), false, false
	// Every glyph is placed on its own; those that follow each other on one
	// baseline make a line.
	var font, lastName, operand string
	var line []rune
	var last matrix
	endLine := func() {
		if s := comparable(string(line)); s != "" {
			page.lines = append(page.lines, s)
		}
		line = line[:0]
	}
	glyph := func(m matrix) {
		em := math.Hypot(m[0], m[1])
		if len(line) > 0 {
			dx, dy := m[4]-last[4], m[5]-last[5]
			along, across := (dx*m[0]+dy*m[1])/em, (dy*m[0]-dx*m[1])/em
			if !(math.Abs(m[0]-last[0]) < em/100 && math.Abs(m[1]-last[1]) < em/100 && along >= 0 && along < 1.7*em && math.Abs(across) < em/4) {
				endLine()
			}
		}
		last = m
		for i := 0; i+1 < len(operand); i += 2 {
			line = append(line, fonts[font][uint16(operand[i])<<8|uint16(operand[i+1])])
		}
	}
	add := func(b *box, m matrix, points ...float64) {
		for i := 0; i+1 < len(points); i += 2 {
			b.add(m.at(points[i], points[i+1]))
		}
	}
	paint := func() {
		if path.x0 <= path.x1 {
			page.ink.add(path.x0, path.y0)
			page.ink.add(path.x1, path.y1)
			page.drawn = true
		}
	}
	for i, steps := 0, 0; i < len(content); steps++ {
		if steps%checkEvery == 0 && ctx.Err() != nil {
			return page, ctx.Err()
		}
		switch c := content[i]; {
		case c <= ' ' || c == '[' || c == ']' || c == '<' || c == '>':
			i++
			continue
		case c == '(':
			operand, i = plotString(content, i+1)
			continue
		case c == '/':
			from := i + 1
			for i++; i < len(content) && content[i] > ' ' && !bytes.ContainsRune([]byte("/[]()<>"), rune(content[i])); i++ {
			}
			lastName = string(content[from:i])
			continue
		}
		start := i
		for i < len(content) && content[i] > ' ' && !bytes.ContainsRune([]byte("/[]()<>"), rune(content[i])) {
			i++
		}
		word := string(content[start:i])
		if v, err := strconv.ParseFloat(word, 64); err == nil {
			n = append(n, v)
			continue
		}
		need := map[string]int{"cm": 6, "Tm": 6, "m": 2, "l": 2, "c": 6, "v": 4, "y": 4, "re": 4}[word]
		if len(n) < need {
			return page, errPlotPDF
		}
		n = n[len(n)-need:]
		switch word {
		case "q":
			saved = append(saved, ctm)
		case "Q":
			if len(saved) == 0 {
				return page, errPlotPDF
			}
			ctm, saved = saved[len(saved)-1], saved[:len(saved)-1]
		case "cm":
			ctm = matrix(n).then(ctm)
		case "Tf":
			font = lastName
		case "BT":
			text = identity
		case "Tm":
			text = matrix(n)
		case "Tj", "TJ":
			// One glyph at a time in em units: no letter is wider than an em.
			add(&page.ink, text.then(ctm), 0, -0.25, 1, -0.25, 0, 1, 1, 1)
			glyph(text.then(ctm))
			page.drawn = true
		case "m", "l", "c", "v", "y":
			add(&path, ctm, n...)
		case "re":
			add(&path, ctm, n[0], n[1], n[0]+n[2], n[1], n[0], n[1]+n[3], n[0]+n[2], n[1]+n[3])
		case "W", "W*":
			clipping = true
		case "n":
			if clipping && !clipped {
				page.clip, clipped = path, true
			}
			path, clipping = emptyBox(), false
		case "S", "s", "f", "F", "f*", "B", "B*", "b", "b*":
			paint()
			path = emptyBox()
		case "Do", "sh":
			page.drawn = true
		}
		n = n[:0]
	}
	endLine()
	if !clipped {
		return page, errPlotPDF
	}
	return page, nil
}

// plotString reads a string from after its "(" and returns the place after its ")".
func plotString(content []byte, i int) (string, int) {
	var out []byte
	for ; i < len(content) && content[i] != ')'; i++ {
		c := content[i]
		if c != '\\' || i+1 == len(content) {
			out = append(out, c)
			continue
		}
		i++
		if at := strings.IndexByte("nrtbf", content[i]); at >= 0 {
			out = append(out, "\n\r\t\b\f"[at])
			continue
		}
		digits := 0
		var octal byte // a value over 255 loses its high bits, as PDF says
		for digits < 3 && i+digits < len(content) && content[i+digits] >= '0' && content[i+digits] <= '7' {
			octal = octal<<3 | (content[i+digits] - '0')
			digits++
		}
		if digits == 0 {
			out = append(out, content[i])
			continue
		}
		out = append(out, octal)
		i += digits - 1
	}
	return string(out), i + 1
}
