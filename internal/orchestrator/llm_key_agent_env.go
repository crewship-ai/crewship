package orchestrator

import (
	"fmt"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/bedrock"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credpolicy"
	"github.com/crewship-ai/crewship/internal/llmroute"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// LLM keys that end up in the agent's own environment (credentials v2, K-01).
//
// The API tier classifies an LLM key as creddelivery.ConsumerSidecarProxy —
// PROTECTED, no exception needed, SEALED allowed — because the sidecar CredStore
// serves it. Two env builders here nevertheless write the REAL value into the
// agent's env:
//
//   - BuildEnvVarsSidecar, for an adapter whose CLI reads the key from its env
//     (OpenCode for every provider its run is not proxy-routed to);
//   - BuildEnvVars, the no-sidecar path (a peer query, or the sidecar switched
//     off), which writes every credential it carries.
//
// Both ask agentEnvKeyDecision first: the consumer is then the agent's env, so
// a SEALED key is withheld always and any other key needs an admin exception,
// enforced with credentials.delivery_v2 on and only warned with it off
// (Decision.Enforced). ensureSidecar fails the run on an enforced refusal
// before anything starts, naming the credentials.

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

// proxyClassifiedKey mirrors the API tier's agentRunConsumer for the rows it
// calls ConsumerSidecarProxy: an LLM key of a sidecar-held type, or a provider
// login in api_key mode.
func proxyClassifiedKey(cred Credential) bool {
	return SidecarHeldCredential(cred) && LLMShapedKey(cred)
}

// fileDeliveredLLMKey reports whether cred is an LLM-shaped key of a type this
// run writes under /secrets (and, for CLI_TOKEN and Keeper-off SECRET, into
// the env) regardless of the sidecar. The API tier decides it for the agent;
// the backstop re-decides it here so a stale or bypassed API answer cannot put
// it in the agent's files.
func fileDeliveredLLMKey(cred Credential, keeperEnabled bool) bool {
	if SidecarHeldType(cred.Type) || !LLMShapedKey(cred) || cred.EnvVarName == "" || cred.PlainValue == "" {
		return false
	}
	if keeperEnabled && credpolicy.IsKeeperGated(cred.Type) {
		return false
	}
	return credpolicy.For(cred.Type).FileMounted()
}

// llmKeyAgentConsumer is where an LLM key that reaches the agent lands: its
// files for a file-delivered type, its env otherwise.
func llmKeyAgentConsumer(cred Credential) creddelivery.Consumer {
	if !SidecarHeldType(cred.Type) && credpolicy.For(cred.Type).FileMounted() {
		return creddelivery.ConsumerAgentFile
	}
	return creddelivery.ConsumerAgentEnv
}

// agentEnvKeyDecision is creddelivery.Decide for cred's value in the agent env
// (or, for a file-delivered type, the agent's files).
func agentEnvKeyDecision(cred Credential) creddelivery.Decision {
	return creddelivery.Decide(creddelivery.Input{
		CredentialID:      cred.ID,
		Type:              cred.Type,
		Provider:          cred.Provider,
		Sensitivity:       cred.Sensitivity,
		HandleOnly:        cred.HandleOnly,
		Part:              creddelivery.PartValue,
		Consumer:          llmKeyAgentConsumer(cred),
		Purpose:           "agent_run",
		LoginMode:         cred.decideLoginMode(),
		ExceptionApproved: cred.AgentDeliveryException,
	})
}

// llmKeyEnvWithheld reports whether an env builder must leave cred's value
// out: it is an LLM key the API tier passed as sidecar-held, and Decide refuses
// it for the agent env in a way this run enforces.
func llmKeyEnvWithheld(req AgentRunRequest, cred Credential) bool {
	return proxyClassifiedKey(cred) && agentEnvKeyDecision(cred).Enforced(req.credDeliveryV2)
}

// adapterEnvKeyCandidate is BuildEnvVarsSidecar's selector for the adapter
// API-key override: a value the adapter's CLI reads from env and that the run
// does not proxy-route. credEnvDeliverable and the Decide gate come after it.
func adapterEnvKeyCandidate(cred Credential, allowed map[string]struct{}, routed routedProvider, isRouted bool) bool {
	if cred.PlainValue == "" {
		return false
	}
	if _, ok := allowed[cred.EnvVarName]; !ok {
		return false
	}
	return !(isRouted && credentialRoutesTo(cred, routed.Spec))
}

// LLMKeyInAgentEnv reports whether a run of this adapter and model gets cred's
// real value in the agent env from BuildEnvVarsSidecar. The API tier uses it to
// classify the consumer before decryption, so cred needs no value: a non-empty
// placeholder stands in for it. It answers for the sidecar path only.
func LLMKeyInAgentEnv(cliAdapter, llmProvider, llmModel string, cred Credential) bool {
	allowed := apiKeyEnvVarsForAdapter(cliAdapter)
	if len(allowed) == 0 || cred.HandleOnly || fileOnlyCredential(cred) {
		return false
	}
	cred.PlainValue = "placeholder"
	req := AgentRunRequest{CLIAdapter: cliAdapter, LLMProvider: llmProvider, LLMModel: llmModel, Credentials: []Credential{cred}}
	routed, isRouted := resolveRoutedProvider(req, true)
	return adapterEnvKeyCandidate(cred, allowed, routed, isRouted) && credEnvDeliverable(cred)
}

// agentEnvLLMKeys lists the LLM keys this path would hand to the agent before
// the Decide gate: the sidecar-classified keys the env builder writes into the
// agent env, and every LLM-shaped key of a file-delivered type
// (fileDeliveredLLMKey), on either path.
func agentEnvLLMKeys(req AgentRunRequest, viaSidecar, keeperEnabled bool) []Credential {
	var out []Credential
	if viaSidecar {
		allowed := apiKeyEnvVarsForAdapter(req.CLIAdapter)
		routed, isRouted := resolveRoutedProvider(req, true)
		for _, cred := range req.Credentials {
			if fileDeliveredLLMKey(cred, keeperEnabled) {
				out = append(out, cred)
				continue
			}
			if len(allowed) == 0 || fileOnlyCredential(cred) || (keeperEnabled && credpolicy.IsKeeperGated(cred.Type)) {
				continue
			}
			if adapterEnvKeyCandidate(cred, allowed, routed, isRouted) && credEnvDeliverable(cred) && proxyClassifiedKey(cred) {
				out = append(out, cred)
			}
		}
		return out
	}
	if bedrockRun(req) {
		return nil
	}
	for _, cred := range req.Credentials {
		if fileDeliveredLLMKey(cred, keeperEnabled) {
			out = append(out, cred)
			continue
		}
		if cred.PlainValue == "" || (keeperEnabled && credpolicy.IsKeeperGated(cred.Type)) {
			continue
		}
		if credentialOAuthKind(cred).fileDelivered() || !credEnvDeliverable(cred) || !proxyClassifiedKey(cred) {
			continue
		}
		out = append(out, cred)
	}
	return out
}

// agentEnvLLMKeyRefusal is one LLM key Decide refuses for the agent env.
type agentEnvLLMKeyRefusal struct {
	Credential Credential
	Decision   creddelivery.Decision
	Enforced   bool
}

// agentEnvLLMKeyRefusals runs agentEnvKeyDecision over agentEnvLLMKeys and
// returns the refusals, enforced or only warned.
func agentEnvLLMKeyRefusals(req AgentRunRequest, viaSidecar, keeperEnabled bool) []agentEnvLLMKeyRefusal {
	var out []agentEnvLLMKeyRefusal
	for _, cred := range agentEnvLLMKeys(req, viaSidecar, keeperEnabled) {
		d := agentEnvKeyDecision(cred)
		if d.Allow {
			continue
		}
		out = append(out, agentEnvLLMKeyRefusal{Credential: cred, Decision: d, Enforced: d.Enforced(req.credDeliveryV2)})
	}
	return out
}

// agentEnvLLMKeyRefusedError fails a run whose LLM key would have to reach the
// agent env against an enforced refusal. It names credentials, never values.
// peerQuery marks an agent-to-agent query (AgentRunRequest.SkipSidecar without
// a sidecar path): it has no protected route for the key at all, so the error
// says that this way of querying cannot use a protected key yet, instead of
// leaving the caller to guess why a key the crew's own runs use is refused.
func agentEnvLLMKeyRefusedError(refusals []agentEnvLLMKeyRefusal, peerQuery bool) error {
	var parts []string
	for _, r := range refusals {
		if r.Enforced {
			parts = append(parts, fmt.Sprintf("%s (%s) to %s: %s", r.Credential.ID, r.Credential.EnvVarName, llmKeyAgentConsumer(r.Credential), r.Decision.Reason))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	sort.Strings(parts)
	if peerQuery {
		return fmt.Errorf("credential delivery refused: an agent-to-agent query cannot use a protected key yet, because it would have to put the key into the queried agent's environment; run the task through the crew instead, or have an owner or admin approve an agent delivery exception for a key that is not SEALED: %s", strings.Join(parts, "; "))
	}
	return fmt.Errorf("credential delivery refused: %s", strings.Join(parts, "; "))
}
