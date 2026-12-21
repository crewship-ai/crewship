package chatbridge

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// A run the provider answered 401 tells the person which credential it
// refused and how to replace it, instead of the CLI's "Fix external API key".
func TestRejectedCredentialMessage(t *testing.T) {
	info := &ChatInfo{
		AgentSlug:   "badkey",
		CLIAdapter:  "CLAUDE_CODE",
		LLMProvider: "ANTHROPIC",
		Credentials: []orchestrator.Credential{{
			ID: "cred-bad", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: "sk-ant-api03-x",
			Type: "API_KEY", Provider: "ANTHROPIC",
		}},
		CredentialNames: map[string]string{"cred-bad": "BAD_KEY"},
	}
	runErr := fmt.Errorf("run agent: %w", orchestrator.NewInBandFailureStatusError(
		"agent reported a failed run (api_error 401): Invalid API key · Fix external API key", 401))

	msg, meta := rejectedCredentialMessage(runErr, info)
	for _, want := range []string{"Anthropic rejected the credential BAD_KEY (401)", `crewship credential rotate "BAD_KEY" --value-stdin`, "crewship credential assign <credential> badkey"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if meta["reason"] != credentialRejectedCode || meta["credential_name"] != "BAD_KEY" || meta["credential_id"] != "cred-bad" {
		t.Errorf("meta = %v", meta)
	}

	// Without the name the message still says what to check.
	info.CredentialNames = nil
	if msg, _ := rejectedCredentialMessage(runErr, info); !strings.Contains(msg, "crewship agent credential-readiness badkey") {
		t.Errorf("nameless message %q", msg)
	}
	// Any other failure is left to the existing classification.
	if msg, _ := rejectedCredentialMessage(orchestrator.NewInBandFailureStatusError("overloaded", 529), info); msg != "" {
		t.Errorf("a 529 was explained as a rejected credential: %q", msg)
	}
	if msg, _ := rejectedCredentialMessage(errors.New("exit 1"), info); msg != "" {
		t.Errorf("a plain error was explained as a rejected credential: %q", msg)
	}
}
