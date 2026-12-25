package sheetproof

import "testing"

func TestReaders(t *testing.T) {
	file := pack(t, edit(t, listBook(t), s1, `<f>1+6</f>`, `<f>SUM(Data!B$2:B4)+LEN("Trzby Data!C3")</f>`, wb, `Data!$B$2:$B$4`, `Data!$C$2:$C$4`))
	cells := []Place{{"Data", 2, 3}, {"data", 2, 4}, {"Data", 3, 3}, {"Data", 9, 9}}
	seen := map[string]bool{}
	got, err := Readers(t.Context(), file, cells, func(p Place, formula string) bool { seen[formula] = true; return true })
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cells[:2] {
		if got[p].Formula == "" {
			t.Errorf("nothing reads %s", p)
		}
	}
	if _, ok := got[cells[3]]; ok || len(seen) == 0 {
		t.Errorf("%v, %v", got, seen)
	}
	if none, err := Readers(t.Context(), file, cells, func(Place, string) bool { return false }); err != nil || len(none) != 0 {
		t.Errorf("%v %v", none, err)
	}
	for formula, want := range map[string]int{`Trzby*2`: 2, `"Trzby"`: 0, `'Trzby'!A1`: 1, `SUM(Trzby,Dan)`: 3} {
		if w := words(formula); len(w) != want {
			t.Errorf("%s: %q", formula, w)
		}
	}
}
