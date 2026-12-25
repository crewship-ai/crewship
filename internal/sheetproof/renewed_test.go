package sheetproof

import "testing"

// before undoes after for every cell that lines left there.
func TestBeforeLines(t *testing.T) {
	list := []Moved{{Lines: Lines{Delete: true, At: 3, Count: 2}}, {Lines: Lines{At: 2, Count: 3}}, {Lines: Lines{Columns: true, Delete: true, At: 1, Count: 1}}, {Lines: Lines{Columns: true, At: 2, Count: 2}}}
	seen := map[ref]bool{}
	for col := 1; col <= 8; col++ {
		for row := 1; row <= 12; row++ {
			was := ref{col, row}
			now, stays := after(was, list)
			if !stays {
				continue
			}
			seen[now] = true
			if back, ok := before(now, list); !ok || back != was {
				t.Errorf("%s went to %s and came back to %s, %v", was, now, back, ok)
			}
		}
	}
	for col := 1; col <= 7; col++ {
		for row := 1; row <= 10; row++ {
			if now := (ref{col, row}); !seen[now] {
				if was, ok := before(now, list); ok {
					t.Errorf("%s came with a new line, not from %s", now, was)
				}
			}
		}
	}
}
