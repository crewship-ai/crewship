package textblock

import "testing"

func TestJoiner(t *testing.T) {
	const step = "\x00" // a tool step
	for _, tt := range []struct {
		name   string
		events []string
		want   string
	}{
		{"deltas of one block stay together", []string{"Hel", "lo", " world"}, "Hello world"},
		{"a step starts a new paragraph", []string{"Both exist.", step, step, "Done", "."}, "Both exist.\n\nDone."},
		{"line breaks already there count", []string{"One.\n", step, "Two.", step, "\nThree.", step, "\n\nFour."}, "One.\n\nTwo.\n\nThree.\n\nFour."},
		{"a blank tail counts", []string{"One.", "\n\n", step, "Two."}, "One.\n\nTwo."},
		{"nothing before the first text", []string{step, "One.", step}, "One."},
		{"empty deltas change nothing", []string{"One.", step, "", "Two."}, "One.\n\nTwo."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var j Joiner
			got := ""
			for _, e := range tt.events {
				if e == step {
					j.EndBlock()
					continue
				}
				got += j.Next(e) + e
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
