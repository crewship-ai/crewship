package egressallow

import "testing"

func TestSidecarAllowlist(t *testing.T) {
	al := SidecarAllowlist([]string{"llm.corp.example"}, []string{"*.mcp.example"})
	for _, h := range append([]string{"llm.corp.example", "a.mcp.example"}, DefaultAllowedDomains[0]) {
		if !al.IsAllowed(h) {
			t.Errorf("%s refused", h)
		}
	}
	if al.IsAllowed("evil.example") {
		t.Error("unlisted host allowed")
	}
}
