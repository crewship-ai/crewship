package chatbridge

import (
	"testing"
)

func TestServiceEnvLookup(t *testing.T) {
	t.Parallel()
	lookup := serviceEnvLookup(map[string]string{"PG_PASSWORD": "k1"})
	if got := lookup("PG_PASSWORD"); got != "k1" {
		t.Errorf("lookup(PG_PASSWORD) = %q, want k1", got)
	}
	if got := lookup("UNKNOWN"); got != "" {
		t.Errorf("lookup(UNKNOWN) = %q, want empty", got)
	}
	if got := serviceEnvLookup(nil)("ANYTHING"); got != "" {
		t.Errorf("lookup on nil env = %q, want empty", got)
	}
}
