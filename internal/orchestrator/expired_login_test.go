package orchestrator

import (
	"errors"
	"strings"
	"testing"
)

func TestExpiredLoginMessage(t *testing.T) {
	relogin := ExpiredLoginMessage([]ExpiredLogin{{CredentialID: "cred-9", Name: "codex-login", Provider: "OPENAI", NeedsRelogin: true}})
	if !strings.Contains(relogin, `"codex-login" (OpenAI) has expired and can no longer be renewed`) || strings.Contains(relogin, "cred-9") {
		t.Fatalf("relogin text: %q", relogin)
	}
	outage := ExpiredLoginMessage([]ExpiredLogin{{Name: "a", Provider: "OPENAI"}, {Name: "b", Provider: "GOOGLE"}})
	if !strings.Contains(outage, `logins "a" (OpenAI), "b" (Google) have expired`) || !strings.Contains(outage, "tries again") {
		t.Fatalf("outage text: %q", outage)
	}
	if ExpiredLoginMessage(nil) != "" {
		t.Fatal("text without logins")
	}
}

func TestExpiredLoginRefusal(t *testing.T) {
	expired := []ExpiredLogin{{Name: "codex-login", Provider: "OPENAI", NeedsRelogin: true}}
	if err := ExpiredLoginRefusal("CODEX_CLI", "OPENAI", "gpt-5", nil, expired); !errors.Is(err, ErrProviderLoginExpired) {
		t.Fatalf("no model credential left: err = %v", err)
	}
	if err := ExpiredLoginRefusal("CODEX_CLI", "OPENAI", "gpt-5", nil, nil); err != nil {
		t.Fatalf("nothing expired: err = %v", err)
	}
	key := []Credential{{ID: "k", Type: "API_KEY", Provider: "OPENAI", EnvVarName: "OPENAI_API_KEY"}}
	if err := ExpiredLoginRefusal("CODEX_CLI", "OPENAI", "gpt-5", key, expired); err != nil {
		t.Fatalf("another credential still pays: err = %v", err)
	}
}
