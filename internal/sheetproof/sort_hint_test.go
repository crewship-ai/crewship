package sheetproof

import (
	"slices"
	"testing"
)

func TestSortHint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rows   [][]any
		want   string
		header bool
	}{
		{"subtotal", [][]any{nil, {nil, "Name", "Tržby"}, {nil, "A", 1}, {nil, "B", 2}, {nil, "Total", Formula("SUBTOTAL(109,$C$3:$C$4)")}}, "B2:C4", true},
		{"sum", [][]any{{"Name", "Tržby"}, {"A", 1}, {"B", 2}, {"Total", Formula("SUM(B2:B3)")}}, "A1:B3", true},
		{"row sum", [][]any{{1, 2, Formula("SUM(A1:B1)")}, {3, 4, Formula("SUM(A2:B2)")}}, "A1:C2", false},
		{"mixed", [][]any{{"Name", "Tržby"}, {"A", 1}, {"B", 2}, {"C", "unknown"}}, "A1:B4", false},
		{"text only", [][]any{{"A", "B"}, {"a", "b"}, {"c", "d"}}, "A1:B3", false},
		{"separate lists", [][]any{{1, 2}, nil, {3, 4}}, "", false},
		{"gap", [][]any{{1, nil, 2}, {3, nil, 4}}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := Read(t.Context(), gridBook(t, gridRows(nil, tc.rows...), ""))
			if err != nil {
				t.Fatal(err)
			}
			area, labels, header := b.Sheets[0].SortHint()
			if tc.want == "" && area == (Area{}) {
				return
			}
			if area.String() != tc.want || header != tc.header || header && !slices.Equal(labels, []string{"Name", "Tržby"}) {
				t.Fatalf("%v %v %v", area, labels, header)
			}
		})
	}
}
