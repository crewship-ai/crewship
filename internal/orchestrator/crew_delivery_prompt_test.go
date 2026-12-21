package orchestrator

import (
	"strings"
	"testing"
)

// Every agent learns where linked crews' deliveries land and how to deliver
// one; a lead with links also sees the command next to its links.
func TestPromptsDescribeCrewFileDelivery(t *testing.T) {
	for _, want := range []string{"/crew/shared/incoming/<their crew slug>/", "crewship deliver <file> --crew <their crew slug>"} {
		if !strings.Contains(crewshipSystemPreamble, want) {
			t.Errorf("system preamble lacks %q", want)
		}
	}
	lead := BuildLeadContext(nil, []ConnectedCrew{{Name: "Beta", Slug: "beta", Direction: "bidirectional"}})
	if !strings.Contains(lead, "crewship deliver <file> --crew <crew-slug>") {
		t.Error("lead context with links lacks the delivery command")
	}
}
