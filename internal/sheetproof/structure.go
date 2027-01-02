package sheetproof

import (
	"bytes"
	"cmp"
	"slices"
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

// aside are kinds of parts that describe a file and name no cell.
var aside = map[string]bool{"extended-properties": true, "custom-properties": true, "customXml": true, "customXmlProps": true, "classificationlabels": true}

// withoutAside is the workbook without what Excel and other programs write into
// every file about the file itself: its properties, where it was saved, which
// features it was made with, and a protection of its list of sheets. None of it
// names a cell, so it stands in the way of no sort.
func (b *book) withoutAside() *book {
	out, files, main, doc := *b, *b.pkg, *b.main, *b.main.doc
	doc.kids = nil
	for _, k := range b.main.doc.kids {
		if !k.aside() {
			doc.kids = append(doc.kids, k)
		}
	}
	main.doc = &doc
	var left []relationship
	keep := func(list []relationship) []relationship {
		var kept []relationship
		for _, r := range list {
			if aside[r.kind[strings.LastIndexByte(r.kind, '/')+1:]] && !r.external {
				left = append(left, r)
			} else {
				kept = append(kept, r)
			}
		}
		return kept
	}
	files.root, main.rels = keep(b.root), keep(b.main.rels)
	// What is left out leads to goes with it, unless what stays leads there too.
	gone, stays := map[string]bool{}, map[string]bool{}
	b.reach(left, gone)
	b.reach(files.root, stays)
	b.reach(main.rels, stays)
	files.parts = map[string]*part{}
	for name, p := range b.parts {
		switch {
		case p == b.main:
			files.parts[name] = &main
		case stays[name] || !gone[name]:
			files.parts[name] = p
		}
	}
	out.pkg, out.main = &files, &main
	return &out
}

// reach adds to seen the parts these relationships lead to, and those lead to.
// The workbook's own are for the caller to follow.
func (b *book) reach(list []relationship, seen map[string]bool) {
	for _, r := range list {
		p := b.parts[r.target]
		if r.external || p == b.main || seen[r.target] {
			continue
		}
		seen[r.target] = true
		b.reach(p.rels, seen)
	}
}

// aside: this child of the workbook element names no cell, whatever is in it.
func (n *node) aside() bool {
	only := func(list []*node, names ...string) bool {
		for _, k := range list {
			if !slices.Contains(names, k.name) {
				return false
			}
		}
		return true
	}
	switch {
	case n.is("workbookProtection"), n.name == "revisionPtr" && n.space != nsMain:
		return true
	case n.name == "AlternateContent" && n.space == nsMC: // the folder it was saved in
		for _, k := range n.kids {
			if !only(k.kids, "absPath") {
				return false
			}
		}
		return true
	case n.is("extLst"):
		for _, k := range n.kids {
			if !only(k.kids, "workbookPr", "calcFeatures", "ArchID") {
				return false
			}
		}
		return true
	}
	return false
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
