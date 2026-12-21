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
	// The expired ChatGPT login paid for Codex: an API key on the same agent
	// must not take over silently and bill a different account.
	key := []Credential{{ID: "k", Type: "API_KEY", Provider: "OPENAI", EnvVarName: "OPENAI_API_KEY"}}
	if err := ExpiredLoginRefusal("CODEX_CLI", "OPENAI", "gpt-5", key, expired); !errors.Is(err, ErrProviderLoginExpired) {
		t.Fatalf("an API key silently replaced the expired login: err = %v", err)
	}
	if !ExpiredLoginBlocksRun("CODEX_CLI", "OPENAI", "gpt-5", key, expired) {
		t.Fatal("the chat wait and the run disagree")
	}
	// A login of another provider was never this adapter's payer.
	other := []ExpiredLogin{{Name: "claude-login", Provider: "ANTHROPIC", NeedsRelogin: true}}
	if err := ExpiredLoginRefusal("CODEX_CLI", "OPENAI", "gpt-5", key, other); err != nil {
		t.Fatalf("an unrelated expired login refused the run: err = %v", err)
	}
}

func TestExpiredLoginMessageWithoutName(t *testing.T) {
	text := ExpiredLoginMessage([]ExpiredLogin{{Provider: "ANTHROPIC", NeedsRelogin: true}})
	if strings.Contains(text, `""`) || !strings.Contains(text, "login for Anthropic has expired") {
		t.Fatalf("text: %q", text)
	}
}
