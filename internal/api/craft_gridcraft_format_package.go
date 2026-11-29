package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

const gridCraftSheetXMLNamespace = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
const gridCraftFormatPartLimit = 32 << 20
const gridCraftFormatCellLimit = 1000

var errGridCraftFormatUnsupported = errors.New("workbook style structure is unsupported")

// Only these built-in Excel IDs have a fixed meaning without adding a custom
// numFmt definition or depending on the server's locale.
var gridCraftNumberFormats = map[string]int{
	"General": 0, "Number": 2, "Percentage": 10, "Short Date": 14,
	"Text": 49, "0.00": 2, "0.00%": 10,
}

type gridCraftRangeFormat struct {
	Bold         *bool  `json:"bold"`
	Italic       *bool  `json:"italic"`
	FillColor    string `json:"fillColor"`
	NumberFormat string `json:"numberFormat"`
}

func (f gridCraftRangeFormat) valid() bool {
	if f.Bold == nil && f.Italic == nil && f.FillColor == "" && f.NumberFormat == "" {
		return false
	}
	if f.FillColor != "" {
		if len(f.FillColor) != 7 || f.FillColor[0] != '#' {
			return false
		}
		if _, err := strconv.ParseUint(f.FillColor[1:], 16, 24); err != nil {
			return false
		}
	}
	if f.NumberFormat != "" {
		_, ok := gridCraftNumberFormats[f.NumberFormat]
		return ok
	}
	return true
}

type gridCraftXMLSpan struct {
	token                     xml.StartElement
	start, open, closeAt, end int
	children                  []gridCraftXMLSpan
}

func (s gridCraftXMLSpan) attr(name string) (string, bool) {
	for _, attr := range s.token.Attr {
		if attr.Name.Space == "" && attr.Name.Local == name {
			return attr.Value, true
		}
	}
	return "", false
}

func (s gridCraftXMLSpan) child(name string) (gridCraftXMLSpan, bool) {
	var child gridCraftXMLSpan
	for _, node := range s.children {
		if node.token.Name.Space != gridCraftSheetXMLNamespace || node.token.Name.Local != name {
			continue
		}
		if child.open != 0 {
			return gridCraftXMLSpan{}, false
		}
		child = node
	}
	return child, child.open != 0
}

// Decode only the shallow records needed for editing. The original XML spans
// are used for output, so attributes, namespace declarations and extensions
// that the adapter never modifies are not round-tripped through a serializer.
func readGridCraftXML(raw []byte, maxDepth int) (gridCraftXMLSpan, error) {
	d := xml.NewDecoder(bytes.NewReader(raw))
	var stack []gridCraftXMLSpan
	var root gridCraftXMLSpan
	for {
		start := int(d.InputOffset())
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return gridCraftXMLSpan{}, errGridCraftFormatUnsupported
		}
		end := int(d.InputOffset())
		switch node := tok.(type) {
		case xml.StartElement:
			span := gridCraftXMLSpan{start: start, open: end}
			if len(stack) < maxDepth {
				span.token = node.Copy()
			}
			stack = append(stack, span)
		case xml.EndElement:
			span := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			span.closeAt, span.end = start, end
			if len(stack) == 0 {
				if root.open != 0 {
					return gridCraftXMLSpan{}, errGridCraftFormatUnsupported
				}
				root = span
			} else if len(stack) < maxDepth {
				parent := &stack[len(stack)-1]
				parent.children = append(parent.children, span)
			}
		case xml.Directive:
			return gridCraftXMLSpan{}, errGridCraftFormatUnsupported
		}
	}
	if root.open == 0 || len(stack) != 0 {
		return gridCraftXMLSpan{}, errGridCraftFormatUnsupported
	}
	return root, nil
}

type gridCraftXMLChange struct {
	start, end  int
	replacement []byte
}

func setGridCraftXMLAttr(tag []byte, name, value string) ([]byte, error) {
	// An opening tag may contain a quoted string that resembles an attribute.
	// Step past each quoted value before matching the next attribute name.
	i := bytes.IndexAny(tag, " \t\r\n/>")
	if i < 1 || len(tag) < i+1 || tag[0] != '<' || tag[len(tag)-1] != '>' {
		return nil, errGridCraftFormatUnsupported
	}
	replacement := -1
	last := -1
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
	for i < len(tag)-1 {
		for i < len(tag)-1 && isSpace(tag[i]) {
			i++
		}
		if tag[i] == '/' || tag[i] == '>' {
			break
		}
		begin := i
		for i < len(tag)-1 && !isSpace(tag[i]) && tag[i] != '=' {
			i++
		}
		key := string(tag[begin:i])
		for i < len(tag)-1 && isSpace(tag[i]) {
			i++
		}
		if tag[i] != '=' {
			return nil, errGridCraftFormatUnsupported
		}
		i++
		for i < len(tag)-1 && isSpace(tag[i]) {
			i++
		}
		if tag[i] != '\'' && tag[i] != '"' {
			return nil, errGridCraftFormatUnsupported
		}
		quote := tag[i]
		i++
		begin = i
		for i < len(tag)-1 && tag[i] != quote {
			i++
		}
		if i == len(tag)-1 {
			return nil, errGridCraftFormatUnsupported
		}
		if key == name {
			if replacement != -1 {
				return nil, errGridCraftFormatUnsupported
			}
			replacement, last = begin, i
		}
		i++
	}
	if replacement == -1 {
		replacement, last = i, i
		value = " " + name + `="` + value + `"`
	}
	var out bytes.Buffer
	out.Grow(len(tag) + len(value))
	out.Write(tag[:replacement])
	out.WriteString(value)
	out.Write(tag[last:])
	return out.Bytes(), nil
}

func emitGridCraftXML(raw []byte, changes []gridCraftXMLChange) []byte {
	var out bytes.Buffer
	out.Grow(len(raw))
	offset := 0
	for _, change := range changes {
		out.Write(raw[offset:change.start])
		out.Write(change.replacement)
		offset = change.end
	}
	out.Write(raw[offset:])
	return out.Bytes()
}

type gridCraftStyleList struct {
	node  gridCraftXMLSpan
	added [][]byte
	index map[string]int
}

func newGridCraftStyleList(raw []byte, root gridCraftXMLSpan, list, kind string) (gridCraftStyleList, error) {
	node, ok := root.child(list)
	if !ok || node.open >= node.end || node.closeAt < node.open || len(node.children) == 0 {
		return gridCraftStyleList{}, errGridCraftFormatUnsupported
	}
	count, hasCount := node.attr("count")
	if hasCount && count != strconv.Itoa(len(node.children)) {
		return gridCraftStyleList{}, errGridCraftFormatUnsupported
	}
	out := gridCraftStyleList{node: node, index: make(map[string]int, len(node.children))}
	for i, child := range node.children {
		if child.token.Name.Space != gridCraftSheetXMLNamespace || child.token.Name.Local != kind {
			return gridCraftStyleList{}, errGridCraftFormatUnsupported
		}
		key := string(raw[child.start:child.end])
		if _, ok := out.index[key]; !ok {
			out.index[key] = i
		}
	}
	return out, nil
}

func (l *gridCraftStyleList) intern(raw []byte) int {
	key := string(raw)
	if i, ok := l.index[key]; ok {
		return i
	}
	i := len(l.node.children) + len(l.added)
	l.added = append(l.added, raw)
	l.index[key] = i
	return i
}

func (l *gridCraftStyleList) changes(raw []byte) ([]gridCraftXMLChange, error) {
	if len(l.added) == 0 {
		return nil, nil
	}
	tag, err := setGridCraftXMLAttr(raw[l.node.start:l.node.open], "count", strconv.Itoa(len(l.node.children)+len(l.added)))
	if err != nil {
		return nil, err
	}
	return []gridCraftXMLChange{
		{start: l.node.start, end: l.node.open, replacement: tag},
		{start: l.node.closeAt, end: l.node.closeAt, replacement: bytes.Join(l.added, nil)},
	}, nil
}

func gridCraftFormatFont(raw []byte, font gridCraftXMLSpan, f gridCraftRangeFormat) ([]byte, error) {
	if font.open >= font.end || font.closeAt < font.open {
		return nil, errGridCraftFormatUnsupported
	}
	var flags []byte
	if f.Bold != nil && *f.Bold {
		flags = append(flags, "<b/>"...)
	}
	if f.Italic != nil && *f.Italic {
		flags = append(flags, "<i/>"...)
	}
	edits := []gridCraftXMLChange{{start: font.open - font.start, end: font.open - font.start, replacement: flags}}
	for _, child := range font.children {
		if child.token.Name.Space != gridCraftSheetXMLNamespace {
			continue
		}
		if child.token.Name.Local == "b" && f.Bold != nil || child.token.Name.Local == "i" && f.Italic != nil {
			edits = append(edits, gridCraftXMLChange{start: child.start - font.start, end: child.end - font.start})
		}
	}
	return emitGridCraftXML(raw[font.start:font.end], edits), nil
}

func gridCraftFormatPart(file *zip.File) ([]byte, error) {
	if file == nil || file.UncompressedSize64 > gridCraftFormatPartLimit {
		return nil, errGridCraftFormatUnsupported
	}
	r, err := file.Open()
	if err != nil {
		return nil, errGridCraftFormatUnsupported
	}
	defer r.Close()
	return io.ReadAll(r)
}

func writeGridCraftFormatPackage(ctx context.Context, raw []byte, sheet string, area nativeAgentEngineArea, f gridCraftRangeFormat) ([]byte, int, error) {
	if !f.valid() || area.cells() < 1 || area.cells() > gridCraftFormatCellLimit || len(craftWorkbookEditSignatures(raw)) != 0 {
		return nil, 0, errGridCraftFormatUnsupported
	}
	archive, files, ok := craftWorkbookPartFiles(raw)
	if !ok {
		return nil, 0, errGridCraftFormatUnsupported
	}
	sheets, err := craftsession.WorkbookWorksheetParts(archive)
	if err != nil {
		return nil, 0, errGridCraftFormatUnsupported
	}
	sheetPart := ""
	for part, name := range sheets {
		if strings.EqualFold(name, sheet) {
			if sheetPart != "" {
				return nil, 0, errGridCraftFormatUnsupported
			}
			sheetPart = part
		}
	}
	if !gridCraftStylesRelated(files["xl/_rels/workbook.xml.rels"]) {
		return nil, 0, errGridCraftFormatUnsupported
	}
	const stylesPart = "xl/styles.xml"
	styleXML, err := gridCraftFormatPart(files[stylesPart])
	if err != nil {
		return nil, 0, err
	}
	sheetXML, err := gridCraftFormatPart(files[sheetPart])
	if err != nil {
		return nil, 0, err
	}
	styleXML, sheetXML, changed, err := formatGridCraftSheet(ctx, styleXML, sheetXML, area, f)
	if err != nil || changed == 0 {
		return raw, changed, err
	}
	replacements := map[string][]byte{stylesPart: styleXML, sheetPart: sheetXML}
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	if err := z.SetComment(archive.Comment); err != nil {
		return nil, 0, err
	}
	for _, part := range archive.File {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		bytes, ok := replacements[part.Name]
		if !ok {
			if err := z.Copy(part); err != nil {
				return nil, 0, err
			}
			continue
		}
		h := part.FileHeader
		entry, err := z.CreateHeader(&h)
		if err != nil {
			return nil, 0, err
		}
		if _, err := entry.Write(bytes); err != nil {
			return nil, 0, err
		}
	}
	if err := z.Close(); err != nil {
		return nil, 0, err
	}
	return out.Bytes(), changed, nil
}

func formatGridCraftSheet(ctx context.Context, styles, sheet []byte, area nativeAgentEngineArea, f gridCraftRangeFormat) ([]byte, []byte, int, error) {
	root, err := readGridCraftXML(styles, 4)
	if err != nil || root.token.Name != (xml.Name{Space: gridCraftSheetXMLNamespace, Local: "styleSheet"}) {
		return nil, nil, 0, errGridCraftFormatUnsupported
	}
	if namespace, _ := root.attr("xmlns"); namespace != gridCraftSheetXMLNamespace {
		return nil, nil, 0, errGridCraftFormatUnsupported
	}
	fonts, err := newGridCraftStyleList(styles, root, "fonts", "font")
	if err != nil {
		return nil, nil, 0, err
	}
	fills, err := newGridCraftStyleList(styles, root, "fills", "fill")
	if err != nil {
		return nil, nil, 0, err
	}
	formats, err := newGridCraftStyleList(styles, root, "cellXfs", "xf")
	if err != nil {
		return nil, nil, 0, err
	}
	replacements := make(map[int]int)
	formatIndex := func(original int) (int, error) {
		if v, ok := replacements[original]; ok {
			return v, nil
		}
		var err error
		if original < 0 || original >= len(formats.node.children) {
			return 0, errGridCraftFormatUnsupported
		}
		xf := formats.node.children[original]
		tag := styles[xf.start:xf.open]
		if f.Bold != nil || f.Italic != nil {
			// Setting applyFont on an inherited cell XF could replace the
			// effective font, including properties outside this request.
			apply, set := xf.attr("applyFont")
			if set && apply != "1" && apply != "true" {
				return 0, errGridCraftFormatUnsupported
			}
			id, _ := xf.attr("fontId")
			if !set && !gridCraftFormatHasLocalFont(root, xf, id) {
				return 0, errGridCraftFormatUnsupported
			}
			i, parseErr := strconv.Atoi(id)
			if parseErr != nil || i < 0 || i >= len(fonts.node.children) {
				return 0, errGridCraftFormatUnsupported
			}
			entry, fontErr := gridCraftFormatFont(styles, fonts.node.children[i], f)
			if fontErr != nil {
				return 0, fontErr
			}
			tag, err = setGridCraftXMLAttr(tag, "fontId", strconv.Itoa(fonts.intern(entry)))
			if err == nil {
				tag, err = setGridCraftXMLAttr(tag, "applyFont", "1")
			}
		}
		if f.FillColor != "" && err == nil {
			fill := fmt.Sprintf(`<fill><patternFill patternType="solid"><fgColor rgb="FF%s"/><bgColor indexed="64"/></patternFill></fill>`, strings.ToUpper(f.FillColor[1:]))
			tag, err = setGridCraftXMLAttr(tag, "fillId", strconv.Itoa(fills.intern([]byte(fill))))
			if err == nil {
				tag, err = setGridCraftXMLAttr(tag, "applyFill", "1")
			}
		}
		if f.NumberFormat != "" && err == nil {
			tag, err = setGridCraftXMLAttr(tag, "numFmtId", strconv.Itoa(gridCraftNumberFormats[f.NumberFormat]))
			if err == nil {
				tag, err = setGridCraftXMLAttr(tag, "applyNumberFormat", "1")
			}
		}
		if err != nil {
			return 0, err
		}
		index := formats.intern(append(tag, styles[xf.open:xf.end]...))
		replacements[original] = index
		return index, nil
	}
	sheetChanges, err := gridCraftFormatCellTags(ctx, sheet, area, formatIndex)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(sheetChanges) == 0 {
		return styles, sheet, 0, nil
	}
	var styleChanges []gridCraftXMLChange
	for _, list := range []*gridCraftStyleList{&fonts, &fills, &formats} {
		changes, err := list.changes(styles)
		if err != nil {
			return nil, nil, 0, err
		}
		styleChanges = append(styleChanges, changes...)
	}
	// The original SpreadsheetML order is not rewritten. Sort the edits by
	// their source positions, even for a producer with a different order.
	sort.Slice(styleChanges, func(i, j int) bool { return styleChanges[i].start < styleChanges[j].start })
	return emitGridCraftXML(styles, styleChanges), emitGridCraftXML(sheet, sheetChanges), len(sheetChanges), nil
}

// With no explicit applyFont, prove there is no difference between the
// referenced parent style's font and the cell's own font.
func gridCraftFormatHasLocalFont(root, xf gridCraftXMLSpan, fontID string) bool {
	parent, hasParent := xf.attr("xfId")
	if !hasParent {
		return true
	}
	styles, ok := root.child("cellStyleXfs")
	index, err := strconv.Atoi(parent)
	if !ok || err != nil || index < 0 || index >= len(styles.children) {
		return false
	}
	base := styles.children[index]
	baseFontID, hasFont := base.attr("fontId")
	return base.token.Name == (xml.Name{Space: gridCraftSheetXMLNamespace, Local: "xf"}) && hasFont && baseFontID == fontID
}

func gridCraftStylesRelated(part *zip.File) bool {
	raw, err := gridCraftFormatPart(part)
	if err != nil {
		return false
	}
	root, err := readGridCraftXML(raw, 2)
	const packageRelationship = "http://schemas.openxmlformats.org/package/2006/relationships"
	const documentStyleRelationship = "http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles"
	if err != nil || root.token.Name != (xml.Name{Space: packageRelationship, Local: "Relationships"}) {
		return false
	}
	found := false
	for _, child := range root.children {
		if child.token.Name != (xml.Name{Space: packageRelationship, Local: "Relationship"}) {
			continue
		}
		kind, _ := child.attr("Type")
		if kind != documentStyleRelationship {
			continue
		}
		target, _ := child.attr("Target")
		mode, _ := child.attr("TargetMode")
		if found || (target != "styles.xml" && target != "/xl/styles.xml") || (mode != "" && mode != "Internal") {
			return false
		}
		found = true
	}
	return found
}

func gridCraftFormatCellTags(ctx context.Context, raw []byte, area nativeAgentEngineArea, formatIndex func(int) (int, error)) ([]gridCraftXMLChange, error) {
	d := xml.NewDecoder(bytes.NewReader(raw))
	var path []xml.Name
	var changes []gridCraftXMLChange
	selected := make(map[string]struct{}, area.cells())
	inheritedColumns := make(map[int]bool)
	rowHasStyle := false
	row := 0
	at := func(depth int, name string) bool {
		return len(path) > depth && path[depth] == (xml.Name{Space: gridCraftSheetXMLNamespace, Local: name})
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		start := int(d.InputOffset())
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errGridCraftFormatUnsupported
		}
		switch tag := tok.(type) {
		case xml.Directive:
			return nil, errGridCraftFormatUnsupported
		case xml.StartElement:
			path = append(path, tag.Name)
			node := gridCraftXMLSpan{token: tag}
			switch {
			case !at(0, "worksheet"):
				return nil, errGridCraftFormatUnsupported
			case len(path) == 2 && at(1, "sheetProtection"):
				return nil, errGridCraftFormatUnsupported
			case len(path) == 3 && at(1, "mergeCells") && at(2, "mergeCell"):
				ref, _ := node.attr("ref")
				merged, ok := nativeAgentEngineRange(json.RawMessage(strconv.Quote(ref)))
				if !ok || merged.col1 <= area.col2 && area.col1 <= merged.col2 && merged.row1 <= area.row2 && area.row1 <= merged.row2 {
					return nil, errGridCraftFormatUnsupported
				}
			case len(path) == 3 && at(1, "cols") && at(2, "col"):
				style, exists := node.attr("style")
				if !exists || style == "0" {
					continue
				}
				minAttr, _ := node.attr("min")
				maxAttr, _ := node.attr("max")
				left, a := strconv.Atoi(minAttr)
				right, b := strconv.Atoi(maxAttr)
				if a != nil || b != nil || left < 1 || right < left {
					return nil, errGridCraftFormatUnsupported
				}
				for col := max(left, area.col1); col <= min(right, area.col2); col++ {
					inheritedColumns[col] = true
				}
			case len(path) == 3 && at(1, "sheetData") && at(2, "row"):
				rowNumber, _ := node.attr("r")
				style, exists := node.attr("s")
				row, _ = strconv.Atoi(rowNumber)
				rowHasStyle = exists && style != "0"
			case len(path) == 4 && at(1, "sheetData") && at(2, "row") && at(3, "c"):
				ref, _ := node.attr("r")
				col, cellRow, ok := nativeAgentEngineAddress(ref)
				if !ok || row != cellRow {
					return nil, errGridCraftFormatUnsupported
				}
				if cellRow < area.row1 || cellRow > area.row2 || col < area.col1 || col > area.col2 {
					continue
				}
				if _, exists := selected[ref]; exists {
					return nil, errGridCraftFormatUnsupported
				}
				selected[ref] = struct{}{}
				old := 0
				if style, exists := node.attr("s"); exists {
					old, err = strconv.Atoi(style)
					if err != nil {
						return nil, errGridCraftFormatUnsupported
					}
				} else if rowHasStyle || inheritedColumns[col] {
					return nil, errGridCraftFormatUnsupported
				}
				next, err := formatIndex(old)
				if err != nil {
					return nil, err
				}
				if old != next {
					end := int(d.InputOffset())
					startTag, err := setGridCraftXMLAttr(raw[start:end], "s", strconv.Itoa(next))
					if err != nil {
						return nil, err
					}
					changes = append(changes, gridCraftXMLChange{start: start, end: end, replacement: startTag})
				}
			}
		case xml.EndElement:
			path = path[:len(path)-1]
		}
	}
	if len(selected) != area.cells() {
		return nil, errGridCraftFormatUnsupported
	}
	return changes, nil
}
