package sheetpatch

import (
	"bytes"
	"cmp"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// filterName is the hidden name a program gives the cells of a sheet's filter.
const filterName = "_xlnm._FilterDatabase"

// patchFilter is a worksheet with the filter f in place of the one it had. rows
// are the rows it settles, true for one it hides.
func patchFilter(body []byte, f sheetproof.Filter, rows map[int]bool) ([]byte, error) {
	root, err := parse(body, 3)
	if err != nil {
		return nil, err
	}
	data := root.child("sheetData")
	if !root.is("worksheet") || data == nil {
		return nil, ErrUnreadable
	}
	out, err := hideRows(root, data, rows)
	if err != nil {
		return nil, err
	}
	text := []byte(nil)
	if !f.Off {
		text = filterElement(data.prefix(), f)
	}
	if old := root.child("autoFilter"); old != nil {
		out = append(out, splice{old.start, old.end, text})
	} else {
		at := data.end
		for _, name := range []string{"sheetCalcPr", "sheetProtection", "protectedRanges", "scenarios"} {
			if k := root.child(name); k != nil {
				at = max(at, k.end)
			}
		}
		out = append(out, splice{at, at, text})
	}
	return spliced(body, out), nil
}

func filterElement(p string, f sheetproof.Filter) []byte {
	var out bytes.Buffer
	out.WriteString(`<` + p + `autoFilter ref="` + f.Area.String() + `"`)
	if len(f.Show) == 0 {
		out.WriteString(`/>`)
		return out.Bytes()
	}
	out.WriteString(`>`)
	show := slices.SortedFunc(slices.Values(f.Show), func(a, b sheetproof.Shown) int { return cmp.Compare(a.Col, b.Col) })
	for _, s := range show {
		out.WriteString(`<` + p + `filterColumn colId="` + strconv.Itoa(s.Col-f.Col1) + `"><` + p + `filters`)
		if s.Blanks {
			out.WriteString(` blank="1"`)
		}
		out.WriteString(`>`)
		for _, v := range s.Values {
			out.WriteString(`<` + p + `filter val="` + escape(sheetproof.FilterValue(v)) + `"/>`)
		}
		out.WriteString(`</` + p + `filters></` + p + `filterColumn>`)
	}
	out.WriteString(`</` + p + `autoFilter>`)
	return out.Bytes()
}

// hideRows hides and shows rows. A row the file does not list is written only to
// be hidden.
func hideRows(root, data *element, rows map[int]bool) ([]splice, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	var missing []int
	for n, hide := range rows {
		if hide {
			missing = append(missing, n)
		}
	}
	slices.Sort(missing)
	p := data.prefix()
	var out []splice
	var fresh bytes.Buffer
	next, last := 0, 0
	until := func(before int) error {
		for ; next < len(missing) && (before == 0 || missing[next] < before); next++ {
			if v := strings.TrimSpace(root.child("sheetFormatPr").get("zeroHeight")); v != "" && v != "0" && v != "false" {
				return refuse("a sheet hides every row it does not list, and row %d of the filter is one of them", missing[next])
			}
			fresh.WriteString(`<` + p + `row r="` + strconv.Itoa(missing[next]) + `" hidden="1"/>`)
		}
		return nil
	}
	for _, row := range data.kids {
		n, err := strconv.Atoi(row.get("r"))
		if err != nil || !row.is("row") || n <= last {
			return nil, refuse("its rows are written without their numbers")
		}
		last = n
		if err := until(n); err != nil {
			return nil, err
		}
		if fresh.Len() > 0 {
			out = append(out, splice{row.start, row.start, bytes.Clone(fresh.Bytes())})
			fresh.Reset()
		}
		if next < len(missing) && missing[next] == n {
			next++
		}
		hide, asked := rows[n]
		v := strings.TrimSpace(row.get("hidden"))
		if is := v == "1" || v == "true"; !asked || is == hide {
			continue
		}
		value := dropped
		if hide {
			value = "1"
		}
		out = append(out, splice{row.start, row.start + int64(len(row.open())), row.with([2]string{"hidden", value})})
	}
	if err := until(0); err != nil {
		return nil, err
	}
	if fresh.Len() == 0 {
		return out, nil
	}
	if data.selfClosed() {
		return append(out, splice{data.start, data.end, slices.Concat(data.open(), []byte(">"), fresh.Bytes(), []byte("</"+data.tag()+">"))}), nil
	}
	return append(out, splice{data.closing, data.closing, bytes.Clone(fresh.Bytes())}), nil
}

// nameFilter is the workbook part where the hidden name of the sheet's filter
// names its cells, or is gone with the filter. A name that is right keeps its bytes.
func nameFilter(body []byte, sheet string, f sheetproof.Filter) ([]byte, error) {
	root, err := parse(body, 3)
	if err != nil {
		return nil, err
	}
	list := root.child("sheets")
	if !root.is("workbook") || list == nil {
		return nil, ErrUnreadable
	}
	index := strconv.Itoa(slices.IndexFunc(list.kids, func(s *element) bool { return s.get("name") == sheet }))
	p := list.prefix()
	text := []byte(nil)
	if !f.Off {
		a := f.Area
		cells := "$" + sheetproof.ColumnName(a.Col1) + "$" + strconv.Itoa(a.Row1) + ":$" + sheetproof.ColumnName(a.Col2) + "$" + strconv.Itoa(a.Row2)
		text = []byte(`<` + p + `definedName name="` + filterName + `" localSheetId="` + index + `" hidden="1">` + escape(sheetproof.Quoted(sheet, cells)) + `</` + p + `definedName>`)
	}
	names := root.child("definedNames")
	if names == nil {
		if f.Off {
			return body, nil
		}
		at := list.end
		for _, name := range []string{"functionGroups", "externalReferences"} {
			if k := root.child(name); k != nil {
				at = max(at, k.end)
			}
		}
		return spliced(body, []splice{{at, at, slices.Concat([]byte("<"+p+"definedNames>"), text, []byte("</"+p+"definedNames>"))}}), nil
	}
	for _, k := range names.kids {
		if !strings.EqualFold(k.get("name"), filterName) || k.get("localSheetId") != index {
			continue
		}
		switch {
		case f.Off && len(names.kids) == 1:
			k = names
		case !f.Off && k.get("hidden") == "1" && !k.selfClosed():
			said := string(k.body[k.inner:k.closing])
			at, ok := sheetproof.ParseArea(strings.ReplaceAll(said[strings.LastIndexByte(said, '!')+1:], "$", ""))
			if ok && at == f.Area && strings.Count(said, "$") >= 4 {
				return body, nil
			}
		}
		return spliced(body, []splice{{k.start, k.end, text}}), nil
	}
	if f.Off {
		return body, nil
	}
	if names.selfClosed() {
		return spliced(body, []splice{{names.start, names.end, slices.Concat(names.open(), []byte(">"), text, []byte("</"+names.tag()+">"))}}), nil
	}
	return spliced(body, []splice{{names.closing, names.closing, text}}), nil
}
