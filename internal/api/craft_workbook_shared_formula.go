package api

import (
	"archive/zip"
	"encoding/json"
	"encoding/xml"
	"io"
	"sort"
	"strconv"
)

type craftSharedFormulaGroup struct {
	master  nativeAgentEngineArea
	members []craftFormulaCell
	text    string // the master's formula text
	invalid bool
}

// Shared formula caches can only be compared independently of their formula
// bytes when the original group has one master and all members lie in its ref.
// Discover the complete group first so XML order cannot affect the judgment.
// The result maps each member of a valid group to the group's formula text.
func craftSharedFormulaCacheMembers(part *zip.File) (map[craftFormulaCell]string, error) {
	r, err := part.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	d := xml.NewDecoder(r)
	var stack []xml.Name
	var cell craftFormulaCell
	groups := map[uint64]*craftSharedFormulaGroup{}
	for {
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch node := token.(type) {
		case xml.StartElement:
			if len(stack) == 3 && node.Name == (xml.Name{Space: craftSpreadsheetNS, Local: "c"}) &&
				stack[1] == (xml.Name{Space: craftSpreadsheetNS, Local: "sheetData"}) &&
				stack[2] == (xml.Name{Space: craftSpreadsheetNS, Local: "row"}) {
				col, row, ok := nativeAgentEngineAddress(craftWorkbookAttr(node, "r"))
				if !ok {
					return nil, errCraftWorksheetXML
				}
				cell = craftFormulaCell{col, row}
			}
			if len(stack) == 4 && cell.row != 0 && node.Name == (xml.Name{Space: craftSpreadsheetNS, Local: "f"}) &&
				craftWorkbookAttr(node, "t") == "shared" {
				if err := craftObserveSharedFormula(d, node, cell, groups); err != nil {
					return nil, err
				}
				continue
			}
			stack = append(stack, node.Name)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, errCraftWorksheetXML
			}
			if len(stack) == 4 {
				cell = craftFormulaCell{}
			}
			stack = stack[:len(stack)-1]
		}
	}
	masters := make([]*craftSharedFormulaGroup, 0, len(groups))
	for _, group := range groups {
		if group.master != (nativeAgentEngineArea{}) {
			masters = append(masters, group)
		}
	}
	sort.Slice(masters, func(i, j int) bool { return masters[i].master.row1 < masters[j].master.row1 })
	// A workbook with too many intersecting row spans keeps the strict
	// projection. Bound comparison work even if all masters span one row.
	comparisons := 0
	for i, left := range masters {
		for _, right := range masters[i+1:] {
			if right.master.row1 > left.master.row2 {
				break
			}
			comparisons++
			if comparisons > 1_000_000 {
				return nil, nil
			}
			if left.master.col1 <= right.master.col2 && right.master.col1 <= left.master.col2 {
				left.invalid, right.invalid = true, true
			}
		}
	}
	out := map[craftFormulaCell]string{}
	for _, group := range groups {
		valid := !group.invalid && group.master != (nativeAgentEngineArea{})
		for _, member := range group.members {
			valid = valid && craftSharedFormulaContains(group.master, member)
		}
		if valid {
			for _, member := range group.members {
				out[member] = group.text
			}
		}
	}
	return out, nil
}

func craftObserveSharedFormula(d *xml.Decoder, node xml.StartElement, cell craftFormulaCell, groups map[uint64]*craftSharedFormulaGroup) error {
	field, err := craftReadCellXML(d, node, true)
	if err != nil {
		return err
	}
	id, err := strconv.ParseUint(craftWorkbookAttr(node, "si"), 10, 32)
	if err != nil {
		return nil
	}
	group := groups[id]
	if group == nil {
		group = &craftSharedFormulaGroup{}
		groups[id] = group
	}
	group.members = append(group.members, cell)
	ref := craftWorkbookAttr(node, "ref")
	if ref == "" {
		group.invalid = group.invalid || !field.textOnly || field.nonempty || len(node.Attr) != 2 || !craftUniqueFormulaCacheAttrs(node.Attr)
		return nil
	}
	rangeRef, ok := nativeAgentEngineRange(json.RawMessage(strconv.Quote(ref)))
	group.invalid = group.invalid || !field.textOnly || !field.nonempty || len(node.Attr) != 3 || !craftUniqueFormulaCacheAttrs(node.Attr) ||
		!ok || group.master != (nativeAgentEngineArea{}) || !craftSharedFormulaContains(rangeRef, cell)
	group.master = rangeRef
	group.text = field.text
	return nil
}

func craftSharedFormulaContains(area nativeAgentEngineArea, cell craftFormulaCell) bool {
	return cell.col >= area.col1 && cell.col <= area.col2 && cell.row >= area.row1 && cell.row <= area.row2
}
