package api

import (
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// A credential that carries an API key or custom headers must name an https
// base URL when it is written (create, update, rotate). There is no loopback
// or private-network exemption on write; the sidecar enforces the same rule
// at run time for values stored before it.

func TestEndpointAuthTLSError(t *testing.T) {
	cases := map[string]struct {
		value  string
		wantOK bool
	}{
		"bare http":                    {"http://192.168.1.222:11434/v1", true},
		"bare http public":             {"http://llm.example.com/v1", true},
		"json no auth over http":       {`{"baseURL":"http://127.0.0.1:11434"}`, true},
		"token over https":             {`{"baseURL":"https://llm.example.com/v1","apiKey":"sk-x"}`, true},
		"token over http loopback":     {`{"baseURL":"http://127.0.0.1:11434","apiKey":"sk-x"}`, false},
		"token over http private LAN":  {`{"baseURL":"http://192.168.1.222:11434","apiKey":"sk-x"}`, false},
		"headers over http private":    {`{"baseURL":"http://10.0.0.5:8000","headers":{"X-Key":"v"}}`, false},
		"token over HTTPS upper case":  {`{"baseURL":"HTTPS://llm.example.com/v1","apiKey":"sk-x"}`, true},
		"unparseable left to the gate": {`{"baseURL":`, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			msg := endpointAuthTLSError(tc.value)
			if tc.wantOK && msg != "" {
				t.Fatalf("expected ok, got %q", msg)
			}
			if !tc.wantOK && !strings.Contains(msg, "must use https") {
				t.Fatalf("expected https refusal, got %q", msg)
			}
		})
	}
}

func TestValidateCredentialPayload_EndpointSecretNeedsTLS(t *testing.T) {
	cases := []struct {
		name string
		req  createCredentialRequest
		ok   bool
	}{
		{"ENDPOINT_URL token over http LAN", createCredentialRequest{Type: "ENDPOINT_URL", Provider: "OLLAMA", Value: `{"baseURL":"http://192.168.1.222:11434/v1","apiKey":"sk-x"}`}, false},
		{"ENDPOINT_URL bare http LAN", createCredentialRequest{Type: "ENDPOINT_URL", Provider: "OLLAMA", Value: "http://192.168.1.222:11434/v1"}, true},
		{"OPENAI_COMPAT token over http loopback", createCredentialRequest{Type: "API_KEY", Provider: "OPENAI_COMPAT", Value: `{"baseURL":"http://127.0.0.1:8000/v1","apiKey":"sk-x"}`}, false},
		{"OPENAI_COMPAT token over https", createCredentialRequest{Type: "API_KEY", Provider: "OPENAI_COMPAT", Value: `{"baseURL":"https://llm.example.com/v1","apiKey":"sk-x"}`}, true},
		// dev1 retest: the API_KEY path ran the read-time gate first and
		// quoted its loopback/LAN exemption for a public http host.
		{"OPENAI_COMPAT token over public http", createCredentialRequest{Type: "API_KEY", Provider: "OPENAI_COMPAT", Value: `{"baseURL":"http://llm.example.com/v1","apiKey":"sk-x"}`}, false},
		{"ENDPOINT_URL token over public http", createCredentialRequest{Type: "ENDPOINT_URL", Provider: "OLLAMA", Value: `{"baseURL":"http://llm.example.com/v1","apiKey":"sk-x"}`}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			msg := validateCredentialPayload(&req)
			if tc.ok && msg != "" {
				t.Fatalf("expected ok, got %q", msg)
			}
			if !tc.ok && !strings.Contains(msg, "must use https") {
				t.Fatalf("expected https refusal, got %q", msg)
			}
			if !tc.ok && (strings.Contains(msg, "loopback") || strings.Contains(msg, "private-network")) {
				t.Fatalf("write refusal promises an exemption writes do not have: %q", msg)
			}
		})
	}
}

func TestRotate_EndpointTokenOverHTTPRefused(t *testing.T) {
	t.Parallel()
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	h := NewCredentialHandler(db, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))

	rotate := func(credID string, body map[string]any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := rotationReq(t, "POST", "/api/v1/credentials/"+credID+"/rotate", string(b), userID, wsID)
		req.SetPathValue("credentialId", credID)
		rr := httptest.NewRecorder()
		h.Rotate(rr, req)
		return rr
	}

	// Stored before the stricter rule: a bare LAN endpoint.
	seedEndpointCred(t, db, "ep-lan", wsID, userID, "http://192.168.1.222:11434/v1")
	// Adding a token to it (field merge) must be refused.
	if rr := rotate("ep-lan", map[string]any{"endpoint_auth_token": "tok"}); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "must use https") {
		t.Fatalf("token merge onto http endpoint: %d %s", rr.Code, rr.Body.String())
	}
	// Full-value rotate with a token over http is refused too.
	if rr := rotate("ep-lan", map[string]any{"value": `{"baseURL":"http://192.168.1.222:11434/v1","apiKey":"tok"}`}); rr.Code != http.StatusBadRequest {
		t.Fatalf("full rotate with token over http: %d %s", rr.Code, rr.Body.String())
	}
	var enc string
	if err := db.QueryRow(`SELECT encrypted_value FROM credentials WHERE id = ?`, "ep-lan").Scan(&enc); err != nil {
		t.Fatal(err)
	}
	if dec, _ := encryption.Decrypt(enc); dec != "http://192.168.1.222:11434/v1" {
		t.Fatalf("stored value changed by a refused rotate: %q", dec)
	}
	// Moving to https with the token is accepted.
	if rr := rotate("ep-lan", map[string]any{"value": `{"baseURL":"https://llm.example.com/v1","apiKey":"tok"}`}); rr.Code != http.StatusOK {
		t.Fatalf("https rotate: %d %s", rr.Code, rr.Body.String())
	}
}

func TestValidateCredentialUpdate_EndpointSecretNeedsTLS(t *testing.T) {
	cases := []struct {
		name, credType, provider, value string
		ok                              bool
	}{
		{"ENDPOINT_URL token over http LAN", "ENDPOINT_URL", "OLLAMA", `{"baseURL":"http://192.168.1.222:11434/v1","apiKey":"sk-x"}`, false},
		{"ENDPOINT_URL bare http LAN", "ENDPOINT_URL", "OLLAMA", "http://192.168.1.222:11434/v1", true},
		{"OPENAI_COMPAT headers over http", "API_KEY", "OPENAI_COMPAT", `{"baseURL":"http://10.0.0.5:8000/v1","headers":{"X-Key":"v"}}`, false},
		{"OPENAI_COMPAT token over https", "API_KEY", "OPENAI_COMPAT", `{"baseURL":"https://llm.example.com/v1","apiKey":"sk-x"}`, true},
		{"OPENAI_COMPAT token over public http", "API_KEY", "OPENAI_COMPAT", `{"baseURL":"http://llm.example.com/v1","apiKey":"sk-x"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := validateCredentialUpdate(map[string]interface{}{"value": tc.value}, tc.credType, sql.NullString{}, tc.provider)
			if tc.ok && msg != "" {
				t.Fatalf("expected ok, got %q", msg)
			}
			if !tc.ok && !strings.Contains(msg, "must use https") {
				t.Fatalf("expected https refusal, got %q", msg)
			}
			if !tc.ok && (strings.Contains(msg, "loopback") || strings.Contains(msg, "private-network")) {
				t.Fatalf("write refusal promises an exemption writes do not have: %q", msg)
			}
		})
	}
}

// A write never quotes the read-time loopback/LAN exemption: found on dev1 and
// dev2, where a token on a public http host was refused with a message that
// promised http would work for a LAN host, and the LAN host was then refused.
func TestValidateEndpointURLForWrite_NoExemptionInMessage(t *testing.T) {
	for _, v := range []string{
		`{"baseURL":"http://llm.example.com/v1","apiKey":"sk-x"}`,
		`{"baseURL":"http://127.0.0.1:11434","apiKey":"sk-x"}`,
		`{"baseURL":"http://192.168.1.222:11434","headers":{"X-Key":"v"}}`,
	} {
		msg := validateEndpointURLForWrite(v)
		if msg == "" {
			t.Fatalf("%s: accepted, want refused", v)
		}
		if strings.Contains(msg, "loopback") || strings.Contains(msg, "private-network") {
			t.Fatalf("%s: message promises an exemption writes do not have: %q", v, msg)
		}
		if !strings.Contains(msg, "never sent over plaintext http") {
			t.Fatalf("%s: want the strict write message, got %q", v, msg)
		}
	}
	if msg := validateEndpointURLForWrite(`{"baseURL":"https://llm.example.com/v1","apiKey":"sk-x"}`); msg != "" {
		t.Fatalf("https with token refused: %q", msg)
	}
}
