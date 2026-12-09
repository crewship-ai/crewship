package server

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/fileserver"
)

// A chat attachment's name, size and chat id never reach the crew channel or
// the journal, whatever the case or separator; other files still do.
func TestIsAttachmentEventPath(t *testing.T) {
	for p, want := range map[string]bool{
		"alex/attachments/chat-a/att-1/salary.pdf": true,
		"alex/Attachments/chat-a/att-1/x.txt":      true,
		`alex\ATTACHMENTS\chat-a\att-1\x.txt`:      true,
		"output/alex/attachments/chat-a":           true,
		"alex/attachments":                         true,
		"alex/run-1/report.md":                     false,
		"alex/attachments.bak/x":                   false,
		"alex/my-attachments/x":                    false,
	} {
		if got := isAttachmentEventPath(p); got != want {
			t.Errorf("%q: %v, want %v", p, got, want)
		}
	}
}

// The watcher callback itself: an attachment event reaches neither the crew
// channel nor the journal; any other file event reaches both.
func TestCrewFileEventHandlerHoldsBackAttachments(t *testing.T) {
	var sent, recorded []string
	handle := crewFileEventHandler(
		func(_ string, e fileserver.FileEvent) { sent = append(sent, e.Path) },
		func(_ string, e fileserver.FileEvent) { recorded = append(recorded, e.Path) })
	handle("crew-1", fileserver.FileEvent{Path: "alex/attachments/chat-a/att-1/salary.pdf"})
	handle("crew-1", fileserver.FileEvent{Path: "alex/attachments/chat-a"})
	handle("crew-1", fileserver.FileEvent{Path: "alex/run-1/report.md"})
	if len(sent) != 1 || sent[0] != "alex/run-1/report.md" || len(recorded) != 1 || recorded[0] != "alex/run-1/report.md" {
		t.Fatalf("sent %v, recorded %v", sent, recorded)
	}
}
