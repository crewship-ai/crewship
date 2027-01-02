package sheetproof

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var sortTotal = regexp.MustCompile(`(?i)^(?:SUM\(|SUBTOTAL\([0-9]+[,;])([A-Z]+)([0-9]+):([A-Z]+)([0-9]+)\)$`)
var totalLabel = regexp.MustCompile(`(?i)(^|[^\pL])(grand total|totals?|subtotals?|sum|celkem|celkovo|součet|součty|súčet|spolu|mezisoučet|medzisúčet|suma|úhrn)([^\pL]|$)`)

// SortHint runs the workbook-wide reference checks for at most one list.
// If several sheets contain data, only the saved active sheet can suggest
// a range. A suggestion never selects a key or authorizes a sort.
func (o Outline) SortHint() (string, Area, []string) {
	var candidate *SheetOutline
	count := 0
	for i := range o.Sheets {
		s := &o.Sheets[i]
		if s.Hidden || s.Locks.On || s.Used.Row2-s.Used.Row1 < 2 {
			continue
		}
		if i == o.Active {
			candidate = s
			count = 1
			break
		}
		count++
		candidate = s
	}
	if count == 1 {
		if a, labels := candidate.sortList(); labels != nil {
			return candidate.Name, a, labels
		}
	}
	return "", Area{}, nil
}

func (s SheetOutline) sortList() (Area, []string) {
	a := s.Used
	width, height := a.Col2-a.Col1+1, a.Row2-a.Row1+1
	if height < 3 || height > 1000 || width > 200 || width*height > len(s.cells) || len(s.Merged) > 0 || s.Tables || len(s.sheet.rest["autoFilter"]) != 0 {
		return Area{}, nil
	}
	for _, r := range s.sheet.rows {
		if strings.Contains(r.attrs, "hidden=") {
			return Area{}, nil
		}
	}
	for _, c := range s.sheet.cols {
		if strings.Contains(c.attrs, "hidden=") {
			return Area{}, nil
		}
	}
	labels := make([]string, width)
	for i := range labels {
		top := s.cells[ref{a.Col1 + i, a.Row1}]
		if top == nil || top.formula != nil || len(top.text) > 256 || strings.TrimSpace(top.text) == "" {
			return Area{}, nil
		}
		labels[i] = top.shows()
	}
	// Bound the combined JSON payload, including escaping, across the offer.
	if encoded, err := json.Marshal(labels); err != nil || len(encoded) > 4096 {
		return Area{}, nil
	}

	// Only a vertical total over all data rows can delimit the list.
	footer := false
	for col := a.Col1; col <= a.Col2; col++ {
		c := s.cells[ref{col, a.Row2}]
		if c == nil || c.formula == nil {
			continue
		}
		m := sortTotal.FindStringSubmatch(strings.NewReplacer("$", "", " ", "").Replace(c.formula.text))
		if m == nil || !strings.EqualFold(m[1], m[3]) || m[2] != strconv.Itoa(a.Row1+1) || m[4] != strconv.Itoa(a.Row2-1) {
			return Area{}, nil
		}
		footer = true
	}
	if footer {
		a.Row2--
	}
	if a.Row2-a.Row1 < 2 {
		return Area{}, nil
	}

	// A complete, consistently typed rectangle with a numeric column is
	// deliberately narrower than what the editor can sort manually.
	numeric := 0
	for col := a.Col1; col <= a.Col2; col++ {
		var sum, magnitude float64
		for row := a.Row1 + 1; row <= a.Row2; row++ {
			c := s.cells[ref{col, row}]
			if c == nil || c.formula != nil || c.value == "" {
				return Area{}, nil
			}
			number := strings.HasPrefix(c.value, "n:")
			if number != strings.HasPrefix(s.cells[ref{col, a.Row1 + 1}].value, "n:") {
				return Area{}, nil
			}
			if number {
				value, ok := c.number()
				if !ok {
					return Area{}, nil
				}
				if row == a.Row2 {
					// A stored total or mean may have been rounded to cents.
					// Account for cancellation when the inputs have opposite signs.
					count := row - a.Row1 - 1
					tolerance := 0.005 + 1e-12*magnitude
					if math.IsInf(magnitude, 0) || math.Abs(value-sum) <= tolerance || math.Abs(value-sum/float64(count)) <= tolerance {
						return Area{}, nil
					}
				} else {
					sum += value
					magnitude += math.Abs(value)
				}
				numeric = col
				continue
			}
			// Do not scan long free-form notes for labels on each save.
			if len(c.text) > 512 {
				return Area{}, nil
			}
			text := strings.TrimSpace(c.shows())
			if text == "" || strings.EqualFold(text, strings.TrimSpace(labels[col-a.Col1])) || totalLabel.MatchString(text) {
				return Area{}, nil
			}
		}
	}
	if numeric == 0 {
		return Area{}, nil
	}
	q := Sort{Area: a, Header: true, Language: "en", Keys: []SortKey{{Col: numeric}}}
	if s.Sortable(q) != nil {
		return Area{}, nil
	}
	if _, err := s.SortHelper(q); err != nil {
		return Area{}, nil
	}
	return a, labels
}
