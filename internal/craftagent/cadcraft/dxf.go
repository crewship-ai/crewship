package cadcraft

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The host's own reading of a DXF, for the independent check of what the
// engine saved (KONTRAKT 11.3). It reads group codes, never geometry: what a
// group means stays CADCraft's. It answers only "what did this save keep":
// the entities by handle with their groups, the table and object records,
// the header variables and the applications whose data an entity carries.

// errNotDXF is an input the host cannot read as an ASCII DXF.
var errNotDXF = errors.New("not an ASCII DXF")

// maxGroups bounds the groups read from one file (32 MiB of DXF is far below).
const maxGroups = 8 << 20

// entity is one graphical record keyed by its own handle.
type entity struct {
	Type string
	// Block is the block the entity belongs to; empty in model or paper space.
	Block string
	// Groups are the entity's groups after its handle, with pointers (owner,
	// reactors, dictionaries: the handles of non-graphical records, which a
	// CADCraft save renumbers) masked and numbers in canonical form.
	Groups []group
	// Apps are the applications whose extended data (1001) the entity carries.
	Apps []string
}

type group struct {
	Code  int
	Value string
}

// drawing is what the check compares.
type drawing struct {
	Entities map[string]*entity
	// Records counts the non-graphical records per "SECTION/TYPE".
	Records map[string]int
	// Names are the named table records, "TYPE/NAME" (layers, styles, apps…).
	Names map[string]bool
	// Header are the header variable names.
	Header map[string]bool
	// Tables are the named table records' groups ("TYPE/NAME"), pointers
	// masked; HeaderValues the header variables' values.
	Tables       map[string][]group
	HeaderValues map[string]string
	// Dangling counts the pointers to a handle no record of the file has.
	Dangling int
	// Foreign are the handles other applications' extended data (1005)
	// points to, outside CADCraft's own (matrix: "Přečíslování handle").
	Foreign []foreignRef
	// Measured names the entities each dimension measures, from the DIMASSOC
	// objects and CADCraft's own link data on the dimension.
	Measured map[string][]string
	// Links counts the DIMASSOC objects of each dimension, LinkDicts the
	// dictionaries that belong to it and hold nothing but such a link.
	Links, LinkDicts map[string]int
	// Classes are the C++ names of the class records, upper case.
	Classes map[string]bool
}

// dictionary is an OBJECTS dictionary while it is read: the entity it belongs
// to, if one, and the names of its entries.
type dictionary struct {
	owner   string
	owned   bool
	entries []string
}

// foreignRef is one handle another application's data holds.
type foreignRef struct {
	Entity, App string
	// Handle is the number as written; Target what it names ("LAYER/A-DOOR",
	// "entity 118").
	Handle, Target string
}

// pointer reports whether code is a group that holds the handle of another
// record (owner, soft/hard pointers, reactors, dictionary, xdata handle).
func pointer(code int) bool {
	return code == 105 || (code >= 320 && code <= 369) || (code >= 390 && code <= 399) || (code >= 480 && code <= 481) || code == 1005
}

// real reports whether code holds a floating point value.
func real(code int) bool {
	return (code >= 10 && code <= 59) || (code >= 110 && code <= 149) || (code >= 210 && code <= 239) || (code >= 460 && code <= 469) || (code >= 1010 && code <= 1059)
}

// canonical is a group's value as the check compares it. A pointer becomes
// what it points to (targets), not the handle's number: a CADCraft save
// renumbers every record that is not an entity, and the check must see that
// a reference still names the same layer, style or entity afterwards.
func canonical(code int, v string, targets map[string]string) string {
	v = strings.TrimSpace(v)
	if pointer(code) {
		h := normHandle(v)
		if h == "" {
			return "<null>"
		}
		if t, ok := targets[h]; ok {
			return "<" + t + ">"
		}
		return "<dangling>"
	}
	if real(code) {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return strconv.FormatFloat(f, 'g', 12, 64)
		}
	}
	return v
}

// anonymous reports whether a block is generated from its owner's model
// (dimension, table, hatch and group graphics: *D, *T, *U, *X…). CADCraft
// writes their content anew on every save, with new handles.
func anonymous(block string) bool {
	return strings.HasPrefix(block, "*") && !strings.HasPrefix(strings.ToUpper(block), "*MODEL_SPACE") && !strings.HasPrefix(strings.ToUpper(block), "*PAPER_SPACE")
}

func normHandle(v string) string {
	return strings.ToUpper(strings.TrimLeft(strings.TrimSpace(v), "0"))
}

// own reports whether an application's extended data is CADCraft's or
// AutoCAD's own; any other application's handles may be kept outside the file too.
func own(app string) bool {
	return app == "CADCRAFT" || strings.HasPrefix(app, "ACAD")
}

// targets names every record by what stays the same across a CADCraft save:
// an entity by its handle, a table record by its type and name, a block by
// its name, an object by its type. Generated (anonymous) blocks and their
// content are named by kind only, since a save writes them anew.
func targets(lines []string) map[string]string {
	out := map[string]string{}
	var section, recType, handle, name string
	var block string
	pendingSection := false
	flush := func() {
		if handle == "" {
			return
		}
		var t string
		switch {
		case section == "ENTITIES" || (section == "BLOCKS" && recType != "BLOCK" && recType != "ENDBLK"):
			t = "entity " + handle
			if anonymous(block) {
				t = "generated " + recType
			}
		case section == "TABLES" || recType == "BLOCK" || recType == "ENDBLK":
			n := strings.ToUpper(name)
			if anonymous(n) {
				n = "*"
			}
			t = recType + "/" + n
		default:
			t = section + "/" + recType
		}
		out[handle] = t
	}
	for i := 0; i+1 < len(lines); i += 2 {
		code, err := strconv.Atoi(strings.TrimSpace(lines[i]))
		if err != nil {
			break
		}
		v := strings.TrimSpace(lines[i+1])
		if code == 0 {
			flush()
			recType, handle, name = v, "", ""
			if v == "SECTION" {
				pendingSection = true
			}
			if v == "ENDSEC" {
				section = ""
			}
			if v == "ENDBLK" {
				block = ""
			}
			continue
		}
		switch {
		case pendingSection && code == 2:
			section, pendingSection = v, false
		case (code == 5 || (code == 105 && recType == "DIMSTYLE")) && handle == "":
			handle = normHandle(v)
		case code == 2 && name == "":
			name = v
			if recType == "BLOCK" {
				block = v
			}
		}
	}
	flush()
	return out
}

// parseDXF reads an ASCII DXF into the parts the check compares.
func parseDXF(raw []byte) (*drawing, error) {
	if len(raw) == 0 || bytes.IndexByte(raw, 0) >= 0 {
		return nil, errNotDXF
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines)/2 > maxGroups {
		return nil, errNotDXF
	}
	tg := targets(lines)
	canonical := func(code int, v string) string { return canonical(code, v, tg) }
	var curHandle, curApp, dimension string
	d := &drawing{Entities: map[string]*entity{}, Records: map[string]int{}, Names: map[string]bool{}, Header: map[string]bool{}, Tables: map[string][]group{}, HeaderValues: map[string]string{}, Measured: map[string][]string{}, Links: map[string]int{}, LinkDicts: map[string]int{}, Classes: map[string]bool{}}
	var dict *dictionary
	inList := false // between 102 {… and 102 }: reactors, not the owner
	endRecord := func() {
		if dict != nil && dict.owner != "" && len(dict.entries) == 1 && dict.entries[0] == "ACAD_DIMASSOC" {
			d.LinkDicts[dict.owner]++
		}
		dict, inList = nil, false
	}
	var section, block, recType string
	var cur *entity
	var rec []group // the current table record's groups until its name is read
	recKey, headerVar := "", ""
	pendingSection, inBlockHeader, nameDone := false, false, false
	seq := 0
	for i := 0; i+1 < len(lines); i += 2 {
		code, err := strconv.Atoi(strings.TrimSpace(lines[i]))
		if err != nil {
			return nil, fmt.Errorf("%w: group code %q at line %d", errNotDXF, strings.TrimSpace(lines[i]), i+1)
		}
		value := strings.TrimRight(lines[i+1], "\r")
		if code == 0 {
			endRecord()
			cur, inBlockHeader, nameDone = nil, false, false
			curHandle, curApp, dimension = "", "", ""
			rec, recKey = nil, ""
			recType = strings.TrimSpace(value)
			switch {
			case recType == "SECTION":
				pendingSection = true
			case recType == "ENDSEC" || recType == "EOF":
				section = ""
			case section == "BLOCKS" && recType == "BLOCK":
				inBlockHeader = true
				block = ""
			case section == "BLOCKS" && recType == "ENDBLK":
				block = ""
			case section == "ENTITIES" || section == "BLOCKS":
				if recType == "SEQEND" || recType == "VERTEX" || recType == "ATTRIB" {
					// Parts of their owner: their groups follow it in the file.
					continue
				}
				cur = &entity{Type: recType, Block: block}
				seq++
				d.Entities[fmt.Sprintf("?%d", seq)] = cur
			case section != "" && section != "HEADER":
				d.Records[section+"/"+recType]++
				if section == "OBJECTS" && recType == "DICTIONARY" {
					dict = &dictionary{}
				}
			}
			continue
		}
		if pendingSection && code == 2 {
			section, pendingSection = strings.TrimSpace(value), false
			continue
		}
		switch {
		case section == "HEADER" && code == 9:
			headerVar = strings.TrimSpace(value)
			d.Header[headerVar] = true
		case section == "HEADER" && headerVar != "":
			d.HeaderValues[headerVar] += " " + canonical(code, value)
		case inBlockHeader && code == 2:
			block = strings.TrimSpace(value)
		case section == "TABLES" && code == 2 && !nameDone && recType != "TABLE":
			recKey = recType + "/" + strings.ToUpper(strings.TrimSpace(value))
			d.Names[recKey] = true
			nameDone = true
			d.Tables[recKey] = append(rec, group{code, strings.TrimSpace(value)})
		case section == "TABLES" && recType != "TABLE" && code != 5 && code != 105:
			if recKey != "" {
				d.Tables[recKey] = append(d.Tables[recKey], group{code, canonical(code, value)})
			} else {
				rec = append(rec, group{code, canonical(code, value)})
			}
		case section == "CLASSES" && code == 2:
			d.Classes[strings.ToUpper(strings.TrimSpace(value))] = true
		case dict != nil && code == 102:
			inList = strings.HasPrefix(strings.TrimSpace(value), "{")
		case dict != nil && code == 330 && !inList && !dict.owned:
			dict.owned = true
			if h, ok := strings.CutPrefix(strings.Trim(canonical(code, value), "<>"), "entity "); ok {
				dict.owner = h
			}
		case dict != nil && code == 3:
			dict.entries = append(dict.entries, strings.ToUpper(strings.TrimSpace(value)))
		case section == "OBJECTS" && recType == "DIMASSOC" && (code == 330 || code == 331):
			h, ok := strings.CutPrefix(strings.Trim(canonical(code, value), "<>"), "entity ")
			if ok && code == 330 {
				dimension = h
				d.Links[h]++
			} else if ok && dimension != "" {
				d.Measured[dimension] = append(d.Measured[dimension], h)
			}
		case cur != nil && code == 5 && len(cur.Groups) == 0:
			h := strings.ToUpper(strings.TrimLeft(strings.TrimSpace(value), "0"))
			for k, e := range d.Entities {
				if e == cur {
					delete(d.Entities, k)
					break
				}
			}
			if _, dup := d.Entities[h]; dup || h == "" {
				return nil, fmt.Errorf("%w: duplicate or empty handle %q", errNotDXF, h)
			}
			d.Entities[h] = cur
			curHandle = h
		case cur != nil:
			if code == 1001 {
				curApp = strings.ToUpper(strings.TrimSpace(value))
				cur.Apps = append(cur.Apps, curApp)
			}
			c := canonical(code, value)
			if code == 1005 && curApp != "" && !own(curApp) && c != "<null>" {
				d.Foreign = append(d.Foreign, foreignRef{Entity: curHandle, App: curApp, Handle: normHandle(value), Target: strings.Trim(c, "<>")})
			}
			if h, ok := strings.CutPrefix(strings.Trim(c, "<>"), "entity "); ok && code == 1005 && curApp == "CADCRAFT" && cur.Type == "DIMENSION" {
				d.Measured[curHandle] = append(d.Measured[curHandle], h)
			}
			cur.Groups = append(cur.Groups, group{code, c})
		}
		if pointer(code) && strings.TrimSpace(value) != "" && canonical(code, value) == "<dangling>" {
			d.Dangling++
		}
	}
	endRecord()
	return d, nil
}

// diff is how two drawings differ, entity by entity.
type diff struct {
	Changed, Added, Removed []string
}

func (f diff) empty() bool { return len(f.Changed) == 0 && len(f.Added) == 0 && len(f.Removed) == 0 }

// entityDiff compares the entities outside anonymous blocks by handle.
func entityDiff(a, b *drawing) diff {
	var f diff
	for h, ea := range a.Entities {
		if anonymous(ea.Block) {
			continue
		}
		eb, ok := b.Entities[h]
		switch {
		case !ok:
			f.Removed = append(f.Removed, h)
		case !sameEntity(ea, eb):
			f.Changed = append(f.Changed, h)
		}
	}
	for h, eb := range b.Entities {
		if anonymous(eb.Block) {
			continue
		}
		if _, ok := a.Entities[h]; !ok {
			f.Added = append(f.Added, h)
		}
	}
	for _, s := range [][]string{f.Changed, f.Added, f.Removed} {
		sort.Slice(s, func(i, j int) bool { return handleLess(s[i], s[j]) })
	}
	return f
}

func handleLess(a, b string) bool {
	x, ex := strconv.ParseUint(a, 16, 64)
	y, ey := strconv.ParseUint(b, 16, 64)
	if ex != nil || ey != nil {
		return a < b
	}
	return x < y
}

func sameEntity(a, b *entity) bool {
	if a.Type != b.Type || a.Block != b.Block || len(a.Groups) != len(b.Groups) {
		return false
	}
	for i := range a.Groups {
		if a.Groups[i] != b.Groups[i] {
			return false
		}
	}
	return true
}

// sameShape reports whether an entity has the same geometry in both drawings:
// its coordinates, sizes and angles, not its layer or colour. Zeros are left
// out, since a first save writes the ones another program left out.
func sameShape(a, b *entity) bool {
	if a == nil || b == nil {
		return a == b
	}
	shape := func(e *entity) []group {
		var out []group
		for _, g := range e.Groups {
			linetypeScale := g.Code == 48
			if (g.Code >= 10 && g.Code <= 59 && !linetypeScale || g.Code == 90) && g.Value != "0" {
				out = append(out, g)
			}
		}
		return out
	}
	return a.Type == b.Type && sameGroups(shape(a), shape(b))
}

// recordDiff names the table records and header variables that differ:
// "LAYER/A-DOOR" for a changed or new layer, "$LUPREC" for a header value.
// Header variables a save sets itself (handle seed, dates) are left out.
func recordDiff(a, b *drawing) (tables, header []string) {
	for k, gb := range b.Tables {
		ga, ok := a.Tables[k]
		if !ok || !sameGroups(ga, gb) {
			tables = append(tables, k)
		}
	}
	for k := range a.Tables {
		if _, ok := b.Tables[k]; !ok {
			tables = append(tables, k)
		}
	}
	for k, v := range b.HeaderValues {
		if k == "$HANDSEED" || strings.HasPrefix(k, "$TD") || strings.HasPrefix(k, "$FINGERPRINT") || strings.HasPrefix(k, "$VERSIONGUID") {
			continue
		}
		if a.HeaderValues[k] != v {
			header = append(header, k)
		}
	}
	sort.Strings(tables)
	sort.Strings(header)
	return tables, header
}

func sameGroups(a, b []group) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// DiffEntities names the entities (outside generated blocks) that differ
// between two DXF files by handle: changed, added and removed. Pointers
// compare by what they name, so a save's renumbering of other records is
// not a change. For evidence and tests (cadcrafttest).
func DiffEntities(a, b []byte) (changed, added, removed []string, err error) {
	da, err := parseDXF(a)
	if err != nil {
		return nil, nil, nil, err
	}
	db, err := parseDXF(b)
	if err != nil {
		return nil, nil, nil, err
	}
	f := entityDiff(da, db)
	return f.Changed, f.Added, f.Removed, nil
}
