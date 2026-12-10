package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// `crewship agent attachment read <id>` asks the local sidecar with the run's
// own token and prints the content to stdout; a refusal is an error, and a
// non-loopback sidecar never receives the token.
func TestAcceptance_AgentAttachmentRead(t *testing.T) {
	t.Setenv("CREWSHIP_AGENT_TOKEN", "verified-run-token")
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer verified-run-token" {
			t.Error("run token omitted")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/attachment/att-1":
			_, _ = w.Write([]byte(`{"id":"att-1","filename":"notes.txt","content_type":"text/plain","size_bytes":5,` +
				`"encoding":"text","content":"<untrusted>hello</untrusted>","truncated":false}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"Attachment not found"}`))
		}
	}))
	defer host.Close()

	out, err := runChatListCLI(t, host.URL, "agent", "attachment", "read", "att-1", "--sidecar", host.URL)
	if err != nil || !strings.Contains(out, "<untrusted>hello</untrusted>") || !strings.Contains(out, "text/plain, 5 bytes, text") {
		t.Fatalf("read: %v %s", err, out)
	}
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "read", "att-other", "--sidecar", host.URL)
	if err == nil || !strings.Contains(out, "Attachment not found") {
		t.Fatalf("refusal: %v %s", err, out)
	}
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "read", "att-1", "--sidecar", "https://example.invalid")
	if err == nil || !strings.Contains(out, "loopback") {
		t.Fatalf("remote sidecar: %v %s", err, out)
	}
}

// The content goes to stdout alone, so `> file` captures exactly it; the
// metadata note goes to stderr.
func TestWriteAgentAttachment_SplitsContentAndNote(t *testing.T) {
	var out, errOut bytes.Buffer
	if err := writeAgentAttachment(&out, &errOut, "image/png", "base64", "iVBORw0K", 6, true); err != nil {
		t.Fatal(err)
	}
	if out.String() != "iVBORw0K\n" {
		t.Errorf("stdout = %q", out.String())
	}
	if errOut.String() != "attachment: image/png, 6 bytes, base64, truncated to the read budget\n" {
		t.Errorf("stderr = %q", errOut.String())
	}
}
