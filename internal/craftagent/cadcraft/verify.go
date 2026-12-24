package cadcraft

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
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
//     except the one a rename renamed;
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
			if !slices.Contains(eb.Apps, app) {
				lost = append(lost, "extended data "+app+" of entity "+h)
			}
		}
	}
	for k, n := range a.Records {
		if b.Records[k] < n {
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
	replaced := replacedDimensionBlocks(tool, named, a, b)
	for name := range a.Names {
		if replaced[name] {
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

// paramHandles are the handles a call names in its "handles" parameter, upper
// case without leading zeros.
func paramHandles(params json.RawMessage) map[string]bool {
	var p struct {
		Handles []string `json:"handles"`
	}
	out := map[string]bool{}
	if json.Unmarshal(params, &p) == nil {
		for _, h := range p.Handles {
			out[strings.ToUpper(strings.TrimLeft(strings.TrimSpace(h), "0"))] = true
		}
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

// A dimension edit can regenerate the anonymous geometry block, e.g. *D1
// becomes *D8. Only the requested dimension may retire its block, and it
// must now own a new, populated geometry block in the same file.
func replacedDimensionBlocks(tool string, named map[string]bool, a, b *drawing) map[string]bool {
	if tool != "dimedit" && tool != "dimtedit" {
		return nil
	}
	geometry := func(e *entity) string {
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
	populated := map[string]bool{}
	referenced := map[string]int{}
	for _, e := range b.Entities {
		populated[e.Block] = true
		referenced[geometry(e)]++
	}
	out := map[string]bool{}
	for h := range named {
		before, after := geometry(a.Entities[h]), geometry(b.Entities[h])
		if before == "" || after == "" || before == after || referenced[before] != 0 || referenced[after] != 1 || !populated[after] {
			continue
		}
		key := "BLOCK_RECORD/" + after
		if b.Names[key] && !a.Names[key] {
			out["BLOCK_RECORD/"+before] = true
		}
	}
	return out
}
