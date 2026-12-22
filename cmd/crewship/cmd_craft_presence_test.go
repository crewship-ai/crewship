package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestCraftCLIPresence(t *testing.T) {
	stub := pageStub(t)
	var sent string
	stub.OnPost("/api/v1/pages/health/craft/presence", func(_ *http.Request, body []byte) (int, []byte, string) {
		sent = string(body)
		return 200, []byte(`{"peers":[{"name":"Jana","kind":"human","editing":true}]}`), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "presence", "health", "--client", "my-script-tab")
	if err != nil || !strings.Contains(out, "Jana") || !strings.Contains(sent, `"client":"my-script-tab"`) {
		t.Fatalf("%v %q %q", err, out, sent)
	}
	if _, err := runPageCLI(t, "", "craft", "presence", "health", "--client", "x"); err == nil {
		t.Fatal("a short tab id was sent")
	}
}
