package mooring

import "testing"

func TestEngineWroteOnlyAcceptsTheSuccessLineOnEitherStream(t *testing.T) {
	const ok = "wrote /w/validated.json\n"
	for _, c := range []struct {
		stdout, stderr string
		want           bool
	}{
		{"", ok, true},              // WordCraft 0.18, GridCraft
		{ok, "", true},              // WordCraft 0.20 (upstream #7070)
		{ok, ok, false},             // twice
		{"", "", false},             // silent
		{ok, "warning: x\n", false}, // a diagnostic beside it
		{"warning: x\n" + ok, "", false},
		{"wrote /w/other.json\n", "", false},
	} {
		if got := EngineWroteOnly(c.stdout, c.stderr, ok); got != c.want {
			t.Errorf("stdout %q stderr %q = %v, want %v", c.stdout, c.stderr, got, c.want)
		}
	}
}
