package server

import "testing"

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
