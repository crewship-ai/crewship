package toolchain

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// A build refused by the check the crew asks for says so in a fixed sentence. The
// version comes from the configuration, so it is not repeated.
func TestARefusedStartupCheckKeepsItsReason(t *testing.T) {
	for kind, err := range map[setupfail.Kind]error{
		setupfail.CLICheck: RequirePassing("", nil, nil),
		setupfail.CLIPin:   RequireExactPins(nil, []devcontainer.ToolchainRequest{{Source: "mise", Exact: true, Binary: "claude", Selector: "1.2.3"}}),
	} {
		if err == nil {
			t.Fatalf("%s: nothing was refused", kind)
		}
		got := setupfail.From(setupfail.AtStep("save_environment", err))
		if got.Kind != kind || !strings.HasSuffix(got.Error(), "so the new environment was not used") || strings.Contains(got.Error(), "1.2.3") || got.Step != "save_environment" {
			t.Errorf("%v became %q (%s)", err, got, got.Kind)
		}
		if again := setupfail.Text(got.Error()); again != got.Error() {
			t.Errorf("a stored reason %q is read as %q", got, again)
		}
	}
}
