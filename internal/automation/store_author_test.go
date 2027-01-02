package automation

import (
	"testing"
)

// Whoever last set what a rule runs answers for it; switching it off or
// renaming it changes nobody.
func TestPatch_SetsWhatRuns(t *testing.T) {
	on, name := true, "n"
	event := "issue.created"
	for what, tc := range map[string]struct {
		p    Patch
		want bool
	}{
		"enabled": {Patch{Enabled: &on}, false}, "name": {Patch{Name: &name}, false},
		"event": {Patch{EventType: &event}, true}, "action": {Patch{Action: &Action{}}, true}, "matcher": {Patch{Matcher: &Matcher{}}, true},
	} {
		if got := tc.p.setsWhatRuns(); got != tc.want {
			t.Errorf("%s: %v, want %v", what, got, tc.want)
		}
	}
}
