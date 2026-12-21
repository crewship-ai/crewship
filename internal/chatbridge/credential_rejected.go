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
// the CLI's login screen, which a Crewship agent does not have. The person
// needs to know which credential the provider refused and where to replace it.
// The credential is the one readiness says pays for this agent's model; when
// that cannot be told, the message still says what to check. Returns "" for
// any other failure.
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
	name := ""
	if report.CredentialID != "" {
		meta["credential_id"] = report.CredentialID
		name = info.CredentialNames[report.CredentialID]
	}
	agent := info.AgentSlug
	if agent == "" {
		agent = "<agent>"
	}
	if name == "" {
		return fmt.Sprintf("%s rejected this agent's credential (401). "+
			"Check which one it uses with `crewship agent credential-readiness %s`, "+
			"then replace it in Credentials or assign another one.", provider, agent), meta
	}
	meta["credential_name"] = name
	return fmt.Sprintf("%s rejected the credential %s (401), so this agent could not answer. "+
		"Replace its value with `crewship credential rotate %q --value-stdin`, "+
		"or assign another credential with `crewship credential assign <credential> %s`.",
		provider, name, name, agent), meta
}
