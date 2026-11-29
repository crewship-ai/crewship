package chatbridge

import (
	"strings"
	"testing"
)

// A message that attaches a Sheet tells the agent the Sheet is open beside the chat and which
// tools work on it, so it works on that Sheet rather than on the uploaded file's copy.
func TestAttachedSheetRunPromptNamesTheOpenSheetAndItsTools(t *testing.T) {
	content := "smaž všechny loan id\n\nI've attached a file to this message. The path is relative to your working directory:\n\n- attachments/a/Item_plan.xlsx"
	got := attachedSheetRunPrompt(content, []string{"page_1"})
	for _, want := range []string{content, "@page_1", "open beside the chat", "craft_sheet_read", "craft_sheet_apply", "not the attached file"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if attachedSheetRunPrompt(content, nil) != content {
		t.Error("no Sheet: the message is unchanged")
	}
}

func TestAttachedSheetRunPromptAsksForTheSheetInEveryWrite(t *testing.T) {
	got := attachedSheetRunPrompt("fix it", []string{"p1"})
	if !strings.Contains(got, "Name the sheet in every write with params.sheet (sheet L, cell B8 is 'L'!B8)") {
		t.Fatalf("prompt %q", got)
	}
}

func TestAttachedGridCraftRunPromptUsesCurrentWriteTools(t *testing.T) {
	const message = "Update the formula prefix in this Sheet."
	got := attachedGridCraftRunPrompt(message, "page_1")
	for _, want := range []string{
		message, "Sheet @page_1", "inspect_workbook", "read_range with formulas:true",
		"If the person requested an edit and write_range or set_cell is offered", "read_receipt from the target read",
		"The server checks consent and permissions",
		"If no write tool is offered or the server refuses the edit",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	for _, stale := range []string{"pilot", "read-only", "leave the attached sheet unchanged"} {
		if strings.Contains(strings.ToLower(got), stale) {
			t.Errorf("stale restriction %q in %q", stale, got)
		}
	}
}
