package bundled_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/skills/bundled"
)

// A bundled Sheet skill is injected into the run next to the host's own
// instruction, so each path section must agree with the path the host chose.
// The headings are those of the sheet kind guide.
func TestSheetSkillsFollowEachHostPath(t *testing.T) {
	paths := map[string]craftapps.SheetPath{
		"Attached in chat: craft_sheet tools": craftapps.SheetChatCraftTools,
		"Attached in chat: GridCraft tools":   craftapps.SheetChatGridCraft,
		"Confirmed native task: apply":        craftapps.SheetNativeApply,
		"Confirmed native task: propose":      craftapps.SheetNativePropose,
	}
	for slug, want := range map[string][]string{
		"crewship-craft": {"Attached in chat: craft_sheet tools", "Attached in chat: GridCraft tools", "Confirmed native task: apply", "Confirmed native task: propose"},
		"crewship-excel": {"Attached in chat: craft_sheet tools", "Attached in chat: GridCraft tools"},
	} {
		body, err := fs.ReadFile(bundled.FS(), "crewship/"+slug+"/SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		sections := map[string]string{}
		for _, part := range strings.Split(string(body), "\n### ")[1:] {
			heading, text, _ := strings.Cut(part, "\n")
			text, _, _ = strings.Cut(text, "\n## ")
			sections[heading] = text
		}
		if len(sections) != len(want) {
			t.Errorf("%s: path sections %d, want %d", slug, len(sections), len(want))
		}
		for _, heading := range want {
			text, ok := sections[heading]
			if !ok {
				t.Errorf("%s: no section %q", slug, heading)
				continue
			}
			// An agent that sorts by itself rewrites the list in the wrong order.
			if heading == "Attached in chat: GridCraft tools" && !strings.Contains(text, "Never use `write_range` to sort rows") {
				t.Errorf("%s, %s: does not send a sort to edit_workbook", slug, heading)
			}
			if problems := paths[heading].Check(text); len(problems) > 0 {
				t.Errorf("%s, %s:\n%s", slug, heading, strings.Join(problems, "\n"))
			}
		}
		// Only these tools reach a live Sheet; no CLI path is provisioned in
		// the agent container.
		if strings.Contains(string(body), "gridcraft-cli") {
			t.Errorf("%s names gridcraft-cli", slug)
		}
	}
}
