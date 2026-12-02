package chatbridge

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The bridge picks the GridCraft or the craft_sheet path for an attached
// Sheet; the run message names the attached Sheet and explains that path.
func TestAttachedSheetRunSelectsAndExplainsItsPath(t *testing.T) {
	const message = "Set B2 on sheet Data to 42."
	for _, tc := range []struct {
		name      string
		pages     []string
		admitted  bool
		gridCraft bool
		path      craftapps.SheetPath
	}{
		{"one Sheet, GridCraft admitted", []string{"page_1"}, true, true, craftapps.SheetChatGridCraft},
		{"one Sheet, GridCraft not admitted", []string{"page_1"}, false, false, craftapps.SheetChatCraftTools},
		{"two Sheets", []string{"page_1", "page_2"}, true, false, craftapps.SheetChatCraftTools},
	} {
		prompt, gridCraft := AttachedSheetRun(message, tc.pages, tc.admitted)
		if gridCraft != tc.gridCraft {
			t.Errorf("%s: GridCraft %t, want %t", tc.name, gridCraft, tc.gridCraft)
		}
		if !strings.HasPrefix(prompt, message) {
			t.Errorf("%s: the person's message is not kept first", tc.name)
		}
		for _, page := range tc.pages {
			if !strings.Contains(prompt, "@"+page) {
				t.Errorf("%s: prompt does not name the attached Sheet @%s", tc.name, page)
			}
		}
		if problems := tc.path.Check(prompt); len(problems) > 0 {
			t.Errorf("%s:\n%s\n%s", tc.name, strings.Join(problems, "\n"), prompt)
		}
	}
	if prompt, gridCraft := AttachedSheetRun(message, nil, true); prompt != message || gridCraft {
		t.Error("no attached Sheet: the message is unchanged and no GridCraft run is chosen")
	}
}
