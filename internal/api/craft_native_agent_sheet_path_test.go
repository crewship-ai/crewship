package api

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The host selects the mode of a confirmed native task; its prompt explains
// that selection step by step, naming each tool in the order the host accepts.
func TestCraftNativeAgentPromptFollowsTheSheetPath(t *testing.T) {
	for _, tc := range []struct {
		mode string
		path craftapps.SheetPath
	}{
		{craftNativeAgentModeApply, craftapps.SheetNativeApply},
		{craftNativeAgentModePropose, craftapps.SheetNativePropose},
	} {
		prompt := craftNativeAgentPrompt(craftNativeAgentGrant{Mode: tc.mode, Instruction: "Set B2 to 42."})
		if problems := tc.path.Check(prompt); len(problems) > 0 {
			t.Errorf("%s prompt:\n%s\n%s", tc.mode, strings.Join(problems, "\n"), prompt)
		}
	}
}
