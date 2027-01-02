package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

// The server answers with the whole transcript, and one message alone may have
// 16 MB, so a long chat is larger than most other answers.
func TestFetchChatMessages_LargeChat(t *testing.T) {
	serve := func(messages int) *cli.Client {
		text := strings.Repeat("a", 1<<20)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"messages":[`)
			for i := range messages {
				if i > 0 {
					_, _ = io.WriteString(w, ",")
				}
				if _, err := fmt.Fprintf(w, `{"id":"m%d","role":"assistant","content":%q}`, i, text); err != nil {
					return
				}
			}
			_, _ = io.WriteString(w, `]}`)
		}))
		t.Cleanup(srv.Close)
		return cli.NewClient(srv.URL, "token", "ws")
	}
	messages, err := fetchChatMessages(serve(20), "c1")
	if err != nil || len(messages) != 20 {
		t.Fatalf("20 MB chat: %d messages, %v", len(messages), err)
	}
	if _, err := fetchChatMessages(serve(70), "c1"); err == nil || !strings.Contains(err.Error(), "larger than 64 MB") {
		t.Fatalf("chat over the limit: %v", err)
	}
}
