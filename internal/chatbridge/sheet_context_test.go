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

func TestAttachedCraftRunExplainsChartDiscovery(t *testing.T) {
	prompt, grid := AttachedCraftRun("Add a chart", []string{"page_1"}, []string{"gridcraft"}, nil, true)
	if !grid || !strings.Contains(prompt, "before describing capabilities") || !strings.Contains(prompt, "start with craft_documents") || !strings.Contains(prompt, "insert_chart") || !strings.Contains(prompt, "craft_tools") || !strings.Contains(prompt, "craft_call") {
		t.Fatal(prompt)
	}
}

func TestAttachedCraftRunChartPreflight(t *testing.T) {
	prompt, grid := AttachedCraftRun("Use Graf", []string{"page_1"}, []string{"gridcraft"}, nil, true)
	for _, instruction := range []string{"before writing any cells", "If either is missing, stop", "Do not resume a previous edit", "Never issue parallel writes"} {
		if !grid || !strings.Contains(prompt, instruction) {
			t.Errorf("missing %q", instruction)
		}
	}
}

func TestAttachedCraftRunPDFHighlight(t *testing.T) {
	prompt, grid := AttachedCraftRun("Highlight the sentence", []string{"p"}, []string{"pdfcraft"}, nil, true)
	if grid || !strings.Contains(prompt, "text_extract") || !strings.Contains(prompt, "find to comment_add") {
		t.Fatal(prompt)
	}
	word, _ := AttachedCraftRun("Highlight the sentence", []string{"p"}, []string{"wordcraft"}, nil, true)
	if strings.Contains(word, "comment_add") {
		t.Fatal(word)
	}
}

func TestAttachedCraftBusyMessageExplainsWhyNoReplyWillFollow(t *testing.T) {
	for _, reason := range []string{notRunAgentBusyReason, notRunBusyChatReason} {
		if busyMessageReason(reason, false) != reason {
			t.Fatal("ordinary busy send changed")
		}
		note := busyMessageReason(reason, true)
		if !strings.Contains(note, "cannot queue automatically") || !strings.Contains(note, "send your request again") {
			t.Fatal(note)
		}
	}
}
