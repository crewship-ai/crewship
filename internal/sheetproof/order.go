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
	"sheetPr":    {"tabColor", "outlinePr", "pageSetUpPr"},
	"border":     {"start", "end", "left", "right", "top", "bottom", "diagonal", "vertical", "horizontal"},
	"sheetView":  {"pane", "selection", "pivotSelection", "extLst"},
	"styleSheet": {"numFmts", "fonts", "fills", "borders", "cellStyleXfs", "cellXfs", "cellStyles", "dxfs", "tableStyles", "colors", "extLst"},
	"xf":         {"alignment", "protection", "extLst"},
}

// misplaced counts the elements of one part that stand behind one they belong
// before. An element that is not in the list is left out.
func misplaced(p *part) map[string]int {
	out := map[string]int{}
	var look func(n *node, depth int)
	look = func(n *node, depth int) {
		if n == nil || depth == 0 || n.space != nsMain || n.name == "sheetData" {
			return
		}
		last, order := -1, ordered[n.name]
		for _, k := range n.kids {
			if i := slices.Index(order, k.name); i >= 0 && k.space == nsMain {
				if i < last {
					out[k.name+" stands after "+order[last]]++
				}
				last = max(last, i)
			}
			look(k, depth-1)
		}
	}
	if p != nil {
		look(p.doc, 3)
	}
	return out
}

// order refuses a part with elements out of order that the same part did not
// have before. Whose part it was is for the caller to say, not for its file
// name: the engine names the files anew. A new sheet has no part before.
func (c *comparer) order(where string, before, after *part) {
	was := misplaced(before)
	var found []string
	for what, n := range misplaced(after) {
		if n > was[what] {
			found = append(found, what)
		}
	}
	sort.Strings(found)
	for _, what := range found {
		c.add(where, "its parts are not in the order Excel needs, "+what)
	}
}
