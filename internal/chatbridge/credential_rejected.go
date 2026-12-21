package chatbridge

import (
	"fmt"
	"net/http"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// credentialRejectedCode marks a run the model provider refused because it
// did not accept the agent's credential (HTTP 401).
const credentialRejectedCode = "model_credential_rejected"

// rejectedCredentialMessage explains a run the provider answered with 401.
//
// The CLI's own text ("Invalid API key · Fix external API key") points at
// the CLI's login screen, which a Crewship agent does not have. The message
// is stored once and shown to everyone in the chat, and the model credential
// is a provider account whose name is withheld below the manage role, so it
// names no credential: it points at readiness, which names the credential to
// those allowed to see it and says how to replace it. Returns "" for any
// other failure.
func rejectedCredentialMessage(runErr error, info *ChatInfo) (string, map[string]any) {
	if orchestrator.InBandFailureStatus(runErr) != http.StatusUnauthorized || info == nil {
		return "", nil
	}
	report := orchestrator.ModelCredentialReadiness(info.CLIAdapter, info.LLMProvider, info.LLMModel, info.Credentials)
	provider := orchestrator.ProviderLabel(report.Provider)
	if provider == "" {
		provider = "The model provider"
	}
	meta := map[string]any{"reason": credentialRejectedCode, "status": http.StatusUnauthorized}
	agent := info.AgentSlug
	if !slugSafe(agent) {
		agent = "<agent>"
	}
	return fmt.Sprintf("%s rejected this agent's model credential (401), so the agent could not answer. "+
		"See which credential it is and how to replace it with `crewship agent credential-readiness %s`; "+
		"replace its value with `crewship credential rotate <credential> --value-stdin`.", provider, agent), meta
}

// rejectedCredentialID names the model credential the provider refused with
// 401, the one the run's readiness picks from the credentials it delivered.
// Returns "" for any other failure or when no delivered credential matched.
func rejectedCredentialID(runErr error, info *ChatInfo) string {
	if orchestrator.InBandFailureStatus(runErr) != http.StatusUnauthorized || info == nil {
		return ""
	}
	report := orchestrator.ModelCredentialReadiness(info.CLIAdapter, info.LLMProvider, info.LLMModel, info.Credentials)
	if report.State != orchestrator.ModelCredentialReady {
		return ""
	}
	return report.CredentialID
}

// slugSafe reports whether s can be pasted into a shell command as is.
func slugSafe(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}
