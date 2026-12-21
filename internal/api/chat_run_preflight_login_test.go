package api

import "testing"

// A ready payer whose provider login expired for good is a block a person
// fixes by logging in again, labelled by the login's name.
func TestSafeChatRunPayer_ExpiredLogin(t *testing.T) {
	got := safeChatRunPayer(agentModelCredential{State: "ready", CredentialName: "codex-login", CredentialID: "cred-1", Provider: "OPENAI", LoginExpired: true})
	if got.State != "login_expired" || got.Label != "codex-login" || got.Provider != "OPENAI" {
		t.Fatalf("payer = %+v", got)
	}
	if ready := safeChatRunPayer(agentModelCredential{State: "ready", CredentialName: "codex-login"}); ready.State != "ready" {
		t.Fatalf("a live login reported as %q", ready.State)
	}
}
