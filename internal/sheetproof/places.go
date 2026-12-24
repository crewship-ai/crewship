package sheetproof

import (
	"errors"
	"strconv"
	"strings"
)

// The places of a workbook that hold a formula or an address are known by name,
// and lines.go moves them. An address found anywhere else stops the change,
// because nobody would notice that it did not move. The check has limits: it
// does not look into free text, the words of a list and colours (freeAttrs,
// freeTexts), and in the shapes and colours of drawings and charts it knows an
// address only by its $ or !, since FFA100 is a colour there.

// movedAttrs and movedTexts are what lines.go moves or refuses to leave behind.
var movedAttrs = map[string]bool{
	"mergeCell ref": true, "hyperlink ref": true, "hyperlink location": true, "conditionalFormatting sqref": true, "cfvo val": true,
	"dataValidation sqref": true, "autoFilter ref": true, "table ref": true, "comment ref": true,
	// Where the sheet is scrolled to and the cursor stands. The file must say
	// the same as before.
	"sheetView topLeftCell": true, "pane topLeftCell": true, "selection activeCell": true, "selection sqref": true,
}

var movedTexts = map[string]bool{
	nsMain + " formula": true, nsMain + " formula1": true, nsMain + " formula2": true, nsMain + " calculatedColumnFormula": true,
	nsMain + " totalsRowFormula": true, nsMain + " definedName": true, nsChart + " f": true,
}

// freeAttrs hold words, names and colours that can look like an address: the
// colour FFA10000, the rule top10, a column named Q1.
var freeAttrs = map[string]bool{
	"name": true, "displayName": true, "uniqueName": true, "codeName": true, "comment": true, "description": true, "descr": true, "title": true,
	"prompt": true, "promptTitle": true, "error": true, "errorTitle": true, "tooltip": true, "display": true, "text": true,
	"type": true, "operator": true, "timePeriod": true, "iconSet": true, "rgb": true, "formatCode": true, "uri": true,
	"password": true, "hashValue": true, "saltValue": true, "algorithmName": true,
	"totalsRowLabel": true, "totalsRowFunction": true, "dataCellStyle": true, "headerRowCellStyle": true, "totalsRowCellStyle": true,
	"filter val": true, "customFilter val": true,
}

var freeTexts = map[string]bool{
	nsDrawing + " t": true, nsChart + " v": true, nsChart + " formatCode": true,
	nsMain + " oddHeader": true, nsMain + " oddFooter": true, nsMain + " evenHeader": true, nsMain + " evenFooter": true, nsMain + " firstHeader": true, nsMain + " firstFooter": true,
}

// addresses: the text holds a reference, or can't be read as a formula.
func addresses(text string) bool {
	found := false
	_, err := eachRef(text, "", func(string, *span) error { found = true; return nil })
	return found || err != nil
}

// strangeAttr names an attribute of n that holds an address nobody moves, or "".
func strangeAttr(n *node) string {
	for _, a := range n.attrs {
		free := false
		switch {
		case a.space == "":
			free = freeAttrs[a.name] || freeAttrs[n.name+" "+a.name] || n.space == nsMain && movedAttrs[n.name+" "+a.name] ||
				(n.space == nsDrawing || n.space == nsChart) && !strings.ContainsAny(a.value, "!$")
		case a.space == nsRel: // the names of relationships
			free = true
		case a.name == "uid": // {00A10B20-...}
			free = strings.HasPrefix(a.space, "http://schemas.microsoft.com/office/spreadsheetml/")
		case a.name == "Ignorable": // x14ac xr2
			free = a.space == nsMC
		}
		if !free && addresses(a.value) {
			return n.name + " " + a.name
		}
	}
	return ""
}

// strange names a place in n that holds an address nobody moves, or "".
func strange(n *node) string {
	if why := strangeAttr(n); why != "" {
		return why
	}
	if key := n.space + " " + n.name; !movedTexts[key] && !freeTexts[key] && addresses(n.text) {
		return n.name
	}
	for _, k := range n.kids {
		if why := strange(k); why != "" {
			return why
		}
	}
	return ""
}

// known refuses a workbook that holds an address in a place lines.go does not
// know. unplain has already refused parts of kinds this package does not read.
func (b *book) known() error {
	refuse := func(why string) error {
		return errors.New("this workbook holds an address in a place that can't be moved safely (" + why + ")")
	}
	if why := strangeAttr(b.main.doc); why != "" {
		return refuse(why)
	}
	for _, k := range b.main.doc.kids {
		if k.is("sheets") {
			continue
		}
		if why := strange(k); why != "" {
			return refuse(why)
		}
	}
	for _, s := range b.sheets {
		if why := strangeAttr(s.part.doc); why != "" {
			return refuse(why)
		}
		for _, list := range s.rest {
			for _, n := range list {
				if why := strange(n); why != "" {
					return refuse(why)
				}
			}
		}
		for r, c := range s.cells {
			if c.formula == nil {
				continue
			}
			for _, a := range c.formula.attrs {
				switch a.name {
				case "t", "ref", "si", "ca", "aca", "space":
				default: // a data table keeps the addresses of its inputs here
					return refuse("formula " + a.name + " in " + Quoted(s.name, r.String()))
				}
			}
			switch c.formula.get("t") {
			case "", "normal", "array", "shared":
			default:
				return refuse("formula in " + Quoted(s.name, r.String()))
			}
		}
		for _, r := range s.part.rels {
			switch short := strings.TrimPrefix(r.kind, relDoc); short {
			case "drawing", "table":
				p := b.parts[r.target]
				if why := strange(p.doc); why != "" {
					return refuse(why)
				}
				for _, q := range p.rels {
					if strings.TrimPrefix(q.kind, relDoc) == "chart" {
						if why := strange(b.parts[q.target].doc); why != "" {
							return refuse(why)
						}
					}
				}
			}
		}
	}
	return nil
}

// thresholds are the values of colour scales, data bars and icon sets. One that
// is no number is a formula, whatever its type says.
func (b *book) thresholds(n *node, move func(*node) error) error {
	var list []*node
	n.find(nsMain, "cfvo", &list)
	for _, k := range list {
		for i := range k.attrs {
			a := &k.attrs[i]
			if a.space != "" || a.name != "val" {
				continue
			}
			if _, err := strconv.ParseFloat(a.value, 64); err == nil {
				continue
			}
			f := &node{text: a.value}
			if err := move(f); err != nil {
				return err
			}
			a.value = f.text
		}
	}
	return nil
}

// dropOrder forgets the order of calculation, which names cells by address. A
// program that opens the file works it out again, so the file after may only
// leave it out.
func (b *book) dropOrder() {
	var kept []relationship
	for _, r := range b.main.rels {
		if r.kind == relDoc+"calcChain" && !r.external {
			delete(b.parts, r.target)
			continue
		}
		kept = append(kept, r)
	}
	b.main.rels = kept
}
