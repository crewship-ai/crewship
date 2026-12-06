package orchestrator

import (
	"github.com/crewship-ai/crewship/internal/bedrock"
	"github.com/crewship-ai/crewship/internal/llmroute"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// LLM keys that end up on the agent side (credentials v2, K-01).
//
// The API tier classifies an LLM key as creddelivery.ConsumerSidecarProxy —
// PROTECTED, no exception needed, SEALED allowed — because the sidecar CredStore
// serves it. Some runs nevertheless hand the REAL value to the agent:
//
//   - BuildEnvVarsSidecar, for an adapter whose CLI reads the key from its env
//     (OpenCode for every provider its run is not proxy-routed to), and
//     OpenCode's auth.json (agentKeySlotsForAdapter);
//   - BuildEnvVars, the no-sidecar path (a peer query, or the sidecar switched
//     off), which writes every credential it carries.
//
// LLMKeyInAgentEnv lets the API tier classify the first case before it
// decrypts. Every such write also passes the credential write gate
// (credential_write_gate.go), which decides it for the consumer that actually
// receives it and fails the run on an enforced refusal.

// SidecarHeldType reports whether a credential of this type, when it is an LLM
// key, is held by the sidecar CredStore and by no other delivery path of the
// run: API_KEY (credpolicy DeliveryProxy) and ENDPOINT_URL. Their only route
// into the agent is the adapter env override (LLMKeyInAgentEnv) and the
// no-sidecar env builder, both decided here.
//
// Every other type is delivered to the agent whatever its name says: SECRET,
// GENERIC_SECRET, CLI_TOKEN, USERPASS, SSH_KEY and CERTIFICATE are written
// under /secrets (buildCredFilePlan), CLI_TOKEN and Keeper-off SECRET are also
// exported into the env. The sidecar loading the same value as well does not
// make them protected, so the API tier must not call them sidecar_proxy
// (security review 2, finding 3).
func SidecarHeldType(credType string) bool {
	switch credType {
	case "API_KEY", "ENDPOINT_URL":
		return true
	}
	return false
}

// SidecarHeldCredential is SidecarHeldType for a whole credential: a provider
// login in api_key mode is a metered key delivered exactly like an API_KEY
// (credentialOAuthKind returns oauthNone for it, so it takes the CredStore and
// adapter-env paths an API_KEY takes), and is sidecar-held on the same terms.
// The API tier and this package classify it by this function, so the gate,
// the mode view and the backstop agree (M-03). cred needs no value; its mode
// part decides.
func SidecarHeldCredential(cred Credential) bool {
	return SidecarHeldType(cred.Type) || meteredLogin(cred)
}

// meteredLogin reports whether cred is a PROVIDER_LOGIN in api_key mode,
// other than Bedrock (which has its own sidecar proxy and never reaches the
// agent env).
func meteredLogin(cred Credential) bool {
	return cred.isProviderLogin() && cred.loginMode() == providerlogin.ModeAPIKey &&
		providerlogin.Canonical(cred.Provider) != bedrock.Provider
}

// decideLoginMode is the creddelivery.Input LoginMode of cred: its mode part
// for a provider login (subscription when missing), "" for every other type.
func (c Credential) decideLoginMode() string {
	if !c.isProviderLogin() {
		return ""
	}
	return c.loginMode()
}

// LLMShapedKey reports whether cred looks like an LLM key: named by its provider
// column or by its env-var name. Subscription logins and OAuth tokens are
// decided as agent env/file by the API tier already, so they are not LLM keys
// here; a provider login in api_key mode is one (meteredLogin).
func LLMShapedKey(cred Credential) bool {
	switch cred.Type {
	case "AI_CLI_TOKEN", "OAUTH2":
		return false
	case "PROVIDER_LOGIN":
		if !meteredLogin(cred) {
			return false
		}
	}
	if _, ok := llmroute.LookupProvider(cred.Provider); ok {
		return true
	}
	_, ok := llmroute.LookupByEnvVar(cred.EnvVarName)
	return ok
}

// adapterEnvKeyCandidate is BuildEnvVarsSidecar's selector for the adapter
// API-key override: a value the adapter's CLI reads from env and that the run
// does not proxy-route. credEnvDeliverable and the Decide gate come after it.
//
// A login is never an adapter key (security review 3, finding 1): a Codex or
// Gemini login is its CLI's login file and a Claude setup-token is
// CLAUDE_CODE_OAUTH_TOKEN, so neither is copied into OPENAI_API_KEY,
// GEMINI_API_KEY or ANTHROPIC_API_KEY because its grant used that name.
func adapterEnvKeyCandidate(cred Credential, allowed map[string]struct{}, routed routedProvider, isRouted bool) bool {
	if cred.PlainValue == "" || credentialOAuthKind(cred) != oauthNone {
		return false
	}
	if _, ok := allowed[cred.EnvVarName]; !ok {
		return false
	}
	return !(isRouted && credentialRoutesTo(cred, routed.Spec))
}

// LLMKeyInAgentEnv reports whether a run of this adapter and model gets cred's
// real value on the agent side from the sidecar path: in its env
// (BuildEnvVarsSidecar) or, for OpenCode, in auth.json (renderOpenCodeAuth;
// agentKeySlotsForAdapter). The API tier uses it to classify the consumer
// before decryption, so cred needs no value: a non-empty placeholder stands in
// for it. It answers for the sidecar path only.
func LLMKeyInAgentEnv(cliAdapter, llmProvider, llmModel string, cred Credential) bool {
	allowed := agentKeySlotsForAdapter(cliAdapter)
	if len(allowed) == 0 || cred.HandleOnly || fileOnlyCredential(cred) {
		return false
	}
	cred.PlainValue = "placeholder"
	req := AgentRunRequest{CLIAdapter: cliAdapter, LLMProvider: llmProvider, LLMModel: llmModel, Credentials: []Credential{cred}}
	routed, isRouted := resolveRoutedProvider(req, true)
	return adapterEnvKeyCandidate(cred, allowed, routed, isRouted) && credEnvDeliverable(cred)
}
