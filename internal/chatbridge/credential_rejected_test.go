package chatbridge

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// A run the provider answered 401 says the provider refused the model
// credential and how to find and replace it, instead of the CLI's "Fix
// external API key". The message is shown to every chat member, so it names
// no credential (a provider account is hidden below manage).
func TestRejectedCredentialMessage(t *testing.T) {
	info := &ChatInfo{
		AgentSlug:   "badkey",
		CLIAdapter:  "CLAUDE_CODE",
		LLMProvider: "ANTHROPIC",
		Credentials: []orchestrator.Credential{{
			ID: "cred-bad", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: "sk-ant-api03-x",
			Type: "API_KEY", Provider: "ANTHROPIC",
		}},
	}
	runErr := fmt.Errorf("run agent: %w", orchestrator.NewInBandFailureStatusError(
		"agent reported a failed run (api_error 401): Invalid API key · Fix external API key", 401))

	msg, meta := rejectedCredentialMessage(runErr, info)
	for _, want := range []string{"Anthropic rejected this agent's model credential (401)", "crewship agent credential-readiness badkey", "crewship credential rotate <credential> --value-stdin"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "BAD_KEY") || strings.Contains(msg, "cred-bad") {
		t.Errorf("the message names the credential to every chat member: %q", msg)
	}
	if meta["reason"] != credentialRejectedCode || meta["credential_name"] != nil || meta["credential_id"] != nil {
		t.Errorf("meta = %v", meta)
	}

	// A slug that is not safe to paste is not pasted.
	info.AgentSlug = "x$(id)"
	if msg, _ := rejectedCredentialMessage(runErr, info); strings.Contains(msg, "$(id)") {
		t.Errorf("an unsafe slug reached the command: %q", msg)
	}
	// Any other failure is left to the existing classification.
	if msg, _ := rejectedCredentialMessage(orchestrator.NewInBandFailureStatusError("overloaded", 529), info); msg != "" {
		t.Errorf("a 529 was explained as a rejected credential: %q", msg)
	}
	if msg, _ := rejectedCredentialMessage(errors.New("exit 1"), info); msg != "" {
		t.Errorf("a plain error was explained as a rejected credential: %q", msg)
	}
}
