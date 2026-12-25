package sheetproof

import (
	"bytes"
	"cmp"
	"strings"
)

// Renaming, moving or deleting a sheet changes what a reference to it means,
// wherever the reference is. So it is accepted only in a workbook made of
// parts and elements whose references this package reads.

var plainKinds = map[string]bool{
	"officeDocument": true, "extended-properties": true, "worksheet": true, "styles": true, "theme": true, "sharedStrings": true,
	"calcChain": true, "drawing": true, "chart": true, "image": true, "comments": true, "vmlDrawing": true, "table": true,
	"printerSettings": true, "hyperlink": true,
}

var plainWorkbook = map[string]bool{"fileVersion": true, "workbookPr": true, "bookViews": true, "sheets": true, "definedNames": true, "calcPr": true}

var plainSheet = map[string]bool{
	"sheetPr": true, "sheetViews": true, "sheetFormatPr": true, "sheetProtection": true, "autoFilter": true, "mergeCells": true, "phoneticPr": true,
	"conditionalFormatting": true, "dataValidations": true, "hyperlinks": true, "printOptions": true, "pageMargins": true, "pageSetup": true,
	"headerFooter": true, "rowBreaks": true, "colBreaks": true, "drawing": true, "legacyDrawing": true, "tableParts": true,
}

// odd is what unplain finds, in words for a person.
func (b *book) odd() string {
	why := b.unplain()
	if at := b.spills(); why == "sheetMetadata" && at != "" {
		return "a formula that can spill over several cells in " + at
	}
	return cmp.Or(oddNames[why], why)
}

// unplain says what in the workbook may refer to a sheet in a way this package
// does not read, or "".
func (b *book) unplain() string {
	for _, k := range b.main.doc.kids {
		if k.space != nsMain || !plainWorkbook[k.name] {
			return k.name
		}
	}
	for _, s := range b.sheets {
		for name := range s.rest {
			if !plainSheet[name] {
				return name
			}
		}
	}
	lists := [][]relationship{b.root}
	for _, p := range b.parts {
		lists = append(lists, p.rels)
	}
	for _, list := range lists {
		for _, r := range list {
			short, ok := strings.CutPrefix(r.kind, relDoc)
			switch {
			case ok && plainKinds[short]:
			case r.kind == "http://schemas.openxmlformats.org/package/2006/relationships/metadata/core-properties", r.kind == relChartStyle, r.kind == relChartColor:
			default:
				return r.kind[strings.LastIndexByte(r.kind, '/')+1:]
			}
			if r.external && short != "hyperlink" || r.external && strings.Contains(r.target, "#") && !strings.Contains(r.target, "://") {
				return "a link"
			}
		}
	}
	for _, p := range b.parts {
		if p == b.styles || strings.HasSuffix(p.kind, "theme+xml") {
			continue
		}
		if p.doc == nil {
			if strings.HasSuffix(p.kind, "vmlDrawing") && bytes.Contains(p.raw, []byte("Fmla")) {
				return "a form control"
			}
			continue
		}
		if why := oddElement(p.doc); why != "" {
			return why
		}
	}
	return ""
}

func oddElement(n *node) string {
	switch n.name {
	case "extLst", "AlternateContent", "hlinkClick", "hlinkHover", "externalData", "userShapes", "pivotSource", "TitlesOfParts", "HeadingPairs", "dataConsolidate":
		return n.name
	case "cfRule", "sheetPr":
	}
	for _, a := range n.attrs {
		if a.name == "textlink" && a.value != "" || a.name == "macro" && a.value != "" {
			return a.name
		}
	}
	for _, k := range n.kids {
		if why := oddElement(k); why != "" {
			return why
		}
	}
	return ""
}

// tables: the areas a write or a merge must stay out of, because the file
// keeps a second copy of what they hold: the header and total rows of tables,
// and pivot tables.
func (b *book) guarded(s *sheet) (cells, whole []Area, tables bool, ok bool) {
	if s.part == nil {
		return nil, nil, false, true
	}
	for _, r := range s.part.rels {
		switch strings.TrimPrefix(r.kind, relDoc) {
		case "table":
			doc := b.parts[r.target].doc
			if !doc.is("table") {
				return nil, nil, true, false
			}
			a, read := ParseArea(doc.get("ref"))
			if !read {
				return nil, nil, true, false
			}
			tables = true
			whole = append(whole, a)
			if doc.get("headerRowCount") != "0" {
				cells = append(cells, Area{a.Col1, a.Row1, a.Col2, a.Row1})
			}
			if v := doc.get("totalsRowCount"); v != "" && v != "0" {
				cells = append(cells, Area{a.Col1, a.Row2, a.Col2, a.Row2})
			}
		case "pivotTable":
			doc := b.parts[r.target].doc
			a, read := ParseArea(doc.child("location").get("ref"))
			if !read {
				return nil, nil, tables, false
			}
			cells, whole = append(cells, a), append(whole, a)
		}
	}
	return cells, whole, tables, true
}

func (a Area) meets(b Area) bool {
	return a.Col1 <= b.Col2 && b.Col1 <= a.Col2 && a.Row1 <= b.Row2 && b.Row1 <= a.Row2
}
