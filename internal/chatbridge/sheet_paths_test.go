package chatbridge

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The bridge picks the GridCraft or the craft_sheet path for an attached
// Sheet; each run prompt explains the path it picked.
func TestAttachedSheetPromptsFollowTheirPath(t *testing.T) {
	const message = "Set B2 on sheet Data to 42."
	for _, tc := range []struct {
		prompt string
		path   craftapps.SheetPath
	}{
		{attachedSheetRunPrompt(message, []string{"page_1"}), craftapps.SheetChatCraftTools},
		{attachedGridCraftRunPrompt(message, "page_1"), craftapps.SheetChatGridCraft},
	} {
		if problems := tc.path.Check(tc.prompt); len(problems) > 0 {
			t.Errorf("%s:\n%s\n%s", tc.path.Name, strings.Join(problems, "\n"), tc.prompt)
		}
	}
}
