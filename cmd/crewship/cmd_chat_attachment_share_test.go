package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A Sheet with formulas Crewship cannot calculate is shared only by the version
// the refusal named.
func TestChatAttachmentShareDocumentAnyway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`[{"id":"cagentagentagentagent","slug":"atlas"}]`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"share_anyway":"4"`) {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"Crewship cannot calculate Sheet1!B1.","code":"share_unconfirmed","version":"4"}`))
			return
		}
		_, _ = w.Write([]byte(`{"page_id":"p1","slug":"chat-p1","application":"gridcraft","state":"ready","shared":true}`))
	}))
	defer srv.Close()
	useMockServer(t, srv.URL)
	cmd := chatAttachmentsShareDocumentCmd
	_ = cmd.Flags().Set("agent", "atlas")
	t.Cleanup(func() { _ = cmd.Flags().Set("agent", ""); _ = cmd.Flags().Set("share-anyway", "") })
	_, err := chatAttachmentDocumentRequest(cmd, []string{"c_abc123", "att_1"}, true)
	if err == nil || !strings.Contains(err.Error(), "Sheet1!B1") || !strings.Contains(err.Error(), "--share-anyway 4") {
		t.Fatal(err)
	}
	_ = cmd.Flags().Set("share-anyway", "4")
	if doc, err := chatAttachmentDocumentRequest(cmd, []string{"c_abc123", "att_1"}, true); err != nil || !doc.Shared {
		t.Fatal(doc, err)
	}
}
