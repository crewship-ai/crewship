package orchestrator

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/untrusted"
)

// Every agent learns where linked crews' deliveries land and how to deliver
// one; a lead with links also sees the command next to its links.
func TestPromptsDescribeCrewFileDelivery(t *testing.T) {
	for _, want := range []string{"/crew/shared/incoming/<their crew slug>/", "curl -sS -F path=<name> -F file=@<file> http://localhost:9119/connections/<their crew slug>/files"} {
		if !strings.Contains(crewshipSystemPreamble, want) {
			t.Errorf("system preamble lacks %q", want)
		}
	}
	lead := BuildLeadContext(nil, []ConnectedCrew{{Name: "Beta", Slug: "beta", Direction: "bidirectional"}}, untrusted.New())
	if !strings.Contains(lead, "http://localhost:9119/connections/<crew-slug>/files") {
		t.Error("lead context with links lacks the delivery command")
	}
}
