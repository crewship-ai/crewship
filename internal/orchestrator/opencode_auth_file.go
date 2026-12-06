package orchestrator

import (
	"encoding/json"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// OpenCodeAuthFileRel is relative to the agent's isolated run HOME. V2 imports
// this legacy shape into its credential database at first startup (core's
// 20260805200742_import_legacy_credentials migration). Each run has its own
// XDG_DATA_HOME; sidecar-routed provider settings override these dummy keys.
const OpenCodeAuthFileRel = ".local/share/opencode/auth.json"

// opencodeKeySlots is the one table of the variables an OpenCode run carries a
// real provider key under, with OpenCode's provider id. Every entry is written
// to auth.json (renderOpenCodeAuth); Env marks the ones OpenCode also reads
// from its environment, which BuildEnvVarsSidecar overrides
// (apiKeyEnvVarsForAdapter). LLMKeyInAgentEnv, and through it the API tier's
// consumer classification and mode view, read the whole table: a key in
// auth.json is in the agent's files exactly as one in its env is in its
// environment (security review 3, finding 4).
var opencodeKeySlots = map[string]struct {
	ID  string
	Env bool
}{
	"ANTHROPIC_API_KEY": {"anthropic", true}, "OPENAI_API_KEY": {"openai", true},
	"GOOGLE_API_KEY": {"google", true}, "GEMINI_API_KEY": {"google", true},
	"OPENROUTER_API_KEY": {"openrouter", true}, "XAI_API_KEY": {"xai", true},
	"GROQ_API_KEY": {"groq", true}, "DEEPSEEK_API_KEY": {"deepseek", true},
	"MOONSHOT_API_KEY": {"moonshotai", true}, "ZAI_API_KEY": {"zai", true},
	"MINIMAX_API_KEY":  {"minimax", true},
	"OPENCODE_API_KEY": {"opencode", true}, "OPENCODE_GO_API_KEY": {"opencode-go", true},
	// Crewship's own slot: upstream calls the variable ZHIPU_API_KEY for
	// every z.ai/zhipu product, so the native id comes from the slot name.
	// OpenCode does not read this name from its env; it reaches the CLI only
	// through auth.json.
	"ZAI_CODING_PLAN_API_KEY": {"zai-coding-plan", false},
}

// opencodeEnvKeySlots is the Env part of opencodeKeySlots.
func opencodeEnvKeySlots() map[string]struct{} {
	out := map[string]struct{}{}
	for name, slot := range opencodeKeySlots {
		if slot.Env {
			out[name] = struct{}{}
		}
	}
	return out
}

// agentKeySlotsForAdapter is every variable under which a run of this adapter
// hands a real key to the agent side: its env allowlist and, for OpenCode, the
// auth.json slots too.
func agentKeySlotsForAdapter(adapter string) map[string]struct{} {
	out := apiKeyEnvVarsForAdapter(adapter)
	if adapter == "OPENCODE" {
		for name := range opencodeKeySlots {
			out[name] = struct{}{}
		}
	}
	return out
}

func renderOpenCodeAuth(req AgentRunRequest) ([]byte, error) {
	type apiAuth struct {
		Type string `json:"type"`
		Key  string `json:"key"`
	}
	auth := map[string]apiAuth{}
	routed, isRouted := resolveRoutedProvider(req, req.sidecarActive)
	for _, cred := range req.Credentials {
		slot, known := opencodeKeySlots[cred.EnvVarName]
		if !known || cred.HandleOnly || cred.PlainValue == "" || !credEnvDeliverable(cred) || credentialOAuthKind(cred) != oauthNone {
			continue
		}
		id := slot.ID
		// The delivery resolver already orders grants by priority. A second
		// key for the same provider must not silently replace the winner.
		if _, exists := auth[id]; exists {
			continue
		}
		key := cred.PlainValue
		if isRouted && credentialRoutesTo(cred, routed.Spec) {
			key = "dummy-crewship-sidecar"
		} else if !req.allowCredentialWrite(cred, creddelivery.ConsumerAgentFile, sinkOpenCodeAuth) {
			// Credentials v2 (security review 3, finding 4): a real key in a
			// file in the agent's HOME is the agent's, whatever the API tier
			// classified the row as.
			continue
		}
		auth[id] = apiAuth{Type: "api", Key: key}
	}
	// Always replace the complete file, even with {} after unassignment.
	// Never merge in stale authorizations from an earlier run.
	return json.Marshal(auth)
}
