package craftagent

import (
	"strings"
	"testing"
)

// A tool this server lacks is not blamed on the document, and a change that would
// lose something is not blamed on the server.
func TestWithheldToolWords(t *testing.T) {
	loss := Refuse(ReasonNotSavable, nil)
	for _, c := range []struct {
		withheld string
		server   bool
	}{
		{WithheldNotInEngine, true}, {WithheldHostDisabled, true},
		{WithheldNotSavable, false}, {WithheldFormat, false}, {WithheldBlocked, false}, {WithheldNoWrite, false},
	} {
		r := useInstead(Refuse(ReasonNotSavable, map[string]string{"withheld": c.withheld}), Tool{Name: "x", Withheld: c.withheld})
		if r.Reason != ReasonNotSavable || r.Retry != RetryNever {
			t.Errorf("%s: %+v", c.withheld, r)
		}
		if says := strings.Contains(r.Message, "This server does not offer that tool"); says != c.server || !c.server && (r.Message != loss.Message || r.Hint != loss.Hint) {
			t.Errorf("%s: %q %q", c.withheld, r.Message, r.Hint)
		}
	}
}
