package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestChatAttachmentDocumentColdStart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agents" {
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`[{"id":"cagentagentagentagent","slug":"atlas"}]`))
	}))
	defer srv.Close()
	useMockServer(t, srv.URL)
	for _, tc := range []struct {
		name, timeout string
		share         bool
		want          time.Duration
	}{
		{"open", "", false, 2 * time.Minute},
		{"explicit", "45", false, 45 * time.Second},
		{"share", "", true, 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_HTTP_TIMEOUT", tc.timeout)
			cmd := chatAttachmentsOpenDocumentCmd
			if tc.share {
				cmd = chatAttachmentsShareDocumentCmd
			}
			if err := cmd.Flags().Set("agent", "atlas"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Flags().Set("agent", "") })
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			posts := 0
			http.DefaultTransport = artifactAgentRoundTripper(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return transport.RoundTrip(r)
				}
				posts++
				if r.Body != nil {
					r.Body.Close()
				}
				deadline, ok := r.Context().Deadline()
				if left := time.Until(deadline); !ok || left > tc.want || left < tc.want-time.Second {
					t.Errorf("deadline in %v, want %v", left, tc.want)
				}
				resp := &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody, Request: r}
				if !tc.share && posts == 1 {
					resp.StatusCode = http.StatusTemporaryRedirect
					resp.Header = http.Header{"Location": {"/replayed"}}
				}
				return resp, nil
			})
			if _, err := chatAttachmentDocumentRequest(cmd, []string{"c_abc123", "att_1"}, tc.share); err == nil || posts != 1 {
				t.Fatalf("posts=%d, error=%v; want one failed POST", posts, err)
			}
		})
	}
}
