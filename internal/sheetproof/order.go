package sheetproof

import (
	"slices"
	"sort"
)

// ordered are the elements whose children have a fixed order (ECMA-376 part 1,
// sml.xsd). Excel calls a file that breaks it damaged, while other readers, the
// Sheet engine among them, take it as it comes.
var ordered = map[string][]string{
	"workbook": {"fileVersion", "fileSharing", "workbookPr", "workbookProtection", "bookViews", "sheets", "functionGroups", "externalReferences", "definedNames",
		"calcPr", "oleSize", "customWorkbookViews", "pivotCaches", "smartTagPr", "smartTagTypes", "webPublishing", "fileRecoveryPr", "webPublishObjects", "extLst"},
	"worksheet": {"sheetPr", "dimension", "sheetViews", "sheetFormatPr", "cols", "sheetData", "sheetCalcPr", "sheetProtection", "protectedRanges", "scenarios",
		"autoFilter", "sortState", "dataConsolidate", "customSheetViews", "mergeCells", "phoneticPr", "conditionalFormatting", "dataValidations", "hyperlinks",
		"printOptions", "pageMargins", "pageSetup", "headerFooter", "rowBreaks", "colBreaks", "customProperties", "cellWatches", "ignoredErrors", "smartTags",
		"drawing", "legacyDrawing", "legacyDrawingHF", "picture", "oleObjects", "controls", "webPublishItems", "tableParts", "extLst"},
	"sheetView":  {"pane", "selection", "pivotSelection", "extLst"},
	"styleSheet": {"numFmts", "fonts", "fills", "borders", "cellStyleXfs", "cellXfs", "cellStyles", "dxfs", "tableStyles", "colors", "extLst"},
	"xf":         {"alignment", "protection", "extLst"},
}

// misplaced finds the elements that stand behind one they belong before. An
// element that is not in the list is left out.
func (b *book) misplaced() map[string]bool {
	out := map[string]bool{}
	var look func(n *node, depth int)
	look = func(n *node, depth int) {
		if n == nil || depth == 0 || n.space != nsMain || n.name == "sheetData" {
			return
		}
		last, order := -1, ordered[n.name]
		for _, k := range n.kids {
			if i := slices.Index(order, k.name); i >= 0 && k.space == nsMain {
				if i < last {
					out[k.name+" stands after "+order[last]] = true
				}
				last = max(last, i)
			}
			look(k, depth-1)
		}
	}
	for _, p := range b.parts {
		if p.doc.is("workbook") || p.doc.is("worksheet") || p.doc.is("styleSheet") {
			look(p.doc, 3)
		}
	}
	return out
}

// order refuses a file whose elements are out of order where those of the file
// before were not.
func (c *comparer) order() {
	was := c.a.misplaced()
	var found []string
	for what := range c.b.misplaced() {
		if !was[what] {
			found = append(found, what)
		}
	}
	sort.Strings(found)
	for _, what := range found {
		c.add("workbook", "its parts are not in the order Excel needs, "+what)
	}
}
