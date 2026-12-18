package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
)

// `crewship chat attachments open-document|share-document` send the chat
// file's document routes and never print the editor session the first open
// returns.
func TestChatAttachmentDocumentCommands(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/agents" {
			_, _ = w.Write([]byte(`[{"id":"cagentagentagentagent","slug":"atlas"}]`))
			return
		}
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/share") {
			_, _ = w.Write([]byte(`{"page_id":"p1","slug":"chat-p1","application":"gridcraft","state":"ready","shared":true}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"session_token":"` + strings.Repeat("a", 64) + `","session_id":"s1","application_id":"gridcraft","page_id":"p1","generation":1,"version":"1"}`))
	}))
	defer srv.Close()
	useMockServer(t, srv.URL)

	base := "/api/v1/agents/cagentagentagentagent/chats/c_abc123/attachments/att_1/document"
	for _, tc := range []struct {
		name string
		run  func() (chatAttachmentDocumentOut, error)
		want string
	}{
		{"open", func() (chatAttachmentDocumentOut, error) {
			return chatAttachmentDocumentRequest(chatAttachmentsOpenDocumentCmd, []string{"c_abc123", "att_1"}, false)
		}, "POST " + base},
		{"share", func() (chatAttachmentDocumentOut, error) {
			return chatAttachmentDocumentRequest(chatAttachmentsShareDocumentCmd, []string{"c_abc123", "att_1"}, true)
		}, "POST " + base + "/share"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := chatAttachmentsOpenDocumentCmd
			if tc.name == "share" {
				cmd = chatAttachmentsShareDocumentCmd
			}
			if err := cmd.Flags().Set("agent", "atlas"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Flags().Set("agent", "") })
			mu.Lock()
			calls = nil
			mu.Unlock()
			doc, err := tc.run()
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			mu.Lock()
			got := append([]string(nil), calls...)
			mu.Unlock()
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("calls = %v, want [%s]", got, tc.want)
			}
			if doc.PageID != "p1" || doc.Application != "gridcraft" || doc.State != "ready" {
				t.Fatalf("document = %+v", doc)
			}
		})
	}
}

func TestChatAttachmentDocumentCommandsNeedYes(t *testing.T) {
	for _, cmd := range []*cobra.Command{chatAttachmentsOpenDocumentCmd, chatAttachmentsShareDocumentCmd} {
		if err := cmd.RunE(cmd, []string{"c_abc123", "att_1"}); err == nil || !strings.Contains(err.Error(), "--yes") {
			t.Fatalf("%s without --yes: %v", cmd.Name(), err)
		}
	}
}
