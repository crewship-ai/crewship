package chatbridge

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A run refused before decryption must tell the user which credential blocked
// it. Found on dev1 and dev2: the host answered 422 naming the credential, the
// bridge dropped the body and the user saw only "failed to resolve chat".
func TestResolveChat_CredentialRefusalReachesTheUser(t *testing.T) {
	const refusal = `credential delivery refused: "GH_TOKEN" (cred-1) to agent_env: sealed_agent_plaintext`
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"credential refusal", http.StatusUnprocessableEntity, `{"error":` + jsonString(refusal) + `}`, refusal},
		{"other 422", http.StatusUnprocessableEntity, `{"error":"agent is archived"}`, "failed to resolve chat"},
		{"refusal text on another status", http.StatusInternalServerError, `{"error":` + jsonString(refusal) + `}`, "failed to resolve chat"},
		{"not json", http.StatusUnprocessableEntity, `credential delivery refused: x`, "failed to resolve chat"},
		{"not found", http.StatusNotFound, `{"error":"chat not found"}`, "failed to resolve chat"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			_, err := NewIPCResolver(ts.URL, "crewshipd", slog.Default()).ResolveChat(context.Background(), "chat-1")
			if err == nil {
				t.Fatal("expected an error")
			}
			var status *ResolveStatusError
			if !errors.As(err, &status) || status.Status != tc.status {
				t.Fatalf("err = %v, want ResolveStatusError %d", err, tc.status)
			}
			if got := chatResolveFailureMessage(err); got != tc.want {
				t.Fatalf("user message = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCredentialRefusalFromBody_IsBounded(t *testing.T) {
	long := "credential delivery refused: " + strings.Repeat("x", 5000)
	got := credentialRefusalFromBody(http.StatusUnprocessableEntity, []byte(`{"error":`+jsonString(long)+`}`))
	if len(got) > 2100 || !strings.HasPrefix(got, "credential delivery refused: ") {
		t.Fatalf("len = %d, prefix ok = %v", len(got), strings.HasPrefix(got, "credential delivery refused: "))
	}
}

func jsonString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
