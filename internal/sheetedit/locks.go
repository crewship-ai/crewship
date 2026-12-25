package sheetedit

import (
	"fmt"
	"strconv"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// The engine does not check every protection, so the request is held to it here,
// before the engine runs. Where Excel looks closer this refuses more: a sheet
// that locks objects locks all its charts, also one unlocked by itself.

func locked(param, format string, args ...any) error {
	return &Problem{Param: param, Why: fmt.Sprintf(format, args...), Locked: true}
}

// lockedStructure is what a request does to the list of sheets, which the
// workbook protects.
func (p *planner) lockedStructure() error {
	for _, t := range p.all {
		if t.entry == nil {
			continue
		}
		e, field := t.entry, ""
		switch {
		case e.deleted:
			field = "delete"
		case t.before == "" || e.name != t.before:
			field = "name"
		case e.place > 0:
			field = "position"
		case e.hidden != nil && *e.hidden != t.hidden:
			field = "hidden"
		case e.tab != nil:
			field = "tab_color"
		default:
			continue
		}
		return locked(e.param+"."+field, "the structure of this workbook is protected: its sheets can't be added, renamed, moved, hidden, shown, coloured or deleted")
	}
	return nil
}

// locks holds each entry to the protection of its sheet.
func (p *planner) locks() error {
	for _, t := range p.kept {
		if t.entry == nil {
			continue
		}
		e := t.entry
		var l sheetproof.Locks // a new sheet has none
		if t.outline != nil {
			l = t.outline.Locks
		}
		for _, c := range e.charts {
			if l.Objects {
				return locked(c.param, "sheet %q is protected and its protection locks objects, so its charts can't be added or changed", t.before)
			}
			if c.moveTo != "" {
				to, err := p.after(c.param+".move_to", c.moveTo)
				if err != nil {
					return err
				}
				if to.outline != nil && to.outline.Locks.Objects {
					return locked(c.param+".move_to", "sheet %q is protected and its protection locks objects, so no chart can be put on it", to.before)
				}
			}
		}
		if !l.On {
			continue
		}
		if len(e.merge) > 0 || len(e.unmerge) > 0 {
			field := ".merge"
			if len(e.merge) == 0 {
				field = ".unmerge"
			}
			return locked(e.param+field, "sheet %q is protected, so its cells can't be merged or split", t.before)
		}
		if e.tab != nil {
			return locked(e.param+".tab_color", "sheet %q is protected, so its tab can't be coloured", t.before)
		}
		if e.print != nil {
			return locked(e.param+".print", "sheet %q is protected, so how it prints can't be changed", t.before)
		}
		if l.Columns && len(e.widths) > 0 {
			return locked(e.param+".widths", "sheet %q is protected and its protection locks column widths", t.before)
		}
		if l.Formats && len(e.formats) > 0 {
			return locked(e.param+".formats", "sheet %q is protected and its protection locks the format of cells", t.before)
		}
		for _, b := range e.cells {
			for i, line := range b.values {
				for j := range line {
					if l.Cell(b.col+j, b.row+i) {
						return locked(b.param+".values["+strconv.Itoa(i)+"]["+strconv.Itoa(j)+"]", "sheet %q is protected and %s%d is a locked cell", t.before, sheetproof.ColumnName(b.col+j), b.row+i)
					}
				}
			}
		}
	}
	return nil
}
