package sheetproof

import (
	"slices"
	"strings"
	"testing"
)

func TestSortHint(t *testing.T) {
	list := func(extra ...[]any) [][]any { return append([][]any{{"Name", "Amount"}, {"B", 2}, {"A", 1}}, extra...) }
	for _, tc := range []struct {
		name string
		rows [][]any
		rest string
		want string
	}{
		{"plain", list(), "", "A1:B3"},
		{"sum", list([]any{"Total", Formula("SUM(B2:B3)")}), "", "A1:B3"},
		{"unknown total label", list([]any{"Dohromady", 3}), "", ""},
		{"numeric only", [][]any{{"ID", "Amount"}, {1, 2}, {2, 1}, {4, 3}}, "", ""},
		{"decimals", [][]any{{"Name", "Amount"}, {"B", 0.1}, {"A", 0.2}, {"T", 0.3}}, "", ""},
		{"negative sum", [][]any{{"Name", "Amount"}, {"B", -8}, {"A", 2}, {"T", -6}}, "", ""},
		{"coincidence", [][]any{{"Name", "Amount"}, {"B", 1}, {"A", 2}, {"C", 3}}, "", ""},
		{"average", list([]any{"Mean", 1.5}), "", ""},
		{"rounded average", [][]any{{"Name", "Amount"}, {"B", 1}, {"A", 2}, {"X", 4}, {"M", 2.33}}, "", ""},
		{"different", list([]any{"C", 4}), "", "A1:B4"},
		{"fixed", list([]any{"Total", 3}), "", ""},
		{"czech", list([]any{"Celkem", 3}), "", ""},
		{"slovak", list([]any{"Spolu", 3}), "", ""},
		{"two lists", list(list()...), "", ""},
		{"intermediate", list([]any{"Mezisoučet", 3}, []any{"C", 4}), "", ""},
		{"subtotal within", list([]any{"Partial", Formula("SUBTOTAL(9,B2:B3)")}, []any{"C", 4}), "", ""},
		{"other row", list([]any{"C", Formula("B2+1")}), "", ""},
		{"text row", list([]any{"C", "unknown"}), "", ""},
		{"text only", [][]any{{"A", "B"}, {"a", "b"}, {"c", "d"}}, "", ""},
		{"blank row", list(nil, []any{"C", 4}), "", ""},
		{"merge", list(), `<mergeCells count="1"><mergeCell ref="A1:B1"/></mergeCells>`, ""},
		{"hidden", list(), "", ""},
		{"hidden column", list(), "", ""},
		{"filter", list(), `<autoFilter ref="A1:B3"/>`, ""},
		{"label budget", [][]any{{strings.Repeat("x", 257), "Amount"}, {"B", 2}, {"A", 1}}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hidden []int
			if tc.name == "hidden" {
				hidden = []int{2}
			}
			file := gridBook(t, gridRows(hidden, tc.rows...), tc.rest)
			if tc.name == "hidden column" {
				file = gridBook(t, gridRows(nil, tc.rows...), tc.rest, s1, "<sheetData>", `<cols><col min="1" max="1" hidden="1"/></cols><sheetData>`)
			}
			b, err := Read(t.Context(), file)
			if err != nil {
				t.Fatal(err)
			}
			name, a, labels := b.SortHint()
			if tc.want == "" {
				if name != "" || a != (Area{}) || labels != nil {
					t.Fatalf("unexpected hint %s %v %v", name, a, labels)
				}
				return
			}
			if a.String() != tc.want || name != b.Sheets[0].Name || !slices.Equal(labels, []string{"Name", "Amount"}) {
				t.Fatalf("%s %v %v", name, a, labels)
			}
		})
	}
}

func TestSortHintLimitsAllHeadingBytes(t *testing.T) {
	var headings, data []any
	for i := 0; i < 20; i++ {
		headings = append(headings, strings.Repeat("x", 220))
		data = append(data, i)
	}
	b, err := Read(t.Context(), gridBook(t, gridRows(nil, headings, data, data), ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, labels := b.SortHint(); labels != nil {
		t.Fatal("oversized heading payload")
	}
}

func TestSortHintUsesSavedActiveSheet(t *testing.T) {
	rows := gridRows(nil, []any{"Name", "Amount"}, []any{"B", 2}, []any{"A", 1})
	b, err := Read(t.Context(), gridBook(t, rows, ""))
	if err != nil {
		t.Fatal(err)
	}
	first := b.Sheets[0]
	b.Sheets = []SheetOutline{first, first, first}
	b.Sheets[2].Name = "Last"
	b.Active = 2
	if name, _, _ := b.SortHint(); name != "Last" {
		t.Fatal(name)
	}
	b.Sheets[2].Hidden = true
	if name, _, _ := b.SortHint(); name != "" {
		t.Fatalf("ambiguous %s", name)
	}
}
