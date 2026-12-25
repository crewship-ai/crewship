package sheetproof

import (
	"regexp"
	"strconv"
	"strings"
)

var sortTotal = regexp.MustCompile(`(?i)^(?:SUM\(|SUBTOTAL\([0-9]+[,;])([A-Z]+)([0-9]+):([A-Z]+)([0-9]+)\)$`)

// SortHint suggests a list only when the occupied rows and columns are
// contiguous. Bound the work even for sparse sheets with distant cells.
func (s SheetOutline) SortHint() (Area, []string, bool) {
	a := s.Used
	width, height := a.Col2-a.Col1+1, a.Row2-a.Row1+1
	if height < 2 || height > len(s.cells) || width > 256 {
		return Area{}, nil, false
	}
	rows, cols := make([]bool, height), make([]bool, width)
	for r, c := range s.cells {
		if c.value != "" || c.formula != nil {
			rows[r.row-a.Row1] = true
			cols[r.col-a.Col1] = true
		}
	}
	for _, occupied := range append(rows, cols...) {
		if !occupied {
			return Area{}, nil, false
		}
	}
	// A horizontal row sum is data, not a footer.
	for col := a.Col1; col <= a.Col2; col++ {
		c := s.cells[ref{col, a.Row2}]
		if c == nil || c.formula == nil {
			continue
		}
		f := strings.NewReplacer("$", "", " ", "").Replace(c.formula.text)
		m := sortTotal.FindStringSubmatch(f)
		if m == nil || !strings.EqualFold(m[1], m[3]) {
			continue
		}
		first, _ := strconv.Atoi(m[2])
		last, _ := strconv.Atoi(m[4])
		if first >= a.Row1 && first < last && last == a.Row2-1 {
			a.Row2--
			break
		}
	}
	if a.Row2 <= a.Row1 {
		return Area{}, nil, false
	}
	headings := make([]string, width)
	counts := make([]int, width)
	for col := a.Col1; col <= a.Col2; col++ {
		top := s.cells[ref{col, a.Row1}]
		if top == nil || top.formula != nil || strings.TrimSpace(top.text) == "" || len(top.text) > 256 {
			return a, nil, false
		}
		headings[col-a.Col1] = top.shows()
	}
	// Mixed data is insufficient evidence to keep the first row fixed.
	for r, c := range s.cells {
		if r.row <= a.Row1 || r.row > a.Row2 || c.value == "" && c.formula == nil {
			continue
		}
		i := r.col - a.Col1
		if !strings.HasPrefix(c.value, "n:") {
			counts[i] = -1
		} else if counts[i] >= 0 {
			counts[i]++
		}
	}
	for _, count := range counts {
		if count >= 2 {
			return a, headings, true
		}
	}
	return a, headings, false
}
