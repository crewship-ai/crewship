package main

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatFiles_ListsTheChatsFolder(t *testing.T) {
	m := &chatAttachmentsServerMock{listing: `{"files":[{"id":"f1","path":"c1/atlas/runs/r2/report.md","rel_path":"report.md","name":"report.md","size":20,"mod_time":"2026-12-23T10:00:00Z","versions":[{"id":"f0","path":"c1/atlas/runs/r1/report.md","rel_path":"report.md","name":"report.md","size":10}]}],"truncated":false}`}
	srv := httptest.NewServer(m.handler())
	defer srv.Close()
	useMockServer(t, srv.URL)

	if err := chatFilesCmd.Flags().Set("agent", "atlas"); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = chatFilesCmd.Flags().Set("agent", "") }()
	out, err := captureStdoutCov(t, func() error { return chatFilesCmd.RunE(chatFilesCmd, []string{"c_1"}) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "report.md") || !strings.Contains(out, "2") {
		t.Errorf("output lacks the file or its version count:\n%s", out)
	}
	seen := m.seen()
	if len(seen) != 1 || seen[0] != "GET /api/v1/agents/cagentagentagentagent/chats/c_1/files" {
		t.Errorf("calls = %v", seen)
	}
}
