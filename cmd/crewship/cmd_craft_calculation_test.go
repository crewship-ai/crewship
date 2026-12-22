package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestCraftCLICalculation(t *testing.T) {
	stub := pageStub(t)
	base := "/api/v1/pages/health/craft"
	admission := strings.Repeat("a", 64)
	stub.OnPost(base+"/sessions", func(*http.Request, []byte) (int, []byte, string) {
		return 201, []byte(`{"session_token":"` + admission + `","session_id":"calculation-test"}`), "application/json"
	})
	stub.OnGet(base+"/document/calculation", func(req *http.Request, _ []byte) (int, []byte, string) {
		if req.Header.Get("X-Craft-Session") != admission {
			t.Error("no private admission")
		}
		return 200, []byte(`{"state":"incomplete","version":"7","canEdit":false,"canConfirm":true}`), "application/json"
	})
	var sent []byte
	stub.OnPost(base+"/document/calculation", func(_ *http.Request, body []byte) (int, []byte, string) {
		sent = body
		return 200, []byte(`{"state":"incomplete","version":"7","canEdit":true,"confirmed":true}`), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "calculation", "health")
	if err != nil || !strings.Contains(out, "canConfirm") || sent != nil {
		t.Fatalf("%q %v %s", out, err, sent)
	}
	out, err = runPageCLI(t, "", "craft", "calculation", "health", "--edit-anyway")
	var body map[string]string
	if err != nil || json.Unmarshal(sent, &body) != nil || body["action"] != "edit_anyway" || body["version"] != "7" || !strings.Contains(out, "confirmed") {
		t.Fatalf("%q %v %s", out, err, sent)
	}
}
