package kindguide

import (
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// The sheet guide describes a confirmed native task. Its procedure must match
// the host's apply-mode instruction, which takes the lease before the read.
func TestSheetGuideNativeTaskFollowsTheHost(t *testing.T) {
	body, err := os.ReadFile("guides/sheet.md")
	if err != nil {
		t.Fatal(err)
	}
	if problems := craftapps.SheetNativeApply.Check(string(body)); len(problems) > 0 {
		t.Errorf("sheet guide misleads a native apply task:\n%s", strings.Join(problems, "\n"))
	}
}
