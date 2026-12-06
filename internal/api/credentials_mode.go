package api

// Admin-visible delivery mode of a credential (credentials PRD 1.0 §1, §3,
// M-02).
//
// Every credential an agent could receive is in one of three modes:
//
//   - PROTECTED: the value stays in the sidecar (LLM proxy or MCP gateway) or
//     on the server; the agent sees a placeholder or a sidecar URL.
//   - EXCEPTION: the value reaches the agent's process in plaintext, because an
//     admin approved it with a reason (credentials.agent_delivery) or because
//     it is a provider login without a protected path yet.
//   - REFUSED: no protected path and no exception; a run that needs it fails
//     before decryption.
//
// The mode is never decided here. This file only works out WHICH consumer the
// credential would actually be handed to (the sidecar proxy for a routed LLM
// key, the MCP gateway or the agent's .mcp.json for an HTTP MCP server, the
// env of a stdio MCP server, the agent's env or /secrets for everything else)
// and asks creddelivery.Decide, the single decision point, what it says for
// that consumer. Nothing here decrypts: every input is metadata.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/bedrock"
	"github.com/crewship-ai/crewship/internal/codexauth"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/credname"
	"github.com/crewship-ai/crewship/internal/geminiauth"
	"github.com/crewship-ai/crewship/internal/llmroute"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// agentDeliveryException is the stored value of credentials.agent_delivery
// when an admin approved plaintext delivery to the agent.
const agentDeliveryException = "exception"

// credentialModeFacts is everything the mode depends on. All of it is readable
// without the encryption key.
type credentialModeFacts struct {
	CredentialID string
	Type         string
	Provider     string
	Sensitivity  string
	HandleOnly   bool
	// AgentDelivery is credentials.agent_delivery ("" or "exception").
	AgentDelivery string
	// LoginMode is the provider-login mode (subscription | api_key) of a
	// PROVIDER_LOGIN row; "" means the stored default, subscription.
	LoginMode string
	// ValueShape is the cleartext value-shape marker (credential_value_shape.go).
	ValueShape string
	// EnvVars are the variable names the credential is delivered under
	// (agent_credentials.env_var_name, credential_bindings.slot). The
	// orchestrator routes a key to the sidecar by its variable name when the
	// provider column does not say (credProviderFromEnvVar), so the mode must
	// look at them too.
	EnvVars []string
	// MCPTransports are the transports of the MCP servers the credential is
	// bound to through agent_mcp_bindings ("stdio", "streamable-http", ...).
	MCPTransports []string
	// DirectDelivery is true when the credential also reaches agents outside
	// an MCP binding (agent grant, credential binding or crew link). A
	// credential bound only to MCP servers is judged by those servers alone.
	DirectDelivery bool
	// Runs are the agents it reaches directly, with the variable it arrives
	// under and their adapter and model: whether an LLM key stays in the
	// sidecar depends on the CLI that runs (agentRunConsumer).
	Runs []credentialModeRun
	// KeeperGrant is true when the credential is granted to an agent
	// (agent_credentials), the only grant /keeper/execute accepts.
	KeeperGrant bool
	// KeeperOn is whether Keeper is enabled for the instance.
	KeeperOn bool
	// DeliveryV2 is credentials.delivery_v2: whether a refusal without an
	// exception is enforced or only warned (and the value delivered).
	DeliveryV2 bool
	// CrewService is true when a crew service's env_refs name a slot this
	// credential holds (crewServiceSlotHolders): its value goes into that
	// service container's env, decided as crew_service.
	CrewService bool
	// LocalModelDefault is true when the credential is the workspace-default
	// local-model endpoint (resolveLocalModelEndpoint, branch 2) of an agent
	// that runs a local model. A peer query to that agent inlines the
	// endpoint's key into OPENCODE_CONFIG_CONTENT, the agent's env.
	LocalModelDefault bool
}

// consumerPeerQueryAgentEnv is the mode view's name for the queried agent's
// env in an agent-to-agent query. It is decided as agent_env (Decide knows no
// other name for it); the view lists it on its own line so an admin sees which
// path puts a key the crew's runs keep in the sidecar into an agent's env.
const consumerPeerQueryAgentEnv creddelivery.Consumer = "peer_query_agent_env"

// credentialModeRun is one direct delivery of a credential to an agent.
type credentialModeRun struct {
	EnvVar string
	Shape  agentRunShape
}

// credentialDeliveryMode is the computed mode of one credential.
type credentialDeliveryMode struct {
	Mode     creddelivery.Mode
	Reason   string
	Consumer creddelivery.Consumer
	// Consumers is every consumer the credential would be handed to, sorted.
	Consumers []creddelivery.Consumer
	// PeerQuery is the agent-to-agent query line, nil when a peer query
	// would not move the credential out of the sidecar.
	PeerQuery *credentialConsumerLine
	// CrewService is the crew service line, nil when no crew service's
	// env_refs reference the credential.
	CrewService *credentialConsumerLine
}

// credentialConsumerLine is the mode view's own line for a path that is not a
// run of the crew's agents: an agent-to-agent query (security review 4,
// finding 2) or a crew service container (security review 5, finding 2).
// Like a Keeper refusal it never makes the credential REFUSED: a refused peer
// query fails no run of the crew, only that query, and a refused service slot
// stays empty. An allowed one (an exception) does put the value there, so it
// counts in the aggregate mode. Outcome is what actually happens under the
// current delivery_v2 flag: "exception" (delivered, audited as one),
// "warned" (delivered with a warning and an audit row, flag off) or
// "refused" (refused before decryption: the query fails, the service starts
// without it).
type credentialConsumerLine struct {
	Consumer string `json:"consumer"`
	Mode     string `json:"mode"`
	Reason   string `json:"reason"`
	Outcome  string `json:"outcome"`
}

// modeRank orders modes from best to worst; the worst consumer decides the
// credential's mode, because one plaintext path is enough for the agent to
// hold the value.
var modeRank = map[creddelivery.Mode]int{
	creddelivery.ModeProtected: 0,
	creddelivery.ModeException: 1,
	creddelivery.ModeRefused:   2,
}

// sidecarEnvVarProviders mirrors the orchestrator's credProviderFromEnvVar for
// the variables that route to the sidecar LLM proxy. CURSOR_API_KEY and
// FACTORY_API_KEY are deliberately absent: no proxy exists for them and the
// value goes to the agent's env.
var sidecarEnvVarProviders = map[string]string{
	"ANTHROPIC_API_KEY": "ANTHROPIC",
	"OPENAI_API_KEY":    "OPENAI",
	"GOOGLE_API_KEY":    "GOOGLE",
	"GEMINI_API_KEY":    "GOOGLE",
}

// agentEnvOnlyProviders have no protected path in 1.0 (PRD §3): the agent CLI
// reads the key from its env.
var agentEnvOnlyProviders = map[string]bool{"CURSOR": true, "FACTORY": true}

// isMCPHTTPTransport reports whether an MCP server transport is HTTP-based.
// Everything that is not stdio talks HTTP (streamable-http, sse, http).
func isMCPHTTPTransport(transport string) bool {
	return !strings.EqualFold(strings.TrimSpace(transport), "stdio")
}

// primaryAgentConsumer is the consumer the credential reaches when it is given
// to an agent directly (grant, binding, crew link). It follows the
// orchestrator's routing order (credTypeToProvider, credentialOAuthKind).
func primaryAgentConsumer(f credentialModeFacts) creddelivery.Consumer {
	// A sidecar-held row holding a Claude setup-token is delivered as
	// CLAUDE_CODE_OAUTH_TOKEN, as agentRunConsumerByCredential says.
	if claudeSetupTokenShaped(f.Type, f.ValueShape) {
		return creddelivery.ConsumerAgentEnv
	}
	provider := strings.ToUpper(strings.TrimSpace(f.Provider))
	switch f.Type {
	case CredTypeProviderLogin:
		if providerlogin.Canonical(f.Provider) == bedrock.Provider {
			return creddelivery.ConsumerSidecarProxy
		}
		if f.LoginMode != providerlogin.ModeAPIKey {
			// A subscription seat: Claude's setup-token goes to env, a
			// ChatGPT or Gemini login is rendered as the CLI's auth file.
			switch providerlogin.Canonical(f.Provider) {
			case codexauth.ProviderID, geminiauth.ProviderID:
				return creddelivery.ConsumerAgentFile
			}
			return creddelivery.ConsumerAgentEnv
		}
		// api_key mode: a metered key, routed exactly like an API_KEY of
		// its provider (the rule below, as agentRunConsumerByCredential).
	case CredTypeAICLIToken:
		if codexauth.IsLogin(f.Type, f.Provider) || geminiauth.IsLogin(f.Type, f.Provider) {
			return creddelivery.ConsumerAgentFile
		}
		return creddelivery.ConsumerAgentEnv
	case CredTypeSSHKey, CredTypeCertificate:
		return creddelivery.ConsumerAgentFile
	}
	// Same rule as agentRunConsumerByCredential: only a sidecar-held type can
	// stay in the sidecar, whatever its name or provider says.
	if !orchestrator.SidecarHeldCredential(classificationCredential(f.CredentialID, f.Type, f.Provider, "", f.LoginMode)) {
		return creddelivery.ConsumerAgentEnv
	}
	if agentEnvOnlyProviders[provider] {
		return creddelivery.ConsumerAgentEnv
	}
	if s, ok := llmroute.LookupProvider(provider); ok && s.UpstreamFromCredential {
		return creddelivery.ConsumerSidecarProxy
	}
	for _, v := range f.EnvVars {
		if _, ok := sidecarEnvVarProviders[strings.TrimSpace(v)]; ok {
			return creddelivery.ConsumerSidecarProxy
		}
	}
	if _, ok := llmroute.LookupProvider(provider); ok {
		return creddelivery.ConsumerSidecarProxy
	}
	return creddelivery.ConsumerAgentEnv
}

// llmKeyInRunEnv reports whether the agent run r gets the real value of an LLM
// key the credential alone would leave in the sidecar: the same question
// agentRunConsumer asks at delivery.
func llmKeyInRunEnv(f credentialModeFacts, r credentialModeRun) bool {
	if f.HandleOnly {
		return false
	}
	return orchestrator.LLMKeyInAgentEnv(r.Shape.CLIAdapter, r.Shape.LLMProvider, r.Shape.LLMModel,
		classificationCredential(f.CredentialID, f.Type, f.Provider, r.EnvVar, f.LoginMode))
}

// credentialAgentConsumers lists every consumer the credential would be
// handed to. An HTTP MCP server goes through the sidecar gateway only when
// the gateway rollout flag is on; otherwise its credential lands in the
// agent's .mcp.json / env, which is an agent file.
func credentialAgentConsumers(f credentialModeFacts, mcpGatewayV1 bool) []creddelivery.Consumer {
	set := map[creddelivery.Consumer]bool{}
	for _, t := range f.MCPTransports {
		switch {
		case !isMCPHTTPTransport(t):
			set[creddelivery.ConsumerStdioMCP] = true
		case mcpGatewayV1:
			set[creddelivery.ConsumerMCPGateway] = true
		default:
			set[creddelivery.ConsumerAgentFile] = true
		}
	}
	if len(f.MCPTransports) == 0 || f.DirectDelivery {
		primary := primaryAgentConsumer(f)
		viaProxy := len(f.Runs) == 0
		for _, r := range f.Runs {
			if primary == creddelivery.ConsumerSidecarProxy && llmKeyInRunEnv(f, r) {
				set[creddelivery.ConsumerAgentEnv] = true
			} else {
				viaProxy = true
			}
		}
		if viaProxy {
			set[primary] = true
		}
	}
	out := make([]creddelivery.Consumer, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// computeCredentialDeliveryMode asks creddelivery.Decide about every consumer
// of the credential and returns the worst answer.
func computeCredentialDeliveryMode(f credentialModeFacts, mcpGatewayV1 bool) credentialDeliveryMode {
	consumers := credentialAgentConsumers(f, mcpGatewayV1)
	out := credentialDeliveryMode{Mode: creddelivery.ModeProtected, Consumers: consumers}
	first := true
	for _, c := range consumers {
		d := creddelivery.Decide(creddelivery.Input{
			CredentialID:      f.CredentialID,
			Type:              f.Type,
			Provider:          providerlogin.Canonical(f.Provider),
			Sensitivity:       f.Sensitivity,
			HandleOnly:        f.HandleOnly,
			Part:              creddelivery.PartValue,
			Consumer:          c,
			Purpose:           "agent_run",
			LoginMode:         f.LoginMode,
			ExceptionApproved: f.AgentDelivery == agentDeliveryException,
			ValueShape:        f.ValueShape,
		})
		if first || modeRank[d.Mode] > modeRank[out.Mode] {
			out.Mode, out.Reason, out.Consumer = d.Mode, d.Reason, c
			first = false
		}
	}
	// An agent-to-agent query (security review 4, finding 2) runs the queried
	// agent without a sidecar path: a key its runs keep in the sidecar goes to
	// its env (peerQueryConsumer). The peer query's own resolve
	// (?purpose=peer_query) decides it so, before decryption, and audits it
	// (security review 5, finding 1). It is shown on its own line with what really
	// happens under the current flag. Only an allowed delivery (an exception)
	// counts in the aggregate mode; a refusal, enforced or warned, fails no run
	// of the crew and only adds the line (the Keeper precedent below). With
	// delivery_v2 on, a PROTECTED aggregate therefore still never reaches an
	// agent: such a peer query is refused before decryption.
	if d, ok := peerQueryEnvDecision(f); ok {
		line := &credentialConsumerLine{Consumer: string(consumerPeerQueryAgentEnv), Mode: string(d.Mode), Reason: d.Reason, Outcome: lineOutcome(d, f.DeliveryV2)}
		if d.Allow {
			out.Consumers = append(out.Consumers, consumerPeerQueryAgentEnv)
			sort.Slice(out.Consumers, func(i, j int) bool { return out.Consumers[i] < out.Consumers[j] })
			if first || modeRank[d.Mode] > modeRank[out.Mode] {
				out.Mode, out.Reason, out.Consumer = d.Mode, d.Reason, consumerPeerQueryAgentEnv
				first = false
			}
		}
		out.PeerQuery = line
	}
	// A crew service (security review 5, finding 2): a service whose
	// env_refs name a slot this credential holds gets the value in its
	// container env, an image chosen by whoever edits the crew's services.
	// Listed on its own line like the peer query; only an exception counts
	// in the aggregate.
	if f.CrewService {
		d := creddelivery.Decide(creddelivery.Input{
			CredentialID:      f.CredentialID,
			Type:              f.Type,
			Provider:          providerlogin.Canonical(f.Provider),
			Sensitivity:       f.Sensitivity,
			HandleOnly:        f.HandleOnly,
			Part:              creddelivery.PartValue,
			Consumer:          creddelivery.ConsumerCrewService,
			Purpose:           "crew_service",
			ExceptionApproved: f.AgentDelivery == agentDeliveryException,
		})
		line := &credentialConsumerLine{Consumer: string(creddelivery.ConsumerCrewService), Mode: string(d.Mode), Reason: d.Reason, Outcome: lineOutcome(d, f.DeliveryV2)}
		if d.Allow {
			out.Consumers = append(out.Consumers, creddelivery.ConsumerCrewService)
			sort.Slice(out.Consumers, func(i, j int) bool { return out.Consumers[i] < out.Consumers[j] })
			if first || modeRank[d.Mode] > modeRank[out.Mode] {
				out.Mode, out.Reason, out.Consumer = d.Mode, d.Reason, creddelivery.ConsumerCrewService
				first = false
			}
		}
		out.CrewService = line
	}
	// Keeper (third security review, #7): with Keeper on, an agent holding a
	// grant can have /keeper/execute inject the value into a command in its
	// container. Listed when Keeper would deliver it (handle use, or a Claude
	// setup-token under an admin exception). A Keeper refusal fails no run,
	// it only means Keeper will not inject the value, so it never makes the
	// credential REFUSED here.
	if f.KeeperOn && f.KeeperGrant {
		d := creddelivery.Decide(creddelivery.Input{
			CredentialID:      f.CredentialID,
			Type:              f.Type,
			Provider:          providerlogin.Canonical(f.Provider),
			Sensitivity:       f.Sensitivity,
			HandleOnly:        f.HandleOnly,
			Part:              creddelivery.PartValue,
			Consumer:          creddelivery.ConsumerKeeper,
			Purpose:           "keeper_execute",
			LoginMode:         f.LoginMode,
			ExceptionApproved: f.AgentDelivery == agentDeliveryException,
			ValueShape:        f.ValueShape,
		})
		if d.Allow {
			out.Consumers = append(out.Consumers, creddelivery.ConsumerKeeper)
			sort.Slice(out.Consumers, func(i, j int) bool { return out.Consumers[i] < out.Consumers[j] })
			if first || modeRank[d.Mode] > modeRank[out.Mode] {
				out.Mode, out.Reason, out.Consumer = d.Mode, d.Reason, creddelivery.ConsumerKeeper
			}
		}
	}
	// The gateway does not serve SSE servers (internal_mcp_gateway.go, the
	// orchestrator's mcpGatewayRouted): with the flag on, a credential bound
	// to one is not delivered anywhere, so the server runs without it. Say so
	// instead of PROTECTED (security review 2, finding 10).
	if mcpGatewayV1 {
		for _, t := range f.MCPTransports {
			if isMCPSSETransport(t) {
				out.Mode, out.Reason, out.Consumer = creddelivery.ModeRefused, reasonMCPGatewaySSE, creddelivery.ConsumerMCPGateway
				break
			}
		}
	}
	return out
}

// lineOutcome is what a consumer line's decision does under the flag:
// "exception" (delivered), "warned" (delivered, flag off) or "refused".
func lineOutcome(d creddelivery.Decision, deliveryV2 bool) string {
	switch {
	case d.Allow:
		return "exception"
	case !d.Enforced(deliveryV2):
		return "warned"
	}
	return "refused"
}

// peerQueryEnvDecision is the decision for the queried agent's env in an
// agent-to-agent query, when that query would move the credential there from
// the sidecar; ok is false when it would not.
func peerQueryEnvDecision(f credentialModeFacts) (creddelivery.Decision, bool) {
	if f.HandleOnly {
		return creddelivery.Decision{}, false
	}
	// The workspace-default local-model endpoint: a run proxies its key, a
	// peer query to an agent on a local model writes it to that agent's env
	// (credDeliveryGate.endpointConsumer, security review 6, finding 1).
	if f.LocalModelDefault {
		return peerQueryAgentEnvDecision(f), true
	}
	if len(f.MCPTransports) > 0 && !f.DirectDelivery {
		return creddelivery.Decision{}, false
	}
	primary := primaryAgentConsumer(f)
	if primary != creddelivery.ConsumerSidecarProxy {
		return creddelivery.Decision{}, false
	}
	runs := f.Runs
	if len(runs) == 0 {
		runs = []credentialModeRun{{}}
	}
	moved := false
	for _, r := range runs {
		if !llmKeyInRunEnv(f, r) && peerQueryConsumer(primary, f.Type, f.Provider, r.Shape) == creddelivery.ConsumerAgentEnv {
			moved = true
		}
	}
	if !moved {
		return creddelivery.Decision{}, false
	}
	return peerQueryAgentEnvDecision(f), true
}

// peerQueryAgentEnvDecision is Decide for the credential in the queried
// agent's env.
func peerQueryAgentEnvDecision(f credentialModeFacts) creddelivery.Decision {
	return creddelivery.Decide(creddelivery.Input{
		CredentialID:      f.CredentialID,
		Type:              f.Type,
		Provider:          providerlogin.Canonical(f.Provider),
		Sensitivity:       f.Sensitivity,
		Part:              creddelivery.PartValue,
		Consumer:          creddelivery.ConsumerAgentEnv,
		Purpose:           purposePeerQuery,
		LoginMode:         f.LoginMode,
		ExceptionApproved: f.AgentDelivery == agentDeliveryException,
		ValueShape:        f.ValueShape,
	})
}

// reasonMCPGatewaySSE: the credential is bound to an SSE MCP server, which the
// MCP gateway does not serve, so with the gateway flag on it is withheld.
const reasonMCPGatewaySSE = "mcp_gateway_sse_unsupported"

// isMCPSSETransport reports whether an MCP transport is SSE.
func isMCPSSETransport(transport string) bool {
	return strings.EqualFold(strings.TrimSpace(transport), "sse")
}

// credentialModeExceptionView is the approved exception as the API shows it.
type credentialModeExceptionView struct {
	Reason     string `json:"reason"`
	ApprovedBy string `json:"approved_by"`
	ApprovedAt string `json:"approved_at"`
}

// credentialModeRow is the stored metadata loaded for a batch of credentials.
type credentialModeRow struct {
	facts     credentialModeFacts
	exception *credentialModeExceptionView
}

// loadCredentialModeRows loads the mode facts for the given credentials. The
// crewID narrows env vars, MCP bindings and direct delivery to that crew's
// agents ("" = every agent in the workspace).
func loadCredentialModeRows(ctx context.Context, db *sql.DB, credIDs []string, crewID string) (map[string]*credentialModeRow, error) {
	out := make(map[string]*credentialModeRow, len(credIDs))
	if len(credIDs) == 0 {
		return out, nil
	}
	if err := ensureCredentialValueShapes(ctx, db, credIDs); err != nil {
		return nil, err
	}
	ph := sqlPlaceholders(len(credIDs))
	args := make([]any, len(credIDs))
	for i, id := range credIDs {
		args[i] = id
	}
	rows, err := db.QueryContext(ctx, `
		SELECT c.id, c.type, COALESCE(c.provider,''), COALESCE(c.sensitivity,'STANDARD'),
			COALESCE(c.handle_only,0), COALESCE(c.agent_delivery,''),
			COALESCE(c.agent_delivery_reason,''), COALESCE(c.agent_delivery_by,''), COALESCE(c.agent_delivery_at,''),
			COALESCE((SELECT f.value FROM credential_fields f WHERE f.credential_id = c.id AND f.key = ? LIMIT 1),''),
			`+valueShapeColumn+`
		FROM credentials c WHERE c.id IN (`+ph+`)`, append([]any{providerlogin.PartMode}, args...)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r credentialModeRow
		var handleOnly int
		var reason, by, at string
		if err := rows.Scan(&r.facts.CredentialID, &r.facts.Type, &r.facts.Provider, &r.facts.Sensitivity,
			&handleOnly, &r.facts.AgentDelivery, &reason, &by, &at, &r.facts.LoginMode, &r.facts.ValueShape); err != nil {
			rows.Close()
			return nil, err
		}
		r.facts.HandleOnly = handleOnly != 0
		if r.facts.AgentDelivery == agentDeliveryException {
			r.exception = &credentialModeExceptionView{Reason: reason, ApprovedBy: by, ApprovedAt: at}
		}
		out[r.facts.CredentialID] = &r
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	// Delivery paths: env var names of direct deliveries and MCP transports.
	crewFilter := ""
	var crewArgs []any
	if crewID != "" {
		crewFilter = " AND a.crew_id = ?"
		crewArgs = []any{crewID}
	}
	type pathRow struct {
		kind, credID, value string
	}
	var paths []pathRow
	q := `
		SELECT 'env', ac.credential_id, COALESCE(ac.env_var_name,'')
		FROM agent_credentials ac JOIN agents a ON a.id = ac.agent_id AND a.deleted_at IS NULL
		WHERE ac.credential_id IN (` + ph + `)` + crewFilter + `
		UNION ALL
		SELECT 'env', b.credential_id, b.slot FROM credential_bindings b
		LEFT JOIN agents a ON a.id = b.agent_id
		WHERE b.credential_id IN (` + ph + `)` + bindingCrewFilter(crewID) + `
		UNION ALL
		SELECT 'env', cc.credential_id, '' FROM credential_crews cc
		WHERE cc.credential_id IN (` + ph + `)` + crewLinkFilter(crewID) + `
		UNION ALL
		SELECT 'mcp', mb.credential_id,
			CASE mb.mcp_server_scope
				WHEN 'workspace' THEN COALESCE((SELECT ws.transport FROM workspace_mcp_servers ws WHERE ws.id = mb.mcp_server_id), '')
				ELSE COALESCE((SELECT cs.transport FROM crew_mcp_servers cs WHERE cs.id = mb.mcp_server_id), '')
			END
		FROM agent_mcp_bindings mb JOIN agents a ON a.id = mb.agent_id AND a.deleted_at IS NULL
		WHERE mb.credential_id IN (` + ph + `) AND COALESCE(mb.enabled,1) = 1` + crewFilter
	var qargs []any
	qargs = append(qargs, args...)
	qargs = append(qargs, crewArgs...)
	qargs = append(qargs, args...)
	qargs = append(qargs, bindingCrewArgs(crewID)...)
	qargs = append(qargs, args...)
	qargs = append(qargs, crewArgs...)
	qargs = append(qargs, args...)
	qargs = append(qargs, crewArgs...)
	prow, err := db.QueryContext(ctx, q, qargs...)
	if err != nil {
		return nil, err
	}
	for prow.Next() {
		var p pathRow
		if err := prow.Scan(&p.kind, &p.credID, &p.value); err != nil {
			prow.Close()
			return nil, err
		}
		paths = append(paths, p)
	}
	if err := prow.Err(); err != nil {
		prow.Close()
		return nil, err
	}
	prow.Close()
	if err := loadCredentialModeRuns(ctx, db, out, ph, args, crewArgs); err != nil {
		return nil, err
	}
	if err := loadCredentialModeCrewServices(ctx, db, out, ph, args, crewID); err != nil {
		return nil, err
	}
	defaults, err := localModelDefaultEndpoints(ctx, db, credIDs, crewID)
	if err != nil {
		return nil, err
	}
	for id := range defaults {
		if r, ok := out[id]; ok {
			r.facts.LocalModelDefault = true
		}
	}
	for _, p := range paths {
		r, ok := out[p.credID]
		if !ok {
			continue
		}
		if p.kind == "mcp" {
			if p.value != "" {
				r.facts.MCPTransports = appendUnique(r.facts.MCPTransports, p.value)
			}
			continue
		}
		r.facts.DirectDelivery = true
		if p.value != "" {
			r.facts.EnvVars = appendUnique(r.facts.EnvVars, p.value)
		}
	}
	return out, nil
}

// loadCredentialModeRuns fills Runs: every agent a credential reaches by grant,
// binding or crew link, with the variable it arrives under and the agent's
// adapter and model. crewArgs narrows to one crew's agents (empty = all).
func loadCredentialModeRuns(ctx context.Context, db *sql.DB, out map[string]*credentialModeRow, ph string, args, crewArgs []any) error {
	crewFilter := ""
	if len(crewArgs) > 0 {
		crewFilter = " AND a.crew_id = ?"
	}
	const shape = `COALESCE(a.cli_adapter,''), COALESCE(a.llm_provider,''), COALESCE(a.llm_model,'')`
	q := `
		SELECT 'grant', ac.credential_id, COALESCE(ac.env_var_name,''), ` + shape + `
		FROM agent_credentials ac JOIN agents a ON a.id = ac.agent_id AND a.deleted_at IS NULL
		WHERE ac.credential_id IN (` + ph + `)` + crewFilter + `
		UNION ALL
		SELECT 'binding', b.credential_id, b.slot, ` + shape + `
		FROM credential_bindings b JOIN agents a ON a.deleted_at IS NULL AND a.workspace_id = b.workspace_id
			AND ((b.scope = 'AGENT' AND a.id = b.agent_id) OR (b.scope = 'CREW' AND a.crew_id = b.crew_id) OR b.scope = 'WORKSPACE')
		WHERE b.credential_id IN (` + ph + `)` + crewFilter + `
		UNION ALL
		SELECT 'crew', cc.credential_id, COALESCE(c.name,''), ` + shape + `
		FROM credential_crews cc JOIN credentials c ON c.id = cc.credential_id
		JOIN agents a ON a.crew_id = cc.crew_id AND a.deleted_at IS NULL
		WHERE cc.credential_id IN (` + ph + `)` + crewFilter
	var qargs []any
	for i := 0; i < 3; i++ {
		qargs = append(qargs, args...)
		qargs = append(qargs, crewArgs...)
	}
	rows, err := db.QueryContext(ctx, q, qargs...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, credID string
		var run credentialModeRun
		if err := rows.Scan(&kind, &credID, &run.EnvVar, &run.Shape.CLIAdapter, &run.Shape.LLMProvider, &run.Shape.LLMModel); err != nil {
			return err
		}
		r, ok := out[credID]
		if !ok {
			continue
		}
		if kind == "grant" {
			r.facts.KeeperGrant = true
		}
		// A crew link arrives under the credential's name, folded onto a
		// legal variable the way resolveDeliverySlots does.
		if kind == "crew" && !credname.Valid(run.EnvVar) {
			if folded, ok := credname.Canonical(run.EnvVar); ok {
				run.EnvVar = folded
			}
		}
		r.facts.Runs = append(r.facts.Runs, run)
	}
	return rows.Err()
}

// loadCredentialModeCrewServices sets CrewService on every credential that
// holds a slot a crew service's env_refs name, in the credentials' workspaces
// (crewID "" = every crew there, else that crew only). It resolves the slots
// exactly as the crew-service delivery does (crewServiceSlotHolders).
func loadCredentialModeCrewServices(ctx context.Context, db *sql.DB, out map[string]*credentialModeRow, ph string, args []any, crewID string) error {
	q := `SELECT cr.id, COALESCE(cr.services_json,'') FROM crews cr
		WHERE cr.deleted_at IS NULL AND COALESCE(cr.services_json,'') <> ''
		AND cr.workspace_id IN (SELECT c.workspace_id FROM credentials c WHERE c.id IN (` + ph + `))`
	qargs := append([]any{}, args...)
	if crewID != "" {
		q += ` AND cr.id = ?`
		qargs = append(qargs, crewID)
	}
	rows, err := db.QueryContext(ctx, q, qargs...)
	if err != nil {
		return err
	}
	type crewServices struct{ id, body string }
	var crews []crewServices
	for rows.Next() {
		var c crewServices
		if err := rows.Scan(&c.id, &c.body); err != nil {
			rows.Close()
			return err
		}
		crews = append(crews, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, c := range crews {
		holders, err := crewServiceSlotHolders(ctx, db, c.id, c.body)
		if err != nil {
			return err
		}
		for id := range holders {
			if r, ok := out[id]; ok {
				r.facts.CrewService = true
			}
		}
	}
	return nil
}

// localModelDefaultEndpoints returns the credentials that are the
// workspace-default local-model endpoint of an agent running a local model:
// for each such agent (of crewID, or of the workspaces holding credIDs when
// crewID is ""), the row resolveLocalModelEndpoint would pick, if it passes
// the approved-hosts gate. credIDs nil with a crewID lists them for that crew.
// Metadata only; nothing is decrypted.
func localModelDefaultEndpoints(ctx context.Context, db *sql.DB, credIDs []string, crewID string) (map[string]bool, error) {
	var q string
	var args []any
	switch {
	case crewID != "":
		q = `SELECT a.id, a.workspace_id, COALESCE(a.cli_adapter,''), COALESCE(a.llm_model,'') FROM agents a
			WHERE a.deleted_at IS NULL AND a.crew_id = ?`
		args = []any{crewID}
	case len(credIDs) > 0:
		q = `SELECT a.id, a.workspace_id, COALESCE(a.cli_adapter,''), COALESCE(a.llm_model,'') FROM agents a
			WHERE a.deleted_at IS NULL AND a.workspace_id IN (SELECT c.workspace_id FROM credentials c
				WHERE c.type = ? AND c.id IN (` + sqlPlaceholders(len(credIDs)) + `))`
		args = []any{CredTypeEndpointURL}
		for _, id := range credIDs {
			args = append(args, id)
		}
	default:
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	type agentRow struct{ id, ws string }
	var agents []agentRow
	for rows.Next() {
		var a agentRow
		var adapter, model string
		if err := rows.Scan(&a.id, &a.ws, &adapter, &model); err != nil {
			rows.Close()
			return nil, err
		}
		if orchestrator.UsesLocalEndpointModel(adapter, model) {
			agents = append(agents, a)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, a := range agents {
		var id string
		err := db.QueryRowContext(ctx, `SELECT c.id FROM credentials c WHERE `+workspaceDefaultEndpointWhere+`
			ORDER BY c.created_at DESC, c.id ASC LIMIT 1`, workspaceDefaultEndpointArgs(a.ws, a.id)...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if ok, _ := credhostgate.Deliverable(ctx, db, a.id, id); ok {
			out[id] = true
		}
	}
	return out, nil
}

// bindingCrewFilter narrows credential_bindings to the ones that reach a crew:
// workspace-wide bindings, the crew's own, and those of the crew's agents.
func bindingCrewFilter(crewID string) string {
	if crewID == "" {
		return ""
	}
	return ` AND (b.scope = 'WORKSPACE' OR (b.scope = 'CREW' AND b.crew_id = ?) OR (b.scope = 'AGENT' AND a.crew_id = ?))`
}

func bindingCrewArgs(crewID string) []any {
	if crewID == "" {
		return nil
	}
	return []any{crewID, crewID}
}

func crewLinkFilter(crewID string) string {
	if crewID == "" {
		return ""
	}
	return " AND cc.crew_id = ?"
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// attachDeliveryModes fills delivery_mode, delivery_reason and
// agent_delivery_exception on a page of credential responses, in place. A
// failure leaves the fields empty rather than failing the read: the list is
// still correct, and an empty mode is visibly "unknown", never "protected".
func (h *CredentialHandler) attachDeliveryModes(ctx context.Context, result []credentialResponse) {
	ids := make([]string, len(result))
	for i := range result {
		ids[i] = result[i].ID
	}
	rows, err := loadCredentialModeRows(ctx, h.db, ids, "")
	if err != nil {
		h.logger.Error("attachDeliveryModes: load", "error", err, "n", len(ids))
		return
	}
	for i := range result {
		r, ok := rows[result[i].ID]
		if !ok {
			continue
		}
		m := h.deliveryMode(r.facts)
		result[i].DeliveryMode = string(m.Mode)
		result[i].DeliveryReason = m.Reason
		result[i].DeliveryConsumers = consumerStrings(m.Consumers)
		result[i].DeliveryPeerQuery = m.PeerQuery
		result[i].DeliveryCrewService = m.CrewService
		result[i].AgentDeliveryException = r.exception
	}
}

func consumerStrings(cs []creddelivery.Consumer) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = string(c)
	}
	return out
}

// crewCredentialModeItem is one credential in the crew's mode view.
type crewCredentialModeItem struct {
	CredentialID           string                       `json:"credential_id"`
	Name                   string                       `json:"name"`
	Type                   string                       `json:"type"`
	Provider               string                       `json:"provider"`
	Sensitivity            string                       `json:"sensitivity"`
	DeliveryMode           string                       `json:"delivery_mode"`
	DeliveryReason         string                       `json:"delivery_reason"`
	DeliveryConsumers      []string                     `json:"delivery_consumers"`
	DeliveryPeerQuery      *credentialConsumerLine      `json:"delivery_peer_query,omitempty"`
	DeliveryCrewService    *credentialConsumerLine      `json:"delivery_crew_service,omitempty"`
	AgentDeliveryException *credentialModeExceptionView `json:"agent_delivery_exception"`
}

// crewCredentialModesResponse is GET /api/v1/crews/{crewId}/credential-modes.
type crewCredentialModesResponse struct {
	CrewID       string                   `json:"crew_id"`
	MCPGatewayV1 bool                     `json:"mcp_gateway_v1"`
	Summary      map[string]int           `json:"summary"`
	Credentials  []crewCredentialModeItem `json:"credentials"`
}

// CrewCredentialModes handles GET /api/v1/crews/{crewId}/credential-modes:
// every credential the crew's agents would receive, with its delivery mode,
// so an admin sees before a run which items are protected, which run as an
// exception and which will fail the run. Refused items sort first.
//
// Visibility follows GET /credentials: MEMBER and VIEWER see only the
// credentials they could list there.
func (h *CredentialHandler) CrewCredentialModes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspaceID := WorkspaceIDFromContext(ctx)
	crewID := r.PathValue("crewId")
	found, err := crewExists(ctx, h.db, crewID, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "credential modes: crew exists", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Crew not found")
		return
	}

	// The workspace-default local-model endpoint reaches the crew's agents on
	// a local model without any grant, binding or link (security review 6,
	// finding 1): list it with the rest.
	defaults, err := localModelDefaultEndpoints(ctx, h.db, nil, crewID)
	if err != nil {
		replyInternalError(w, h.logger, "credential modes: local-model endpoint", err)
		return
	}
	defaultUnion := ""
	defaultArgs := make([]any, 0, len(defaults))
	for id := range defaults {
		defaultArgs = append(defaultArgs, id)
	}
	if len(defaultArgs) > 0 {
		defaultUnion = `
			UNION SELECT d.id FROM credentials d WHERE d.id IN (` + sqlPlaceholders(len(defaultArgs)) + `)`
	}
	visFilter, visArgs := credentialVisibilityFilter(RoleFromContext(ctx), UserFromContext(ctx))
	qargs := []any{crewID, crewID, crewID, crewID, crewID}
	qargs = append(qargs, defaultArgs...)
	qargs = append(qargs, workspaceID)
	qargs = append(qargs, visArgs...)
	rows, err := h.db.QueryContext(ctx, `
		WITH crew_creds AS (
			SELECT ac.credential_id AS id FROM agent_credentials ac
			JOIN agents a ON a.id = ac.agent_id AND a.deleted_at IS NULL WHERE a.crew_id = ?
			UNION SELECT cc.credential_id FROM credential_crews cc WHERE cc.crew_id = ?
			UNION SELECT b.credential_id FROM credential_bindings b LEFT JOIN agents a ON a.id = b.agent_id
				WHERE b.scope = 'WORKSPACE' OR (b.scope = 'CREW' AND b.crew_id = ?) OR (b.scope = 'AGENT' AND a.crew_id = ?)
			UNION SELECT mb.credential_id FROM agent_mcp_bindings mb
			JOIN agents a ON a.id = mb.agent_id AND a.deleted_at IS NULL
				WHERE a.crew_id = ? AND mb.credential_id IS NOT NULL AND COALESCE(mb.enabled,1) = 1`+defaultUnion+`
		)
		SELECT c.id, c.name, c.type, COALESCE(c.provider,''), COALESCE(c.sensitivity,'STANDARD')
		FROM credentials c JOIN crew_creds x ON x.id = c.id
		WHERE c.workspace_id = ? AND c.deleted_at IS NULL AND c.status = 'ACTIVE'`+visFilter+`
		ORDER BY c.name, c.id`, qargs...)
	if err != nil {
		replyInternalError(w, h.logger, "credential modes: list", err)
		return
	}
	items := []crewCredentialModeItem{}
	for rows.Next() {
		var it crewCredentialModeItem
		if err := rows.Scan(&it.CredentialID, &it.Name, &it.Type, &it.Provider, &it.Sensitivity); err != nil {
			rows.Close()
			replyInternalError(w, h.logger, "credential modes: scan", err)
			return
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		replyInternalError(w, h.logger, "credential modes: iterate", err)
		return
	}
	rows.Close()

	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].CredentialID
	}
	facts, err := loadCredentialModeRows(ctx, h.db, ids, crewID)
	if err != nil {
		replyInternalError(w, h.logger, "credential modes: facts", err)
		return
	}
	summary := map[string]int{
		string(creddelivery.ModeProtected): 0,
		string(creddelivery.ModeException): 0,
		string(creddelivery.ModeRefused):   0,
	}
	for i := range items {
		fr, ok := facts[items[i].CredentialID]
		if !ok {
			continue
		}
		m := h.deliveryMode(fr.facts)
		items[i].DeliveryMode = string(m.Mode)
		items[i].DeliveryReason = m.Reason
		items[i].DeliveryConsumers = consumerStrings(m.Consumers)
		items[i].DeliveryPeerQuery = m.PeerQuery
		items[i].DeliveryCrewService = m.CrewService
		items[i].AgentDeliveryException = fr.exception
		summary[string(m.Mode)]++
	}
	sort.SliceStable(items, func(i, j int) bool {
		return modeRank[creddelivery.Mode(items[i].DeliveryMode)] > modeRank[creddelivery.Mode(items[j].DeliveryMode)]
	})
	writeJSON(w, http.StatusOK, crewCredentialModesResponse{
		CrewID: crewID, MCPGatewayV1: h.mcpGatewayV1, Summary: summary, Credentials: items,
	})
}
