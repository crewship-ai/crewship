package cadcraft

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// verify is the host's own check that a CADCraft save of base kept
// everything a call of tool may not change (KONTRAKT 4, Adapter.Verify). It
// does not trust the engine's word and it does not know what the drawing
// means; it reads group codes:
//
//   - every entity of base (outside generated anonymous blocks) is still
//     there under its own handle, unless the tool removes entities and the
//     call named it (erase, block);
//   - an entity keeps every application's extended data (1001) it carried;
//   - no table, object or class record type has fewer records, and every
//     named table record (layer, style, application, block…) is still there,
//     except the one a rename renamed and a dimension's own geometry block
//     when the dimension was drawn anew or erased (dimensionChanges);
//   - every header variable is still there, except the extents, which are
//     measured from the entities;
//   - no entity type in base has fewer entities, except for a removing tool;
//   - no pointer names a record the file lacks unless one did already, and
//     every handle another application's data holds names the same record.
//
// A CADCraft save renumbers the handles of non-graphical records and writes
// generated blocks anew on every save (matrix: "Uložení DXF"); pointers are
// therefore compared masked, and generated block content is not compared.
func verify(tool string, params json.RawMessage, base, candidate []byte) error {
	a, err := parseDXF(base)
	if err != nil {
		return craftagent.Refuse(craftagent.ReasonLostFidelity, map[string]any{"part": "base", "error": err.Error()})
	}
	b, err := parseDXF(candidate)
	if err != nil {
		return craftagent.Refuse(craftagent.ReasonLostFidelity, map[string]any{"part": "candidate", "error": err.Error()})
	}
	lost := losses(tool, params, a, b)
	if len(lost) == 0 {
		return nil
	}
	if len(lost) > 20 {
		lost = append(lost[:20], fmt.Sprintf("… and %d more", len(lost)-20))
	}
	return craftagent.Refuse(craftagent.ReasonLostFidelity, map[string]any{"parts": lost})
}

// removing names the tools that may take entities out of model space, and
// only those the call names in "handles".
var removing = map[string]bool{"erase": true, "block": true}

func losses(tool string, params json.RawMessage, a, b *drawing) []string {
	var lost []string
	named := paramHandles(params)
	dims := dimensionChanges(tool, params, named, a, b)
	for h, ea := range a.Entities {
		if anonymous(ea.Block) || strings.HasPrefix(h, "?") {
			continue
		}
		eb, ok := b.Entities[h]
		if !ok {
			if !removing[tool] || !named[h] {
				lost = append(lost, "entity "+h+" ("+ea.Type+")")
			}
			continue
		}
		for _, app := range ea.Apps {
			if !slices.Contains(eb.Apps, app) && !(app == "CADCRAFT" && dims.unlinks[h]) {
				lost = append(lost, "extended data "+app+" of entity "+h)
			}
		}
	}
	for k, n := range a.Records {
		if b.Records[k] < n-dims.records[k] {
			lost = append(lost, fmt.Sprintf("records %s: %d of %d", k, b.Records[k], n))
		}
	}
	renamed, renamedTo := "", ""
	if tool == "rename" {
		var p struct {
			Table, From, To string
		}
		if json.Unmarshal(params, &p) == nil {
			renamed = strings.ToUpper(p.Table) + "/" + strings.ToUpper(p.From)
			renamedTo = strings.ToUpper(p.Table) + "/" + strings.ToUpper(p.To)
		}
	}
	for name := range a.Names {
		if dims.names[name] {
			continue
		}
		if !b.Names[name] && !(strings.EqualFold(name, renamed) && b.Names[renamedTo] && !a.Names[renamedTo]) {
			lost = append(lost, "table record "+name)
		}
	}
	for v := range a.Header {
		if v == "$EXTMIN" || v == "$EXTMAX" {
			continue // measured from the entities; CADCraft writes none for an empty drawing
		}
		if !b.Header[v] {
			lost = append(lost, "header variable "+v)
		}
	}
	if b.Dangling > a.Dangling {
		lost = append(lost, fmt.Sprintf("pointers to records that are not in the file: %d (base %d)", b.Dangling, a.Dangling))
	}
	// Another application's handles still name the same records (a save
	// renumbers records that are not entities and must carry their pointers).
	kept := map[string]int{}
	for _, r := range b.Foreign {
		kept[r.Entity+"|"+r.App+"|"+r.Target]++
	}
	for _, r := range a.Foreign {
		if _, ok := b.Entities[r.Entity]; !ok {
			continue
		}
		if renamed != "" && strings.EqualFold(r.Target, renamed) {
			r.Target = renamedTo
		}
		k := r.Entity + "|" + r.App + "|" + r.Target
		if kept[k] == 0 {
			lost = append(lost, "reference of "+r.App+" on entity "+r.Entity+" to "+r.Target)
			continue
		}
		kept[k]--
	}
	if !removing[tool] {
		ta, tb := typeCounts(a), typeCounts(b)
		for t, n := range ta {
			if tb[t] < n {
				lost = append(lost, fmt.Sprintf("entities %s: %d of %d", t, tb[t], n))
			}
		}
	}
	if tool == drawTool {
		lost = append(lost, drawLosses(params, a, b)...)
	}
	sort.Strings(lost)
	return lost
}

func typeCounts(d *drawing) map[string]int {
	out := map[string]int{}
	for _, e := range d.Entities {
		if !anonymous(e.Block) {
			out[e.Type]++
		}
	}
	return out
}

// paramHandles are the objects a call names (namedHandles), to look up.
func paramHandles(params json.RawMessage) map[string]bool {
	out := map[string]bool{}
	for _, h := range namedHandles(params) {
		out[h] = true
	}
	return out
}

// renumberedForeign names the handles another application keeps that a save
// renumbered: inside the file they still name the same record (verify), but
// a system outside the file that stored the number will not find it.
func renumberedForeign(a, b *drawing) []string {
	now := map[string]string{}
	for _, r := range b.Foreign {
		now[r.Entity+"|"+r.App+"|"+r.Target] = r.Handle
	}
	var out []string
	seen := map[string]bool{}
	for _, r := range a.Foreign {
		k := r.Entity + "|" + r.App + "|" + r.Target
		if h, ok := now[k]; ok && h != r.Handle && !seen[k] {
			seen[k] = true
			out = append(out, fmt.Sprintf("%s data on entity %s points to %s, renumbered %s → %s", r.App, r.Entity, r.Target, r.Handle, h))
		}
	}
	sort.Strings(out)
	return out
}

// allowance is what of base a call may take away because a dimension was
// drawn anew or erased.
type allowance struct {
	names   map[string]bool // table records
	records map[string]int  // how many records of a type may go
	unlinks map[string]bool // dimensions that may lose CADCraft's own link data
}

// dimensionChanges: CADCraft draws a dimension's geometry in an anonymous
// block and writes a new one (*D1 becomes *D8) whenever the dimension
// changes, also because the object it measures changed. The old block may go
// only when its dimension is still there and owns a new, populated block no
// other dimension uses, and the call had a reason to draw it anew. With
// erase, the block of an erased dimension goes with it, and so do the records
// that linked a dimension to an erased object: its own ones, never another's.
func dimensionChanges(tool string, params json.RawMessage, named map[string]bool, a, b *drawing) allowance {
	out := allowance{names: map[string]bool{}, records: map[string]int{}, unlinks: map[string]bool{}}
	populated := map[string]bool{}
	referenced := map[string]int{}
	for _, e := range b.Entities {
		populated[e.Block] = true
		referenced[dimensionBlock(e)]++
	}
	unlink := func(h string) {
		out.records["OBJECTS/DIMASSOC"] += max(0, a.Links[h]-b.Links[h])
		out.records["OBJECTS/DICTIONARY"] += max(0, a.LinkDicts[h]-b.LinkDicts[h])
		if b.Records["OBJECTS/DIMASSOC"] == 0 && a.Classes[dimAssocClass] && !b.Classes[dimAssocClass] {
			out.records["CLASSES/CLASS"] = 1
		}
	}
	for h, ea := range a.Entities {
		if ea.Type != "DIMENSION" || anonymous(ea.Block) {
			continue
		}
		before, eb := dimensionBlock(ea), b.Entities[h]
		measured := slices.Concat(a.Measured[h], b.Measured[h])
		if eb == nil {
			if tool != "erase" || !named[h] {
				continue
			}
			if before != "" && referenced[before] == 0 {
				out.names["BLOCK_RECORD/"+before] = true
				out.records["TABLES/BLOCK_RECORD"]++
			}
			unlink(h)
			continue
		}
		if tool == "erase" && slices.ContainsFunc(measured, func(x string) bool { return named[x] && b.Entities[x] == nil }) {
			out.unlinks[h] = true
			unlink(h)
		}
		// A reason to draw it anew: the call names the dimension, or it changed
		// an object the dimension measures. stretch names an area instead of
		// objects, and draws anew the dimensions that reach into it, as
		// stretchedDimension expects them.
		followed := tool != "dimedit" && tool != "dimtedit" && slices.ContainsFunc(measured, func(x string) bool {
			return (named[x] || tool == "stretch") && !sameShape(a.Entities[x], b.Entities[x])
		})
		if !named[h] && !followed && (tool != "stretch" || !reaches(a, h, params) || !stretchedDimension(h, params, a, b)) {
			continue
		}
		after := dimensionBlock(eb)
		if before == "" || after == "" || before == after || referenced[before] != 0 || referenced[after] != 1 || !populated[after] {
			continue
		}
		if key := "BLOCK_RECORD/" + after; b.Names[key] && !a.Names[key] {
			out.names["BLOCK_RECORD/"+before] = true
		}
	}
	return out
}

// dimAssocClass is the class of the objects that link a dimension to what it
// measures. The class record goes with the last of them.
const dimAssocClass = "ACDBDIMASSOC"

// reaches reports whether the drawn dimension h reaches into the area of a
// stretch: the box around its own points and its generated graphics, wider by
// the length of its text, which has only one point of its own.
func reaches(d *drawing, h string, params json.RawMessage) bool {
	area := stretchPoints(params)
	if len(area) == 0 {
		return false
	}
	own := emptyBox()
	margin := 0.0
	add := func(e *entity) {
		x := map[int]float64{}
		height, letters := 0.0, 0
		for _, g := range e.Groups {
			switch {
			case g.Code >= 10 && g.Code <= 18:
				x[g.Code], _ = strconv.ParseFloat(g.Value, 64)
			case g.Code >= 20 && g.Code <= 28:
				if left, ok := x[g.Code-10]; ok {
					y, _ := strconv.ParseFloat(g.Value, 64)
					own.add(left, y)
				}
			case g.Code == 40:
				height, _ = strconv.ParseFloat(g.Value, 64)
			case g.Code == 1:
				letters = len([]rune(g.Value))
			}
		}
		if e.Type == "TEXT" || e.Type == "MTEXT" {
			margin = max(margin, height*float64(letters))
		}
	}
	add(d.Entities[h])
	if block := dimensionBlock(d.Entities[h]); block != "" {
		for _, e := range d.Entities {
			if e.Block == block {
				add(e)
			}
		}
	}
	in := emptyBox()
	for _, p := range area {
		in.add(p[0], p[1])
	}
	return own.x0-margin <= in.x1 && own.x1+margin >= in.x0 && own.y0-margin <= in.y1 && own.y1+margin >= in.y0
}

// dimensionBlock is the generated block that holds a dimension's geometry.
func dimensionBlock(e *entity) string {
	if e == nil || e.Type != "DIMENSION" {
		return ""
	}
	for _, g := range e.Groups {
		if g.Code == 2 && strings.HasPrefix(g.Value, "*D") && len(g.Value) > 2 && strings.Trim(g.Value[2:], "0123456789") == "" {
			return g.Value
		}
	}
	return ""
}
