package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"io"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

// Variant C2, class "lines" (docs: dev2/harbor4-port/ARCHITEKTURA-craft-nastroje.md ch. 10).
// The GridCraft preserving writer (package_edit::lines) saves a column width or row height made
// by the official home.columnWidth / home.rowHeight commands by writing only the worksheet's
// <cols> element and the start tags of the changed rows.
//
// The host does not read widths or heights. It proves only what needs no understanding of
// them: every part but worksheets is byte for byte the same; in a changed worksheet, the bytes
// outside <cols> and outside the size attributes of <row> start tags are the same; and each
// column keeps its style and every attribute the class does not write. A cell, a row style, a
// column style, a sheet, a part: none can change in the same step.

// craftLineRowAttrs are the <row> attributes the class writes.
var craftLineRowAttrs = map[string]bool{"ht": true, "customHeight": true, "hidden": true, "outlineLevel": true, "collapsed": true}

// craftLineColAttrs are the <col> attributes the class writes (the range and the size).
var craftLineColAttrs = map[string]bool{"min": true, "max": true, "width": true, "customWidth": true, "bestFit": true, "hidden": true, "outlineLevel": true, "collapsed": true}

const craftMaxColumns = 16384

// craftWorksheetLines is a worksheet without what the lines class may write: its digest, and
// per column the attributes that must stay.
type craftWorksheetLines struct {
	rest    [32]byte
	columns map[int]string
}

func craftAttrName(n xml.Name) string {
	if n.Space != "" {
		return n.Space + ":" + n.Local
	}
	return n.Local
}

func craftLinesOf(part []byte) (craftWorksheetLines, bool) {
	out := craftWorksheetLines{columns: map[int]string{}}
	d := xml.NewDecoder(bytes.NewReader(part))
	h := sha256.New()
	var depth int
	var inData, inCols, seenCols bool
	var keptFrom int64
	cut := func(from, to int64) {
		_, _ = h.Write(part[keptFrom:from])
		keptFrom = to
	}
	var pendingRow *struct {
		start, end int64
		canonical  string
		empty      bool
	}
	flushRow := func(empty bool) {
		r := pendingRow
		pendingRow = nil
		if r == nil {
			return
		}
		cut(r.start, r.end)
		// An empty row that holds only what the class writes is the class's own; drop it.
		if !(empty && r.empty) {
			_, _ = io.WriteString(h, r.canonical)
		}
	}
	for {
		before := d.InputOffset()
		tok, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, false
		}
		after := d.InputOffset()
		switch t := tok.(type) {
		case xml.StartElement:
			if pendingRow != nil {
				flushRow(false)
			}
			depth++
			name := craftAttrName(t.Name)
			switch {
			case depth == 1 && name != "worksheet":
				return out, false
			case depth == 2 && name == "sheetData":
				inData = true
			case depth == 2 && name == "cols":
				// One <cols> per worksheet: a second would let a column be described twice.
				if seenCols {
					return out, false
				}
				inCols, seenCols = true, true
				cut(before, before)
			case depth == 3 && inCols:
				if name != "col" {
					return out, false
				}
				var lo, hi int
				var keep []string
				for _, a := range t.Attr {
					key := craftAttrName(a.Name)
					switch key {
					case "min":
						lo, _ = strconv.Atoi(a.Value)
					case "max":
						hi, _ = strconv.Atoi(a.Value)
					}
					if !craftLineColAttrs[key] {
						keep = append(keep, key+"="+strconv.Quote(a.Value))
					}
				}
				if lo < 1 || hi < lo || hi > craftMaxColumns {
					return out, false
				}
				for c := lo; c <= hi; c++ {
					if _, dup := out.columns[c]; dup {
						return out, false
					}
					out.columns[c] = strings.Join(keep, " ")
				}
			case depth == 3 && inData && name == "row":
				var b strings.Builder
				empty := true
				b.WriteString("<row")
				for _, a := range t.Attr {
					key := craftAttrName(a.Name)
					if craftLineRowAttrs[key] {
						continue
					}
					if key != "r" {
						empty = false
					}
					b.WriteString(" " + key + "=" + strconv.Quote(a.Value))
				}
				b.WriteString(">")
				pendingRow = &struct {
					start, end int64
					canonical  string
					empty      bool
				}{before, after, b.String(), empty}
			}
		case xml.EndElement:
			if pendingRow != nil {
				// <row …/> or <row …></row>: nothing inside.
				flushRow(true)
				cut(before, after)
				depth--
				continue
			}
			name := craftAttrName(t.Name)
			if depth == 2 && name == "cols" {
				inCols = false
				cut(before, after)
				keptFrom = after
			} else if depth == 2 && name == "sheetData" {
				inData = false
			}
			depth--
		default:
			if pendingRow != nil {
				if cd, ok := tok.(xml.CharData); ok && len(bytes.TrimSpace(cd)) == 0 {
					continue
				}
				flushRow(false)
			}
			if inCols {
				if cd, ok := tok.(xml.CharData); !ok || len(bytes.TrimSpace(cd)) != 0 {
					return out, false
				}
			}
		}
		if inCols {
			keptFrom = after
		}
	}
	if depth != 0 || inCols {
		return out, false
	}
	_, _ = h.Write(part[keptFrom:])
	h.Sum(out.rest[:0])
	return out, true
}

// craftWorkbookLinesLost returns nil when the host may store candidate as the next version of
// base for an official column width or row height command.
func craftWorkbookLinesLost(ctx context.Context, base, candidate []byte) []craftsession.FidelityPart {
	refuse := func(check string) []craftsession.FidelityPart {
		return []craftsession.FidelityPart{{Code: "lines", Count: 1, Part: "worksheet", Element: "lines", Check: check}}
	}
	if craftWorkbookValidate(ctx, candidate) != nil {
		return refuse("package")
	}
	baseZip, before, ok := craftWorkbookPartFiles(base)
	if !ok {
		return refuse("package")
	}
	_, after, ok := craftWorkbookPartFilesChecked(candidate, true)
	if !ok {
		return refuse("package")
	}
	sheets, err := craftsession.WorkbookWorksheetParts(baseZip)
	if err != nil {
		return refuse("package")
	}
	if len(after) != len(before) {
		return refuse("part_added")
	}
	changed := 0
	for name := range before {
		if after[name] == nil {
			return refuse("part_removed")
		}
		old, okOld := craftReadPart(before, name)
		nu, okNew := craftReadPart(after, name)
		if !okOld || !okNew {
			return refuse("package")
		}
		if bytes.Equal(old, nu) {
			continue
		}
		if sheets[name] == "" {
			return refuse("part_changed")
		}
		a, okA := craftLinesOf(old)
		b, okB := craftLinesOf(nu)
		if !okA || !okB {
			return refuse("worksheet_xml")
		}
		if a.rest != b.rest {
			return refuse("outside_lines")
		}
		for c := 1; c <= craftMaxColumns; c++ {
			if a.columns[c] != b.columns[c] && (a.columns[c] != "" || b.columns[c] != "") {
				return refuse("column_attributes")
			}
		}
		changed++
	}
	if changed == 0 {
		return refuse("no_change")
	}
	return nil
}
