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
		return 200, []byte(`{"state":"failed","version":"7","canEdit":false,"canRetry":true}`), "application/json"
	})
	var sent []byte
	stub.OnPost(base+"/document/calculation", func(_ *http.Request, body []byte) (int, []byte, string) {
		sent = body
		return 200, []byte(`{"state":"pending","version":"7","canEdit":false}`), "application/json"
	})
	out, err := runPageCLI(t, "", "craft", "calculation", "health")
	if err != nil || !strings.Contains(out, "canRetry") || sent != nil {
		t.Fatalf("%q %v %s", out, err, sent)
	}
	out, err = runPageCLI(t, "", "craft", "calculation", "health", "--retry")
	var body map[string]string
	if err != nil || json.Unmarshal(sent, &body) != nil || body["action"] != "retry" || body["version"] != "7" || !strings.Contains(out, "pending") {
		t.Fatalf("%q %v %s", out, err, sent)
	}
	if _, err = runPageCLI(t, "", "craft", "calculation", "health", "--retry", "--calculate-signed"); err == nil {
		t.Fatal("two actions at once")
	}
	if _, err = runPageCLI(t, "", "craft", "calculation", "health", "--retry=false", "--calculate-signed"); err != nil || json.Unmarshal(sent, &body) != nil || body["action"] != "calculate_signed" || body["version"] != "7" {
		t.Fatalf("%v %s", err, sent)
	}
	// A decision holds only in the connection it was made in.
	for action, want := range map[string]string{"edit-anyway": "edit_anyway", "share-anyway": "share_anyway"} {
		if out, err = runPageCLI(t, `{"action":"`+action+`","version":"7"}`+"\n", "craft", "connect", "health"); err != nil || json.Unmarshal(sent, &body) != nil || body["action"] != want || body["version"] != "7" {
			t.Fatalf("%s: %q %v %s", action, out, err, sent)
		}
		if _, err = runPageCLI(t, `{"action":"`+action+`"}`+"\n", "craft", "connect", "health"); err == nil {
			t.Fatal("no version:", action)
		}
	}
	var acquired []byte
	stub.OnPost(base+"/lease", func(_ *http.Request, body []byte) (int, []byte, string) {
		acquired = body
		return 200, []byte(`{"mine":true,"generation":"1"}`), "application/json"
	})
	if out, err = runPageCLI(t, `{"action":"acquire","purpose":"restore"}`+"\n", "craft", "connect", "health"); err != nil || strings.TrimSpace(string(acquired)) != `{"purpose":"restore"}` {
		t.Fatalf("%q %v %s", out, err, acquired)
	}
	for _, line := range []string{`{"action":"acquire","purpose":"edit"}`, `{"action":"release","generation":"1","purpose":"restore"}`} {
		if _, err = runPageCLI(t, line+"\n", "craft", "connect", "health"); err == nil {
			t.Fatal("accepted:", line)
		}
	}
	if out, err = runPageCLI(t, `{"action":"calculation"}`+"\n", "craft", "connect", "health"); err != nil || !strings.Contains(out, "canRetry") {
		t.Fatalf("%q %v", out, err)
	}
}
