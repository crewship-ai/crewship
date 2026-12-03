package kindguide

import (
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The sheet guide routes between the paths the host can choose for a run.
// Each path section must match the instruction the host gives on that path:
// the lease comes first in a native apply task, but after the read in chat.
func TestSheetGuideFollowsEachHostPath(t *testing.T) {
	body, err := os.ReadFile("guides/sheet.md")
	if err != nil {
		t.Fatal(err)
	}
	sections := map[string]string{}
	for _, part := range strings.Split(string(body), "\n### ")[1:] {
		heading, text, _ := strings.Cut(part, "\n")
		text, _, _ = strings.Cut(text, "\n## ")
		sections[heading] = text
	}
	for heading, path := range map[string]craftapps.SheetPath{
		"Attached in chat: craft_sheet tools": craftapps.SheetChatCraftTools,
		"Attached in chat: GridCraft tools":   craftapps.SheetChatGridCraft,
		"Confirmed native task: apply":        craftapps.SheetNativeApply,
		"Confirmed native task: propose":      craftapps.SheetNativePropose,
	} {
		text, ok := sections[heading]
		if !ok {
			t.Errorf("sheet guide has no section %q", heading)
			continue
		}
		if problems := path.Check(text); len(problems) > 0 {
			t.Errorf("%s:\n%s", heading, strings.Join(problems, "\n"))
		}
	}
}
