package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/composio"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/credpolicy"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/policy"
)

// -----------------------------------------------------------------------------
// Types — payload shapes for the agent-config resolve response.
// -----------------------------------------------------------------------------

// agentConfigData holds the intermediate state during agent config resolution.
type agentConfigData struct {
	agentID        string
	askForms       sql.NullString
	agentSlug      string
	agentName      string
	agentStatus    string
	roleTitle      sql.NullString
	agentRole      sql.NullString
	cliAdapter     string
	toolProfile    string
	wsID           string
	systemPrompt   sql.NullString
	llmModel       sql.NullString
	llmProvider    sql.NullString
	timeoutSecs    int
	memoryEnabled  bool
	memoryRevision int64

	// preferredLanguage is the workspace's preferred language (e.g. "Czech").
	// Resolved while building the system prompt and surfaced in the agent-config
	// response so the chat resolver can also reinforce it at runtime. Empty when
	// the workspace has no preference set.
	preferredLanguage string

	crewID                    sql.NullString
	crewSlug                  sql.NullString
	crewName                  sql.NullString
	crewNetworkMode           sql.NullString
	crewAllowedDomains        sql.NullString
	crewAllowPrivateEndpoints int
	crewMemoryMB              sql.NullInt64
	crewCPUs                  sql.NullFloat64
	crewTTLHours              sql.NullInt64
	crewRuntimeImage          sql.NullString
	crewCachedImage           sql.NullString
	crewCachedRequirements    sql.NullString
	crewDevcontainerConfig    sql.NullString
	crewMiseConfig            sql.NullString
	crewServicesJSON          sql.NullString
	crewMCPConfigJSON         sql.NullString
	agentMCPConfigJSON        sql.NullString

	// wsAllowPrivilegedCredentials is workspaces.allow_privileged_credentials
	// (#1032) — the operator's explicit opt-in to load credentials into a
	// --privileged crew's sidecar CredStore despite the collapsed UID
	// 1001/1002 isolation boundary. 0 (default) means resolveAgentConfig
	// fails closed and omits credentials for a privileged crew.
	wsAllowPrivilegedCredentials int
}

// memberIntegrationEntry describes an MCP integration available to a crew member.
type memberIntegrationEntry struct {
	Name       string   `json:"name"`
	ServerName string   `json:"server_name"`
	Tools      []string `json:"tools"`
}

// crewMemberEntry describes a peer agent within a crew.
type crewMemberEntry struct {
	ID            string                   `json:"id"`
	Name          string                   `json:"name"`
	Slug          string                   `json:"slug"`
	RoleTitle     string                   `json:"role_title"`
	Description   string                   `json:"description"`
	Status        string                   `json:"status"`
	ChatID        string                   `json:"chat_id,omitempty"`
	Integrations  []memberIntegrationEntry `json:"integrations,omitempty"`
	MemoryEnabled bool                     `json:"memory_enabled,omitempty"`
}

// mcpServerEntry describes a resolved MCP server for the agent.
type mcpServerEntry struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	DisplayName string            `json:"display_name"`
	Transport   string            `json:"transport"`
	Endpoint    *string           `json:"endpoint,omitempty"`
	Command     *string           `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	CredToken   string            `json:"cred_token,omitempty"`
	CredType    string            `json:"cred_type,omitempty"`
	CredHeader  string            `json:"cred_header,omitempty"`
	EnvVarName  string            `json:"env_var_name,omitempty"`
	// Tools are the server's enabled tool names (mcp_tool_bindings) — surfaced
	// in the [CONNECTED INTEGRATIONS] prompt block so the agent sees WHAT it
	// can do per integration, not just that one is connected (#862 slice 3).
	Tools []string `json:"tools,omitempty"`
	// DisabledTools are the server's switched-off tool names (mcp_tool_bindings
	// enabled = 0). The sidecar MCP gateway refuses to call them (#2178).
	DisabledTools []string `json:"disabled_tools,omitempty"`
	// Delivery metadata of the bound credential, for creddelivery.Decide on
	// the orchestrator side (credentials v2). Present whenever a deliverable
	// credential is bound, including when the value itself is not sent
	// (MCP gateway v1 fetches it by cred_id). omitempty keeps the payload of
	// an unbound server unchanged.
	CredID                     string `json:"cred_id,omitempty"`
	CredCredentialType         string `json:"cred_credential_type,omitempty"`
	CredSensitivity            string `json:"cred_sensitivity,omitempty"`
	CredHandleOnly             bool   `json:"cred_handle_only,omitempty"`
	CredAgentDeliveryException bool   `json:"cred_agent_delivery_exception,omitempty"`
}

// mcpServerRow is a raw DB row for an MCP server definition. icon
// distinguishes Composio-managed rows (icon='composio') from legacy MCP
// servers — the default-connector legacy gate keys off it.
type mcpServerRow struct {
	id, name, displayName, transport     string
	endpoint, command, argsJSON, envJSON *string
	icon                                 *string
	// defaultAccess is the stored audience — "all" or "bound-only" (#2072).
	// Read here so the runtime cascade and the resolve endpoint answer the
	// same question from the same fact.
	defaultAccess string
}

// installedSkillResponse is the per-skill payload that ships in the
// resolveAgentConfig response so the bridge can hand it to the
// orchestrator's per-CLI skill writer. Content is the reconstructed
// SKILL.md (frontmatter + body) — anthropic and other upstream skills
// don't store frontmatter as a discrete field, so we synthesise it from
// the columns we have.
type installedSkillResponse struct {
	Slug    string `json:"slug"`
	Vendor  string `json:"vendor,omitempty"`
	Content string `json:"content"`
}

// -----------------------------------------------------------------------------
// Main resolve entry point — orchestrates the sub-resolvers below.
// -----------------------------------------------------------------------------

func (h *InternalHandler) resolveAgentConfig(w http.ResponseWriter, r *http.Request, agentID string) {
	// Agent-only entry point — no chat opener known. PR-E F6: empty
	// opener means the response won't include a peer card hint and
	// the orchestrator will skip the [PEER CONTEXT] block.
	h.resolveAgentConfigWithOpener(w, r, agentID, "", "", "")
}

// resolveAgentConfigWithOpener is the chat-aware sibling that
// surfaces the opener_user_id into the response so the orchestrator
// can inject exactly one peer card (the opener's) at session start.
// Called from ResolveChat which knows the (chat → created_by)
// linkage; everyone else uses the zero-arg path.
//
// purpose is "" for a run of the agent itself, or purposePeerQuery when the
// config is for an agent-to-agent query: that run has no sidecar path, so the
// delivery gate decides a key the agent's own runs keep in the sidecar for the
// queried agent's env, before anything is decrypted (peerQueryConsumer).
func (h *InternalHandler) resolveAgentConfigWithOpener(w http.ResponseWriter, r *http.Request, agentID, openedByUserID, visibility, purpose string) {
	if receipt := chataudience.ReceiptFromContext(r.Context()); receipt != nil {
		current, err := chataudience.CaptureTrusted(r.Context(), h.db, receipt.ChatID, receipt.UserID, receipt)
		if err != nil {
			replyInternalError(w, h.logger, "recheck human authority before context", err)
			return
		}
		if current == nil {
			replyError(w, http.StatusNotFound, "Chat not found")
			return
		}
	}
	data, err := h.loadAgentData(r, agentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "Agent not found")
			return
		}
		replyInternalError(w, h.logger, "resolve agent config", err)
		return
	}

	// Auto-migrate crew JSON blob to integration tables if present.
	if data.crewMCPConfigJSON.Valid && data.crewMCPConfigJSON.String != "" && data.crewID.Valid {
		if err := MigrateJSONBlobToCrewServers(r.Context(), h.db, h.logger, data.crewID.String, data.wsID, data.crewMCPConfigJSON.String); err != nil {
			h.logger.Warn("auto-migrate crew MCP config in resolveAgentConfig", "crew_id", data.crewID.String, "error", err)
		}
	}

	// Auto-migrate agent JSON blob to integration tables if present.
	if data.agentMCPConfigJSON.Valid && data.agentMCPConfigJSON.String != "" && data.crewID.Valid {
		if err := MigrateJSONBlobToAgentServers(r.Context(), h.db, h.logger, agentID, data.crewID.String, data.wsID, data.agentMCPConfigJSON.String); err != nil {
			h.logger.Warn("auto-migrate agent MCP config in resolveAgentConfig", "agent_id", agentID, "error", err)
		}
	}

	// Whatever happened above, only what the integrations allow runs from JSON.
	mcpNotices, replacedMCP := h.limitMCPConfigsToRunnable(r.Context(), data, agentID)

	// One delivery gate for the whole resolution: every credential path below
	// asks it before decrypting, and an enforced refusal fails the run with an
	// error naming the credential (credential_delivery_gate.go).
	gate := h.newRunDeliveryGate(agentID)
	if purpose == purposePeerQuery {
		// Security review 5, finding 1: the peer query's own resolve is the
		// one that decides, audits and refuses; nothing downstream can.
		gate.purpose, gate.peerQuery = purposePeerQuery, true
	}
	if purpose == purposeDelegation {
		// A normal run with a sidecar; only the audit label differs.
		gate.purpose = purposeDelegation
	}
	creds, expiredLogins, err := h.resolveAgentCredentialsGated(r, agentID, gate)
	if err != nil {
		if replyDeliveryRefused(w, err) {
			return
		}
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	// #1032: a --privileged crew container drops no-new-privileges +
	// CapDrop:ALL, collapsing the UID 1001 (agent) / 1002 (sidecar) boundary
	// that normally keeps a compromised agent from reading the sidecar's
	// process memory — and with it any credentials loaded into its
	// CredStore. Fail closed (omit credentials entirely) unless the
	// workspace has explicitly accepted that trade-off. blockPrivilegedCreds
	// is re-applied after every downstream step that can repopulate creds
	// (auto-resolve from MCP configs pulls straight from the workspace
	// vault regardless of what "existing" already holds) so the gate can't
	// be bypassed by an MCP server referencing the same env var.
	blockPrivilegedCreds := data.crewIsPrivileged() && data.wsAllowPrivilegedCredentials == 0
	if blockPrivilegedCreds {
		h.logger.Warn("privileged crew: refusing to load credentials into sidecar CredStore (#1032, fail-closed) — set allow_privileged_credentials on the workspace to opt in",
			"agent_id", agentID, "crew_id", data.crewID.String, "workspace_id", data.wsID)
		creds = nil
	}

	// Auto-resolve credentials referenced in crew/agent MCP configs. Skipped
	// entirely when blocked — creds is already nil and there's no point
	// paying for the DB round-trip just to discard the result.
	if !blockPrivilegedCreds {
		creds = h.autoResolveMCPCredentialsGated(r.Context(), agentID, data.wsID, creds, gate,
			data.crewMCPConfigJSON.String, data.agentMCPConfigJSON.String)
	}

	sysPrompt, err := h.loadAgentSystemPrompt(r, data, creds, agentID)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	crewMembers, err := h.resolveCrewMembers(r, data, agentID)
	if err != nil {
		h.logger.Error("resolve crew members", "error", err)
		// Non-fatal: continue with empty members
	}

	// Only a LEAD orchestrates, so only a LEAD pays for the link lookup.
	var connectedCrews []connectedCrewEntry
	if data.agentRole.Valid && data.agentRole.String == "LEAD" && data.crewID.Valid {
		connectedCrews = h.resolveConnectedCrews(r, data.wsID, data.crewID.String)
	}

	networkMode, allowedDomains := h.resolveNetworkPolicy(data)

	memoryMB, cpus, ttlHours := h.resolveContainerResources(data)

	resolvedMCP, err := h.resolveAgentMCPServersGated(r, data, agentID, gate)
	if err != nil {
		replyInternalError(w, h.logger.With("agent_id", agentID), "resolve MCP servers of the agent", err)
		return
	}
	mcpServers := withoutReplaced(resolvedMCP, replacedMCP, h.mcpGatewayV1.Load())
	// #1032: resolveAgentMCPServers has its OWN independent credential path
	// (agent_mcp_bindings.credential_id, decrypted into CredToken) — entirely
	// separate from the agent_credentials path blockPrivilegedCreds already
	// covers. That token flows into the orchestrator's MCPServerConfig and
	// from there into the sidecar's mcp_servers payload, i.e. the exact
	// sidecar-memory exposure this gate exists to prevent. Strip it here too;
	// keep the server DEFINITIONS (name/endpoint/transport) so the agent still
	// sees what integrations exist, just without live credential material.
	if blockPrivilegedCreds {
		for i := range mcpServers {
			mcpServers[i].CredToken = ""
			mcpServers[i].CredType = ""
			mcpServers[i].CredHeader = ""
		}
	}

	// Auto-resolve credentials from table-based MCP servers' env_json.
	if len(mcpServers) > 0 {
		var envJsons []string
		for _, srv := range mcpServers {
			if len(srv.Env) > 0 {
				if b, err := json.Marshal(map[string]interface{}{"mcpServers": map[string]interface{}{srv.Name: map[string]interface{}{"env": srv.Env, "transport": srv.Transport}}}); err == nil {
					envJsons = append(envJsons, string(b))
				}
			}
		}
		if len(envJsons) > 0 && !blockPrivilegedCreds {
			creds = h.autoResolveMCPCredentialsGated(r.Context(), agentID, data.wsID, creds, gate, envJsons...)
		}
	}

	h.warnBareCredentialNames(agentID, mcpServers, creds)

	// For OAUTH2 credentials that were auto-resolved (client_id/secret),
	// also include the access token so the orchestrator can write tokens.json.
	// Skipped when blocked, same reasoning as above.
	if !blockPrivilegedCreds {
		creds = h.resolveOAuthAccessTokensGated(r, agentID, creds, gate)
	}

	// Every credential path of this run has now asked the gate. An enforced
	// refusal fails the run here, naming the credentials; the refused parts
	// were never decrypted.
	if err := gate.err(); err != nil {
		replyDeliveryRefused(w, err)
		return
	}

	// [KEEPER] section — credential access control instructions
	roleStr := "AGENT"
	if data.agentRole.Valid && data.agentRole.String != "" {
		roleStr = data.agentRole.String
	}
	if h.keeperEnabled.Load() {
		keeperBlock := h.buildKeeperBlock(data.agentSlug, creds)
		if keeperBlock != "" {
			sysPrompt += "\n\n" + keeperBlock
		}
		// #1364: the resolver is the single chokepoint for credential isolation
		// under Keeper. Which types are gated is decided by the credpolicy table
		// (not a scattered `== "SECRET"` special case), so a new credential type
		// is governed by one row rather than by editing every delivery path.
		//
		// Log the withhold HERE — this is where it actually happens and where
		// the plaintext still exists to name (env var only, never the value).
		// The value is then blanked so it never leaves the API process, making
		// the orchestrator env/file/MCP gates defense-in-depth.
		for i := range creds {
			if credpolicy.IsKeeperGated(creds[i].Type) && creds[i].Value != "" {
				h.logger.Warn("credential withheld under Keeper — reachable only via /keeper/request",
					"agent_slug", data.agentSlug, "env_var", creds[i].EnvVar, "type", creds[i].Type)
			}
		}
		withholdKeeperSecretValues(creds)
	}

	// [CONNECTED INTEGRATIONS] section — appended after MCP resolution so the
	// agent knows which third-party apps (YouTube, Gmail, …) it can already
	// drive through its tools, instead of disclaiming access. Empty when the
	// agent has no MCP servers.
	if integrationsBlock := buildConnectedIntegrationsBlock(mcpServers); integrationsBlock != "" {
		sysPrompt += "\n\n" + integrationsBlock
	}

	// [CONTAINER RESOURCES] section — tells the agent which datastores
	// (Redis/Postgres/…) and CLI tools (ansible/kubectl/git/…) its crew
	// container already has, so it uses them directly instead of probing
	// or trying to install. Non-fatal: a resolver error logs and omits
	// the block (mirrors how the integrations/routines blocks fail soft).
	var crewResources *CrewResources
	if data.crewID.Valid && data.crewID.String != "" {
		cr, err := ResolveCrewResources(r.Context(), h.db, data.crewID.String)
		if err != nil {
			h.logger.Warn("resolve crew resources", "crew_id", data.crewID.String, "error", err)
		} else {
			crewResources = cr
			if resourcesBlock := buildContainerResourcesBlock(cr); resourcesBlock != "" {
				sysPrompt += "\n\n" + resourcesBlock
			}
		}
	}

	crewIDStr := ""
	crewSlugStr := ""
	if data.crewID.Valid {
		crewIDStr = data.crewID.String
	}
	if data.crewSlug.Valid {
		crewSlugStr = data.crewSlug.String
	}

	// [NETWORK POLICY — NOT ENFORCED] (#1648). Every other surface that
	// reports network_mode tells a person; this one tells the agent, and the
	// agent acts on it — an agent that believes its egress is fenced will
	// treat an outbound call as contained and may skip a precaution because
	// "the allowlist will catch it". So when the container provider cannot
	// apply the configured mode, the agent is told to work as though the
	// network were open, in the same voice as the other prompt blocks.
	//
	// Derived from the provider's capability report through the same helper
	// the crew read paths use — one rule, one place. When the mode IS
	// enforced the block is empty and nothing is appended, so the prompt for
	// a fenced crew is byte-identical to what it was before this existed.
	egress := egressEnforcementFor(h.container, crewIDStr, crewSlugStr, networkMode, allowedDomains)
	if block := buildNetworkPolicyBlock(networkMode, egress); block != "" {
		h.logger.Warn("agent is being told its egress fence is not enforced",
			"agent_id", agentID, "crew_id", crewIDStr, "network_mode", networkMode)
		sysPrompt += "\n\n" + block
	}

	llmModelStr := ""
	if data.llmModel.Valid {
		llmModelStr = data.llmModel.String
	}

	installedSkills, err := h.resolveInstalledSkills(r, agentID)
	if err != nil {
		// Skill materialisation is non-fatal. The [SKILLS AVAILABLE]
		// system-prompt block already loaded skills inline above; the
		// per-CLI on-disk paths are a discoverability bonus, not the
		// primary route. Logging is enough.
		h.logger.Warn("resolve installed skills", "agent_id", agentID, "error", err)
		installedSkills = nil
	}

	// [HITL] approval_mode — derive the harbormaster gate mode from the
	// crew's autonomy_level policy (#810). This is what the request-builder
	// stamps onto every dispatched run; before this it was never set and the
	// gate short-circuited Approved on every path. nil resolver (tests /
	// policy disabled) → "" → ModeNone, i.e. today's behaviour.
	approvalMode := ""
	if h.policyResolver != nil && data.crewID.Valid && data.crewID.String != "" {
		if pol, perr := h.policyResolver.Resolve(r.Context(), data.crewID.String); perr != nil {
			h.logger.Warn("resolve crew policy for approval_mode", "crew_id", data.crewID.String, "error", perr)
		} else {
			approvalMode = policy.ApprovalModeForLevel(pol.AutonomyLevel)
		}
	}

	resp := map[string]interface{}{
		"agent_id":      agentID,
		"agent_slug":    data.agentSlug,
		"ask_forms":     data.askForms.String,
		"agent_role":    roleStr,
		"agent_status":  data.agentStatus,
		"crew_id":       crewIDStr,
		"crew_slug":     crewSlugStr,
		"container_id":  "",
		"cli_adapter":   data.cliAdapter,
		"llm_model":     llmModelStr,
		"llm_provider":  data.llmProvider.String,
		"system_prompt": sysPrompt,
		"tool_profile":  data.toolProfile,
		"credentials":   creds,
		// expired_logins: provider logins left out of this run because their
		// access token expired and could not be renewed. A chat keeps the
		// person's message and waits for a new login (B9).
		"expired_logins":     expiredLogins,
		"timeout_seconds":    data.timeoutSecs,
		"workspace_id":       data.wsID,
		"preferred_language": data.preferredLanguage,
		"memory_enabled":     data.memoryEnabled,
		"memory_revision":    data.memoryRevision,
		"crew_members":       crewMembers,
		"connected_crews":    connectedCrews,
		// network_mode is the CONFIGURED policy; network_mode_enforced says
		// whether this instance's runtime actually applies it. Always
		// present, for the same reason as on the crew response: an absent
		// key reads as "yes", which is the assumption the defect was made of.
		"network_mode":            networkMode,
		"network_mode_enforced":   egress.Enforced,
		"allowed_domains":         allowedDomains,
		"allow_private_endpoints": data.crewAllowPrivateEndpoints != 0,
		// The workspace flag the runtime checks before it starts a
		// privileged crew container (devcontainer.CheckPrivilegedStart).
		"workspace_allows_privileged": data.wsAllowPrivilegedCredentials != 0,
		"memory_mb":                   memoryMB,
		"cpus":                        cpus,
		"ttl_hours":                   ttlHours,
		"mcp_servers":                 mcpServers,
		"runtime_image":               data.crewRuntimeImage.String,
		"cached_image":                data.crewCachedImage.String,
		"cached_requirements":         data.crewCachedRequirements.String,
		// Effective, not raw column: this is what internal/chatbridge (via
		// resolver.go's chatResolveResponse.DevcontainerConfig) uses to
		// decide whether the crew needs provisioning before the chat path
		// starts a container. A NULL column reported as "" here made a
		// defaulted crew look like it declared no features, so it launched
		// straight from the bare runtime image with no agent CLI.
		"devcontainer_config":   data.effectiveDevcontainerConfig(),
		"mise_config":           data.crewMiseConfig.String,
		"services_json":         data.crewServicesJSON.String,
		"crew_mcp_config_json":  data.crewMCPConfigJSON.String,
		"agent_mcp_config_json": data.agentMCPConfigJSON.String,
		"mcp_config_notices":    append(mcpNotices, gate.notices...),
		"installed_skills":      installedSkills,
		"crew_resources":        crewResources,
		"approval_mode":         approvalMode,
	}
	// The crew's services resolve their env_refs here, from the crew's own
	// delivery set decided as crew_service (crewServiceEnvForRefs), exactly as
	// the DB-side start paths do. The agent's run credentials above were
	// decided for the agent's run and are never a service's env source
	// (security review 4, finding 1).
	if crewIDStr != "" && strings.TrimSpace(data.crewServicesJSON.String) != "" {
		serviceEnv, err := crewServiceEnvForRefs(r.Context(), h.db, crewIDStr, data.crewServicesJSON.String)
		switch {
		case errors.Is(err, errCrewServiceEnvUnreadable):
			// As on the DB path: the crew starts without its sidecars rather
			// than with sidecars missing their secrets.
			h.logger.Warn("crew services withheld: env_refs could not be resolved", "crew_id", crewIDStr, "error", err)
			resp["services_json"] = ""
		case err != nil:
			// An undecodable column: the chat path reports it when it decodes.
		case len(serviceEnv) > 0:
			resp["service_env"] = serviceEnv
		}
	}
	// Only when there is something to explain — mirrors the omitempty on the
	// crew response so an enforcing instance's payload is unchanged.
	if egress.Reason != "" {
		resp["network_mode_unenforced_reason"] = egress.Reason
	}
	// #955/#961: the local-model endpoint resolved from the vault (per-agent
	// ENDPOINT_URL cred → workspace default), replacing the server-global
	// CREWSHIP_LOCAL_MODEL_BASE_URL. base_url is "" when none is set, in which
	// case the orchestrator applies the deprecated env fallback. api_key/headers
	// carry optional auth for an authenticated endpoint and travel only on this
	// internal resolve channel (never on a user-facing read path).
	localEndpoint := resolveLocalModelEndpoint(r.Context(), h.db, h.logger, agentID, data.wsID, creds, gate, creddelivery.ConsumerSidecarProxy)
	// A peer query decides the endpoint's key for the agent env
	// (gate.endpointConsumer); an enforced refusal fails it like any other
	// row, before the key was opened (security review 6, finding 1).
	if err := gate.err(); err != nil {
		replyDeliveryRefused(w, err)
		return
	}
	if blockPrivilegedCreds {
		// #1032 / security review 3, finding 6: a privileged crew gets no
		// credential material at all, so the endpoint's auth does not travel
		// either (the URL alone is not a secret).
		localEndpoint.APIKey, localEndpoint.Headers = "", nil
	}
	resp["local_model_base_url"] = localEndpoint.BaseURL
	if localEndpoint.APIKey != "" {
		resp["local_model_api_key"] = localEndpoint.APIKey
	}
	if len(localEndpoint.Headers) > 0 {
		resp["local_model_headers"] = localEndpoint.Headers
	}
	if localEndpoint.APIKey != "" || len(localEndpoint.Headers) > 0 {
		// The source credential's delivery metadata, so the orchestrator's
		// write gate decides the key when it has to inline it.
		resp["local_model_credential"] = localModelCredentialMeta{
			ID: localEndpoint.CredentialID, Type: localEndpoint.Type, Provider: localEndpoint.Provider,
			Sensitivity: localEndpoint.Sensitivity, AgentDeliveryException: localEndpoint.AgentDeliveryException,
		}
	}
	// The same endpoint, delivered a second way: as an OPENAI_COMPAT entry in
	// the credential list so the sidecar's CredStore holds the key and the
	// agent's OpenCode config can point at 127.0.0.1 with a dummy. This is what
	// closes the #961 leak. resp is rebuilt rather than mutated in place because
	// resp["credentials"] captured the slice header above.
	//
	// Gated on blockPrivilegedCreds like every other step that repopulates
	// creds. A privileged crew collapses the UID 1001/1002 boundary, so #1032
	// refuses to put ANY credential in a CredStore the agent can read out of the
	// sidecar's memory — and this is a credential. Withholding it also stops the
	// orchestrator routing (resolveRoutedProvider asks for the credential, not
	// just for the key), so such a run stays on exactly the path it takes today.
	if !blockPrivilegedCreds {
		if withEndpoint, added := h.appendProxiedEndpointCredential(creds, localEndpoint); added {
			creds = withEndpoint
			resp["credentials"] = creds
		}
	}
	// PR-E F6 — opener identity + role title for the orchestrator's
	// PERSONA / peer card injection. opener is "" for agent-only
	// resolves (no chat in play); role_title is "" when the agent
	// row has no role_title (rare).
	if openedByUserID != "" {
		resp["opened_by_user_id"] = openedByUserID
	}
	if visibility != "" {
		resp["visibility"] = visibility
	}
	if data.roleTitle.Valid && data.roleTitle.String != "" {
		resp["role_title"] = data.roleTitle.String
	}
	if receipt := chataudience.ReceiptFromContext(r.Context()); receipt != nil {
		current, err := chataudience.CaptureTrusted(r.Context(), h.db, receipt.ChatID, receipt.UserID, receipt)
		if err != nil {
			replyInternalError(w, h.logger, "recheck human authority", err)
			return
		}
		if current == nil {
			replyError(w, http.StatusNotFound, "Chat not found")
			return
		}
		allowed, err := chataudience.CanReadArtifactConversation(r.Context(), h.db, current.ChatID, current.UserID, current.WorkspaceID, true)
		if err != nil {
			replyInternalError(w, h.logger, "audit private conversation context", err)
			return
		}
		if !allowed {
			replyError(w, http.StatusNotFound, "Chat not found")
			return
		}
		resp["human_authority"] = current
	}
	writeJSON(w, http.StatusOK, resp)
}

// sidecarOpenAICompatProvider is the llmroute descriptor ID under which a
// credential-supplied OpenAI-compatible endpoint is held in the sidecar's
// CredStore. Pinned by TestSidecarOpenAICompatProvider_IsTheEndpointDescriptor,
// which asserts it resolves to a spec whose upstream comes from the credential
// — so a rename in llmroute fails here rather than silently delivering a
// credential under a provider that routes nowhere.
const sidecarOpenAICompatProvider = "OPENAI_COMPAT"

// appendProxiedEndpointCredential delivers the resolved local-model endpoint to
// the sidecar's CredStore as an OPENAI_COMPAT credential, returning the extended
// list and whether anything was added.
//
// It fires only when the endpoint carries a bearer token. A bare Ollama box has
// no secret to isolate, and OPENAI_COMPAT is RequireCredential — routing an
// unauthenticated endpoint would put a 503 in front of a path that works today.
//
// A HEADERS-ONLY endpoint (custom headers, no token) IS delivered. It used not
// to be: llmroute.ApplyAuth returned early on an empty token, dropping the
// custom headers with it, so the sidecar would have forwarded a request the
// endpoint then rejected. The headers stayed in the agent's OpenCode config
// instead — where they work, and where the agent process can read them. That is
// precisely the exposure this delivery exists to close, so ApplyAuth now writes
// custom headers independently of the token and the gate below asks for auth
// material of EITHER kind.
//
// EnvVarName is deliberately EMPTY. Every path that can put a credential into
// the agent's environment or its /secrets files — the provider-key override
// loop, the MCP env refs, CLI_TOKEN, the Keeper-disabled fallback,
// buildCredFileScript — first requires a non-empty env-var name, while
// credTypeToProvider's env-var switch declines an empty name and falls through
// to the provider column. So this entry reaches the CredStore and nothing else,
// which is the whole point: the key must never enter the container.
//
// At most one OPENAI_COMPAT entry is delivered. The CredStore is crew-wide and
// Select round-robins within a priority tier, so a second endpoint would be
// served to requests meant for the first. A real assigned OPENAI_COMPAT
// credential wins over the resolved endpoint — it is the more specific grant —
// and the collision is logged rather than resolved silently.
// endpointHostForLog reduces a credential's base URL to the one part of it that
// is safe to write to a log: host and port, with no scheme, path, query or
// userinfo.
//
// An endpoint URL is not a secret, but it is not reliably free of one either.
// The stored-value gate rejects user:pass@host and nothing else, so a key can
// still ride in the query string — and a log line is read by people and systems
// that were never granted the credential. Returning the host alone keeps every
// diagnostic these lines exist to give (which endpoint, and is it the one you
// expected) and carries none of the rest.
//
// A URL that will not parse yields a fixed placeholder rather than the original
// string: the fallback must not be "log it raw", which is how redaction helpers
// usually leak.
func endpointHostForLog(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "<unparseable>"
	}
	return u.Host
}

func (h *InternalHandler) appendProxiedEndpointCredential(creds []mcpCredEntry, ep localModelEndpoint) ([]mcpCredEntry, bool) {
	if ep.BaseURL == "" || (ep.APIKey == "" && len(ep.Headers) == 0) {
		return creds, false
	}
	for _, c := range creds {
		if !providerNeedsEndpointValue(c.Provider) {
			continue
		}
		if c.BaseURL != ep.BaseURL {
			// HOSTS, not URLs. The host is the whole diagnostic — "these two
			// disagree, and this is the one being dropped" — while the rest of
			// the URL can carry a secret: validateEndpointURL rejects
			// user:pass@host but says nothing about the query string, so
			// https://gw.example/v1?api-key=SECRET stores cleanly and would be
			// written here verbatim, to a log with a different audience and a
			// different retention than the vault. Caught by CodeQL
			// (go/clear-text-logging) on the PR that added this line.
			h.logger.Warn("more than one OpenAI-compatible endpoint resolved for this agent; the assigned credential wins and the resolved endpoint is not delivered to the sidecar",
				"assigned_credential_id", c.ID, "assigned_host", endpointHostForLog(c.BaseURL),
				"resolved_host", endpointHostForLog(ep.BaseURL))
		}
		return creds, false
	}
	// Replace the selected source's raw snapshot. Keeping both entries under
	// one real ID would collide in revocation/grace bookkeeping, and a legal
	// source slot such as OPENAI_API_KEY could expose its JSON in agent env.
	projected := make([]mcpCredEntry, 0, len(creds)+1)
	for _, c := range creds {
		if c.ID == ep.CredentialID && c.Type == CredTypeEndpointURL {
			continue
		}
		projected = append(projected, c)
	}
	return append(projected, mcpCredEntry{
		// This is a proxy-only projection of the real Vault row, not another
		// credential. Admission, audit and cost all use this source identity.
		ID:             ep.CredentialID,
		SourceRevision: ep.SourceRevision,
		EnvVar:         "",
		Value:          ep.APIKey,
		Type:           string(CredTypeAPIKey),
		Provider:       sidecarOpenAICompatProvider,
		BaseURL:        ep.BaseURL,
		Headers:        ep.Headers,
		// #2052: the derived entry is only as crew-wide as the credential it
		// came from. A per-agent ENDPOINT_URL override carries that member's
		// grantees; the workspace default carries none and stays crew-wide.
		AgentIDs:       ep.AgentIDs,
		AgentGrants:    ep.AgentGrants,
		LeaseExpiresAt: ep.LeaseExpiresAt,
	}), true
}

// -----------------------------------------------------------------------------
// Data loaders — agent + system prompt.
// -----------------------------------------------------------------------------

// loadAgentData fetches the core agent and crew data from the database.
//
// Tenant scoping: an OPTIONAL ?workspace_id= query param constrains the
// lookup to that workspace (mirrors the GetWebhookSecret optional-scope
// shape). When present and the agent belongs to a different workspace the
// row doesn't match and the caller sees the same sql.ErrNoRows → 404 as a
// genuinely-missing agent (we don't leak cross-tenant existence). A missing
// param keeps the legacy id-only behavior so existing internal callers
// (chat resolve, webhook resolve) are unaffected. Callers that ALREADY
// workspace-validated the id (the pipeline runner) send it so the scope
// engages defence-in-depth.
func (h *InternalHandler) loadAgentData(r *http.Request, agentID string) (*agentConfigData, error) {
	d := &agentConfigData{agentID: agentID}
	query := `
		SELECT a.slug, a.name, a.status, a.role_title, a.agent_role, a.cli_adapter, a.system_prompt_legacy,
			a.tool_profile, a.timeout_seconds, a.memory_enabled, a.memory_revision, a.ask_forms,
			c2.id, c2.slug, c2.name, a.workspace_id, a.llm_model, a.llm_provider,
			c2.network_mode, COALESCE(c2.network_runtime_domains,c2.allowed_domains), COALESCE(c2.allow_private_endpoints, 0),
			c2.container_memory_mb, c2.container_cpus, c2.container_ttl_hours,
			c2.runtime_image, c2.cached_image, c2.cached_requirements,
			c2.devcontainer_config, c2.mise_config, c2.services_json,
			c2.mcp_config_json, a.mcp_config_json, COALESCE(w.allow_privileged_credentials, 0)
		FROM agents a
		LEFT JOIN crews c2 ON c2.id = a.crew_id
		LEFT JOIN workspaces w ON w.id = a.workspace_id
		WHERE a.id = ?`
	args := []any{agentID}
	wsID := InternalTokenWorkspaceFromContext(r.Context())
	if wsID == "" {
		wsID = r.URL.Query().Get("workspace_id")
	}
	if wsID != "" {
		query += " AND a.workspace_id = ?"
		args = append(args, wsID)
	}
	if crew := InternalTokenCrewFromContext(r.Context()); crew != "" {
		query += " AND a.crew_id = ? AND a.deleted_at IS NULL"
		args = append(args, crew)
	}
	err := h.db.QueryRowContext(r.Context(), query, args...).Scan(&d.agentSlug, &d.agentName, &d.agentStatus, &d.roleTitle, &d.agentRole, &d.cliAdapter, &d.systemPrompt,
		&d.toolProfile, &d.timeoutSecs, &d.memoryEnabled, &d.memoryRevision, &d.askForms,
		&d.crewID, &d.crewSlug, &d.crewName, &d.wsID, &d.llmModel, &d.llmProvider,
		&d.crewNetworkMode, &d.crewAllowedDomains, &d.crewAllowPrivateEndpoints,
		&d.crewMemoryMB, &d.crewCPUs, &d.crewTTLHours,
		&d.crewRuntimeImage, &d.crewCachedImage, &d.crewCachedRequirements,
		&d.crewDevcontainerConfig, &d.crewMiseConfig, &d.crewServicesJSON,
		&d.crewMCPConfigJSON, &d.agentMCPConfigJSON, &d.wsAllowPrivilegedCredentials)
	return d, err
}

// effectiveDevcontainerConfig is the config the crew's container actually
// runs with: its own, or database.DefaultCrewDevcontainerConfig when the
// column is NULL/empty. Every reader of crewDevcontainerConfig in this file
// goes through it rather than testing Valid/"" itself, so a defaulted crew is
// treated the same as a crew that explicitly chose the default.
func (d *agentConfigData) effectiveDevcontainerConfig() string {
	return database.EffectiveCrewDevcontainerConfig(d.crewDevcontainerConfig.String, d.crewDevcontainerConfig.Valid)
}

// crewIsPrivileged reports whether data's crew has a cached "privileged"
// devcontainer requirement (#1032) — parsed defensively; a malformed or
// absent cached_requirements blob is treated as non-privileged rather than
// erroring the whole resolve.
func (d *agentConfigData) crewIsPrivileged() bool {
	// Feature-aggregated requirements (cached_requirements) — the historical
	// source of privilege for DinD-style features.
	if d.crewCachedRequirements.Valid && d.crewCachedRequirements.String != "" {
		var reqs devcontainer.AggregatedRequirements
		if err := json.Unmarshal([]byte(d.crewCachedRequirements.String), &reqs); err == nil && reqs.Privileged {
			return true
		}
	}
	// #1380: the operator-declared top-level privileged flag in
	// devcontainer_config is also honoured by the runtime, so the #1032
	// credential-fail-closed gate must see it too — otherwise a UI-privileged
	// crew would run privileged while still being handed vault credentials.
	// Effective rather than raw: database.DefaultCrewDevcontainerConfig sets
	// no "privileged" key today, but this must track whatever a defaulted
	// crew is ACTUALLY running, not the NULL column, if that ever changes.
	if devcontainer.ParseConfigSecurity(d.effectiveDevcontainerConfig()).Privileged {
		return true
	}
	return false
}

// loadAgentSystemPrompt builds the structured system prompt from ethos, language,
// identity, persona, and skills sections.
func (h *InternalHandler) loadAgentSystemPrompt(r *http.Request, data *agentConfigData, creds []mcpCredEntry, agentID string) (string, error) {
	// Build structured system prompt: ethos -> language -> identity -> persona -> skills
	var promptParts []string

	// Resolve agent_role (default to AGENT if unset)
	roleStr := "AGENT"
	if data.agentRole.Valid && data.agentRole.String != "" {
		roleStr = data.agentRole.String
	}

	// [CREWSHIP ETHOS] section -- non-overridable, injected for every agent
	promptParts = append(promptParts, buildEthosBlock(roleStr))

	// Resolve the reply preference without changing the saved workspace setting.
	var preferredLanguage sql.NullString
	if err := h.db.QueryRowContext(r.Context(),
		"SELECT preferred_language FROM workspaces WHERE id = ?", data.wsID).Scan(&preferredLanguage); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		h.logger.Warn("preferred language lookup failed", "error", err)
	}
	data.preferredLanguage = preferredLanguage.String
	promptParts = append(promptParts, "[LANGUAGE PREFERENCE]\n"+orchestrator.ReplyLanguageInstruction(data.preferredLanguage)+"\n[END LANGUAGE PREFERENCE]")

	// [AGENT IDENTITY] section
	identityLines := []string{"[AGENT IDENTITY]"}
	identityLines = append(identityLines, fmt.Sprintf("Name: %s", data.agentName))
	if data.roleTitle.Valid && data.roleTitle.String != "" {
		identityLines = append(identityLines, fmt.Sprintf("Role: %s", data.roleTitle.String))
	}
	if data.crewName.Valid && data.crewName.String != "" {
		identityLines = append(identityLines, fmt.Sprintf("Crew: %s", data.crewName.String))
	}
	promptParts = append(promptParts, strings.Join(identityLines, "\n"))

	// User-defined system prompt — labelled distinctly from the
	// orchestrator's [PERSONA] block (memory_persona.buildPersonaBlock)
	// so the two don't both appear as `[PERSONA]` in the assembled
	// system prompt. Pre-fix the operator's agents.system_prompt and
	// the layered persona from .memory/PERSONA.md both used the
	// `[PERSONA]` header, producing two duplicate-looking blocks per
	// turn and wasting tokens. (Issue #542.)
	if data.systemPrompt.Valid && data.systemPrompt.String != "" {
		promptParts = append(promptParts, "[CUSTOM SYSTEM PROMPT]\n"+data.systemPrompt.String)
	}

	// [SKILLS AVAILABLE] section
	skillBlock, err := h.resolveSkillsBlock(r, creds, agentID)
	if err != nil {
		return "", err
	}
	if skillBlock != "" {
		promptParts = append(promptParts, skillBlock)
	}

	// [AVAILABLE ROUTINES] section — appended after skills so the
	// LLM treats routines as the larger-grained primitive it should
	// reach for FIRST, with skills as the lower-level library it falls
	// back to when no routine fits. Failure here is non-fatal:
	// routines are an optional layer, an error rendering the block
	// must not block agent startup. (Internal identifier remains
	// "pipeline" — table, package, route paths — but user-facing
	// label is "Routine"; see PIPELINES.md §17.1.)
	if data.wsID != "" {
		store := pipeline.NewStore(h.db)
		crewNames := h.lookupCrewNamesForWorkspace(r, data.wsID)
		pipeBlock, err := pipeline.BuildSystemPromptBlock(r.Context(), store, data.wsID, crewNames)
		if err != nil {
			h.logger.Warn("pipeline system prompt build failed", "error", err, "workspace_id", data.wsID)
		} else if pipeBlock != "" {
			promptParts = append(promptParts, pipeBlock)
		}
	}

	return strings.Join(promptParts, "\n\n"), nil
}

// lookupCrewNamesForWorkspace returns a map of crew_id → crew_name for
// every non-deleted crew in the workspace. Used to render readable
// "authored by Crew X" labels in the [AVAILABLE ROUTINES] block.
// Failure returns an empty map — the block falls back to raw IDs.
func (h *InternalHandler) lookupCrewNamesForWorkspace(r *http.Request, workspaceID string) map[string]string {
	out := make(map[string]string)
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT id, name FROM crews WHERE workspace_id = ? AND deleted_at IS NULL`,
		workspaceID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err == nil {
			out[id] = name
		}
	}
	if err := rows.Err(); err != nil {
		// Partial map — log so a context-cancellation or driver
		// error doesn't silently downgrade [AVAILABLE ROUTINES]
		// "authored by Marketing" rows to "authored by crew_xyz".
		h.logger.Warn("lookupCrewNamesForWorkspace: rows iteration", "workspace_id", workspaceID, "error", err)
	}
	return out
}

// -----------------------------------------------------------------------------
// Credentials — assigned creds + OAuth access tokens.
// -----------------------------------------------------------------------------

// resolveAgentCredentials fetches and decrypts credentials assigned to the agent.
//
// "Assigned" is loadDeliveredCredentials' definition, not this function's:
// explicit agent_credentials grants UNION credentials linked to the agent's own
// crew via credential_crews. Reading agent_credentials alone here is what made a
// crew assignment a UI-only fact (PRD-CREDENTIALS-V2 §1.2) — the crew's agents
// booted without the credential.
//
// Only credentials with status='ACTIVE' are returned. PENDING rows
// (manifest slots awaiting a value, OAuth flows mid-handshake,
// rotation in progress) carry sentinel encrypted bodies — letting
// them through would inject "pending_manifest" / "pending_oauth"
// as a real env var value at the agent boundary, leaking the
// placeholder to the LLM and silently letting auth-required calls
// proceed with garbage tokens. Filtering at the SQL boundary is
// the load-bearing guard; the defensive sentinel check inside the
// decrypt loop catches a future code path that bypasses this query.
//
// #1373: the grant may be a short-lived LEASE (agent_credentials.expires_at).
// This is the BOOT delivery path — its output becomes the container's env vars,
// its /secrets files and the sidecar credstore — so a lapsed lease slipping
// through here is held for the container's entire life, which is precisely the
// standing-credential problem the lease exists to remove. Gate it with the same
// predicate /keeper/execute enforces (credentialLeaseGateSQL); NULL expires_at is
// a standing grant and is unaffected.
func (h *InternalHandler) resolveAgentCredentials(r *http.Request, agentID string) ([]mcpCredEntry, error) {
	creds, _, err := h.resolveAgentCredentialsGated(r, agentID, h.newRunDeliveryGate(agentID))
	return creds, err
}

// resolveAgentCredentialsGated is resolveAgentCredentials under the caller's
// delivery gate, so one run resolution collects every refusal in one place.
func (h *InternalHandler) resolveAgentCredentialsGated(r *http.Request, agentID string, gate *credDeliveryGate) ([]mcpCredEntry, []expiredProviderLogin, error) {
	delivered, slotNotices, expired, err := loadDeliveredCredentialsForRun(r.Context(), h.db, agentID, h.loginRefresher)
	if err != nil {
		h.logger.Error("resolve agent credentials", "error", err)
		return nil, nil, err
	}
	for _, e := range expired {
		// A waiting message is resolved again on every sweep; say it once
		// per login and quarter hour, not every 30 seconds.
		level := slog.LevelDebug
		if expiredLoginLogDue(e.CredentialID, time.Now()) {
			level = slog.LevelWarn
		}
		h.logger.Log(r.Context(), level, "provider login left out of the run: its access token expired and could not be renewed",
			"agent_id", agentID, "credential_id", e.CredentialID, "provider", e.Provider, "needs_relogin", e.NeedsRelogin)
	}

	logDeliveredCredentialNotices(h.logger, agentID, delivered, slotNotices)
	creds := resolvedDeliveredCredentialEntries(r.Context(), h.logger, agentID, delivered, gate)
	if err := gate.err(); err != nil {
		return nil, nil, err
	}
	return creds, expired, nil
}

// expiredLoginLogged remembers when each expired login was last logged at Warn.
var expiredLoginLogged sync.Map

const expiredLoginLogEvery = 15 * time.Minute

// expiredLoginLogDue reports whether an expired login is due a Warn line.
func expiredLoginLogDue(credID string, now time.Time) bool {
	if last, ok := expiredLoginLogged.Load(credID); ok && now.Sub(last.(time.Time)) < expiredLoginLogEvery {
		return false
	}
	expiredLoginLogged.Store(credID, now)
	return true
}

// newRunDeliveryGate is the delivery gate for one agent run resolution.
func (h *InternalHandler) newRunDeliveryGate(agentID string) *credDeliveryGate {
	g := newCredDeliveryGate(h.db, h.logger, h.credDeliveryV2.Load(), agentID, "agent_run")
	g.dedup = h.deliveryAuditDedup
	// Best effort: without the shape an LLM key is judged by the credential
	// alone, and the orchestrator still decides it for the agent env before
	// writing it there (llm_key_agent_env.go).
	if run, err := loadAgentRunShape(context.Background(), h.db, agentID); err != nil {
		h.logger.Warn("delivery gate: load agent adapter and model", "agent_id", agentID, "error", err)
	} else {
		g.run = run
	}
	return g
}

// The runtime and transactional proxy admission must apply the same decoding,
// sentinel and endpoint-shape rules to the already-authorized snapshot.
//
// gate decides every row BEFORE anything is decrypted (credential_delivery_gate.go).
// When any row is refused in a way that fails the run, nothing is decrypted at
// all and the caller reads the refusal from gate.err(). A nil gate is the
// server-side use (proxy admission): the values never leave crewshipd.
func resolvedDeliveredCredentialEntries(ctx context.Context, logger *slog.Logger, agentID string, delivered []deliveredCredential, gate *credDeliveryGate) []mcpCredEntry {
	if gate == nil {
		gate = newCredDeliveryGate(nil, logger, false, agentID, "server")
		gate.consumerOverride = creddelivery.ConsumerServer
	}
	// Pass 1: decide every row before decrypting any.
	allowed := make([]bool, len(delivered))
	consumers := make([]creddelivery.Consumer, len(delivered))
	for i, d := range delivered {
		consumers[i] = gate.consumerFor(d)
		if d.HandleOnly {
			// The handle travels; the value is never decrypted (#2376).
			gate.allowDelivery(ctx, d.deliveryMeta(), creddelivery.PartValue, consumers[i])
			continue
		}
		allowed[i] = gate.allowDelivery(ctx, d.deliveryMeta(), creddelivery.PartValue, consumers[i])
	}
	if gate.err() != nil {
		return nil
	}
	creds := []mcpCredEntry{}
	for i, d := range delivered {
		if !d.HandleOnly && !allowed[i] {
			continue
		}
		d = gate.gateDeliveredFields(ctx, d, consumers[i])
		ce := mcpCredEntry{
			ID:             d.ID,
			EnvVar:         d.EnvVar,
			Priority:       d.Priority,
			Type:           d.Type,
			OAuthPrimary:   d.Type == CredTypeOAuth2,
			Provider:       d.Provider,
			Username:       d.Username,
			LeaseExpiresAt: d.LeaseExpiresAt,
			AgentIDs:       d.GrantedAgentIDs,
			AgentGrants:    d.AgentGrants,
			HandleOnly:     d.HandleOnly,

			Sensitivity:            d.Sensitivity,
			AgentDeliveryException: d.AgentDelivery == credAgentDeliveryException,
		}
		// Handle-only (#2376): the entry travels so the [KEEPER] block can
		// name it; the value is never decrypted here, Keeper on or off.
		if d.HandleOnly {
			logHandleOnlyWithheld(logger, agentID, d.EnvVar)
			creds = append(creds, ce)
			continue
		}
		dec, err := decryptCredential(d.EncryptedValue)
		if err != nil {
			logger.Error("decrypt credential for resolve", "id", ce.ID, "error", err)
			continue
		}
		// Defence in depth: even with the SQL filter above, a future
		// code path that decrypts a row we missed shouldn't leak a
		// placeholder. The two known sentinels are written when
		// status flips to PENDING in credentials_mutate.go.
		if isPendingSentinel(dec) {
			continue
		}
		// The value's shape, now that it is open, may say more than the
		// row's marker did (security review 3, finding 2).
		if !gate.allowOpenedValue(ctx, d, consumers[i], dec) {
			continue
		}
		ce.Value = dec
		if d.Type == CredTypeEndpointURL {
			ce.SourceRevision = endpointSourceRevision(d.EncryptedValue)
		}

		// A provider whose upstream lives in the credential (OPENAI_COMPAT)
		// stores {baseURL,apiKey,headers} as one object. Split it here, at the
		// only tier that knows the storage shape: Value must end up carrying
		// the bare token, because Value is what the sidecar injects into the
		// Authorization header. Shipping the JSON blob as the token would send
		// the base URL and every custom header upstream as a bearer secret.
		if providerNeedsEndpointValue(d.Provider) {
			token, baseURL, headers, err := providerEndpointFromValue(d.Provider, dec)
			if err != nil {
				// Re-validated at delivery as defence in depth: a value that
				// somehow got stored malformed is refused here rather than
				// delivered blank, which would boot an agent pointing at
				// nothing and fail at the first call.
				logger.Error("endpoint credential rejected at delivery",
					"id", ce.ID, "provider", d.Provider, "error", err)
				continue
			}
			ce.Value, ce.BaseURL, ce.Headers = token, baseURL, headers
		}

		// The previous value while a rotation's grace window is open (#1882),
		// opened with the same helper. Strictly optional: an unusable grace
		// value delivers nothing and never costs the credential itself.
		if grace := deliveredGraceToken(d, ce.BaseURL, decryptCredential); grace != "" {
			ce.GraceToken, ce.GraceExpiresAt, ce.GraceRotationID = grace, d.GraceExpiresAt, d.GraceRotationID
		}

		// The credential's parts, through the SAME opener its value just went
		// through. A failure drops the whole credential rather than one part:
		// half an AWS credential fails at the point of use with an error about
		// the wrong thing, which costs more to diagnose than its absence.
		fields, err := decryptDeliveredFields(d, decryptCredential)
		if err != nil {
			logger.Error("decrypt credential field for resolve", "id", ce.ID, "error", err)
			continue
		}
		for _, f := range fields {
			ce.Fields = append(ce.Fields, mcpCredFieldEntry{
				Key: f.Key, EnvVar: f.EnvVar, Value: f.Value, IsSecret: f.IsSecret,
			})
		}
		creds = append(creds, ce)
	}
	if gate.err() != nil {
		return nil
	}
	return creds
}

// dropHostBoundCreds removes every entry whose credential is host-bound and not
// deliverable to agentID's crew (#5045). It uses the shared credhostgate rule;
// an entry without an ID or any lookup failure is dropped (fail closed) only
// when it names a credential, so unbound credentials are unaffected.
func dropHostBoundCreds(ctx context.Context, db sqlQuerier, logger *slog.Logger, agentID string, creds []mcpCredEntry) []mcpCredEntry {
	if len(creds) == 0 {
		return creds
	}
	seen := map[string]bool{}
	var ids []string
	for _, c := range creds {
		if c.ID != "" && !seen[c.ID] {
			seen[c.ID] = true
			ids = append(ids, c.ID)
		}
	}
	ok := credhostgate.DeliverableMany(ctx, db, agentID, ids)
	kept := make([]mcpCredEntry, 0, len(creds))
	for _, c := range creds {
		if c.ID != "" && !ok[c.ID] {
			logger.Warn("host-bound credential withheld from agent config", "agent_id", agentID, "credential_id", c.ID)
			continue
		}
		kept = append(kept, c)
	}
	return kept
}

// autoResolveMCPCredentialsGated is autoResolveMCPCredentials followed by the
// host-bound check, so a ${VAR} reference cannot pull a host-bound credential
// around the delivery gate.
//
// A reference resolves only to a credential in the agent's delivered set
// (loadDeliveredCredentials: explicit grants, bindings, crew links, leases,
// ACTIVE, host-bound), and each part passes gate before decryption.
func (h *InternalHandler) autoResolveMCPCredentialsGated(ctx context.Context, agentID, wsID string, creds []mcpCredEntry, gate *credDeliveryGate, configs ...string) []mcpCredEntry {
	consumers := collectMCPEnvVarRefConsumers(configs...)
	if len(collectMCPEnvVarRefs(configs...)) == 0 && len(consumers) == 0 {
		return creds
	}
	granted := map[string]bool{}
	delivered, _, err := loadDeliveredCredentials(ctx, h.db, agentID)
	if err != nil {
		h.logger.Warn("auto-resolve MCP credentials: load the agent's delivered set", "agent_id", agentID, "error", err)
		return creds
	}
	for _, d := range delivered {
		granted[d.ID] = true
	}
	if gate == nil {
		gate = h.newRunDeliveryGate(agentID)
	}
	creds = autoResolveMCPCredentials(ctx, h.db, h.logger, mcpRefScope{workspaceID: wsID, granted: granted, gate: gate, consumers: consumers}, creds, configs...)
	return dropHostBoundCreds(ctx, h.db, h.logger, agentID, creds)
}

// resolveOAuthAccessTokens ensures OAUTH2 credentials include their access tokens
// so the orchestrator can write tokens.json.
func (h *InternalHandler) resolveOAuthAccessTokens(r *http.Request, agentID string, creds []mcpCredEntry) []mcpCredEntry {
	return h.resolveOAuthAccessTokensGated(r, agentID, creds, h.newRunDeliveryGate(agentID))
}

// resolveOAuthAccessTokensGated is resolveOAuthAccessTokens under the run's
// delivery gate: the access token lands in the run's MCP tokens.json, a file
// the agent can read (matrix row A3).
func (h *InternalHandler) resolveOAuthAccessTokensGated(r *http.Request, agentID string, creds []mcpCredEntry, gate *credDeliveryGate) []mcpCredEntry {
	// #5045: never mint an access-token entry for a host-bound credential the
	// agent's crew boundary does not satisfy.
	creds = dropHostBoundCreds(r.Context(), h.db, h.logger, agentID, creds)
	// credID -> the delivering grant's lease deadline, so the synthesized access
	// token entry inherits the same #1373 lease as the client_id/client_secret
	// entries it was derived from. Without this the derived entry would look like
	// a standing grant even when its parent is leased.
	//
	// When several entries share a credential id, keep the MOST RESTRICTIVE
	// (earliest non-empty) deadline rather than letting the last one seen win. The
	// UNIQUE(agent_id, credential_id) constraint means resolveAgentCredentials
	// cannot currently produce two rows for one credential — but this map is fed
	// from a []mcpCredEntry that other builders also contribute to, and a
	// synthesized token silently outliving the tightest grant it was derived from
	// is the kind of bug that only shows up as an unexplained late injection.
	// RFC3339 UTC strings sort lexicographically in chronological order, so a
	// plain string compare is the right ordering here.
	resolvedOAuthIDs := make(map[string]string)
	for _, c := range creds {
		if c.Type != "OAUTH2" {
			continue
		}
		existing, seen := resolvedOAuthIDs[c.ID]
		if !seen || (c.LeaseExpiresAt != "" && (existing == "" || c.LeaseExpiresAt < existing)) {
			resolvedOAuthIDs[c.ID] = c.LeaseExpiresAt
		}
	}
	for credID, leaseExpiresAt := range resolvedOAuthIDs {
		// Check if access token is already in creds
		hasAccessToken := false
		for _, c := range creds {
			if c.ID == credID && (c.OAuthPrimary || (!strings.HasSuffix(c.EnvVar, "_CLIENT_ID") && !strings.HasSuffix(c.EnvVar, "_CLIENT_SECRET"))) {
				hasAccessToken = true
				break
			}
		}
		if hasAccessToken {
			continue
		}
		// Fetch and decrypt the access token. PENDING rows would
		// carry the "pending_oauth" sentinel; status='ACTIVE'
		// filter + the in-code sentinel check below keep them out
		// of the resolver's output the same way
		// resolveAgentCredentials does.
		var encVal string
		meta, err := scanCredDeliveryMeta(h.db.QueryRowContext(r.Context(),
			"SELECT "+credDeliveryMetaColumns+", c.encrypted_value FROM credentials c WHERE c.id = ? AND c.deleted_at IS NULL AND c.status = 'ACTIVE'", credID), &encVal)
		if err == nil && gate.allowDelivery(r.Context(), meta, creddelivery.PartValue, creddelivery.ConsumerAgentFile) {
			if dec, err := decryptCredential(encVal); err == nil && dec != "" && !isPendingSentinel(dec) {
				// No AgentIDs, deliberately: this entry is crew-wide (#2052).
				// resolveAgentCredentials is NOT the only producer of
				// mcpCredEntry — this one and the MCP ${VAR} resolver in
				// internal_mcp.go both build entries without ownership, and an
				// entry with none is served to every member of the crew. Safe
				// for an OAUTH2 access token, which credTypeToProvider drops
				// before the CredStore ever sees it (AI_CLI_TOKEN / OAuth go in
				// as env vars instead). A future producer whose entry DOES reach
				// the store has to carry the grantee set, or it re-opens the
				// crossover for exactly its own credentials.
				creds = append(creds, meta.annotate(mcpCredEntry{
					ID:             credID,
					EnvVar:         "_OAUTH_ACCESS_TOKEN:" + credID,
					Value:          dec,
					Type:           "OAUTH2",
					LeaseExpiresAt: leaseExpiresAt,
				}))
			}
		}
	}
	return creds
}

// -----------------------------------------------------------------------------
// Crew members & runtime policy — peer agents, network mode, container limits.
// -----------------------------------------------------------------------------

// resolveCrewMembers fetches peer agents within the same crew and enriches
// LEAD agents with MCP integration info.
func (h *InternalHandler) resolveCrewMembers(r *http.Request, data *agentConfigData, agentID string) ([]crewMemberEntry, error) {
	crewMembers := []crewMemberEntry{}
	if !data.crewID.Valid {
		return crewMembers, nil
	}

	memberRows, err := h.db.QueryContext(r.Context(), `
		SELECT a.id, a.name, a.slug, COALESCE(a.role_title, ''), COALESCE(a.description, ''), a.status,
		       COALESCE((SELECT c.id FROM chats c WHERE c.agent_id = a.id AND c.status = 'ACTIVE' ORDER BY c.created_at DESC LIMIT 1), ''), a.memory_enabled
		FROM agents a
		WHERE a.crew_id = ? AND a.deleted_at IS NULL AND a.id != ?
		ORDER BY a.name
	`, data.crewID.String, agentID)
	if err != nil {
		return crewMembers, err
	}
	defer memberRows.Close()
	for memberRows.Next() {
		var m crewMemberEntry
		if err := memberRows.Scan(&m.ID, &m.Name, &m.Slug, &m.RoleTitle, &m.Description, &m.Status, &m.ChatID, &m.MemoryEnabled); err != nil {
			h.logger.Error("scan crew member", "error", err)
			continue
		}
		crewMembers = append(crewMembers, m)
	}
	if err := memberRows.Err(); err != nil {
		h.logger.Error("rows iteration (crew members)", "error", err)
	}

	// Enrich crew members with MCP integration info (single batch query)
	roleStr := "AGENT"
	if data.agentRole.Valid && data.agentRole.String != "" {
		roleStr = data.agentRole.String
	}
	if roleStr == "LEAD" && len(crewMembers) > 0 {
		memberIdx := make(map[string]int, len(crewMembers))
		placeholders := make([]string, len(crewMembers))
		args := make([]interface{}, len(crewMembers))
		for i, m := range crewMembers {
			memberIdx[m.ID] = i
			placeholders[i] = "?"
			args[i] = m.ID
		}
		if igRows, err := h.db.QueryContext(r.Context(), `
			SELECT b.agent_id,
				COALESCE(CASE b.mcp_server_scope
					WHEN 'workspace' THEN ws.display_name
					WHEN 'crew' THEN cs.display_name END, ''),
				COALESCE(CASE b.mcp_server_scope
					WHEN 'workspace' THEN ws.name
					WHEN 'crew' THEN cs.name END, '')
			FROM agent_mcp_bindings b
			LEFT JOIN workspace_mcp_servers ws ON b.mcp_server_id = ws.id AND b.mcp_server_scope = 'workspace' AND ws.deleted_at IS NULL
			LEFT JOIN crew_mcp_servers cs ON b.mcp_server_id = cs.id AND b.mcp_server_scope = 'crew' AND cs.deleted_at IS NULL
			WHERE b.agent_id IN (`+strings.Join(placeholders, ",")+`) AND b.enabled = 1`,
			args...); err == nil {
			for igRows.Next() {
				var aid, displayName, serverName string
				if igRows.Scan(&aid, &displayName, &serverName) == nil && serverName != "" {
					if idx, ok := memberIdx[aid]; ok {
						crewMembers[idx].Integrations = append(crewMembers[idx].Integrations,
							memberIntegrationEntry{Name: displayName, ServerName: serverName})
					}
				}
			}
			igRows.Close()
		}
	}

	return crewMembers, nil
}

// resolveNetworkPolicy determines the network mode and allowed domains for the agent's crew.
func (h *InternalHandler) resolveNetworkPolicy(data *agentConfigData) (string, []string) {
	crewIDStr := ""
	if data.crewID.Valid {
		crewIDStr = data.crewID.String
	}

	networkMode := "free"
	if data.crewNetworkMode.Valid && data.crewNetworkMode.String != "" {
		mode := data.crewNetworkMode.String
		if mode == "free" || mode == "restricted" {
			networkMode = mode
		} else {
			// Unknown mode in DB -- fail closed to prevent silent egress
			h.logger.Error("unknown network_mode in DB, defaulting to restricted", "mode", mode, "crew_id", crewIDStr)
			networkMode = "restricted"
		}
	}
	allowedDomains := []string{}
	if data.crewAllowedDomains.Valid && data.crewAllowedDomains.String != "" {
		if err := json.Unmarshal([]byte(data.crewAllowedDomains.String), &allowedDomains); err != nil {
			h.logger.Error("malformed allowed_domains JSON in DB, defaulting to empty", "error", err, "crew_id", crewIDStr)
			allowedDomains = []string{}
		}
	}
	return networkMode, allowedDomains
}

// resolveContainerResources extracts container resource limits from crew data.
func (h *InternalHandler) resolveContainerResources(data *agentConfigData) (int, float64, int) {
	// The NULL case and the stored-sentinel case are the same answer, and
	// used to be two: a NULL column fell back to 4096 here while a stored 0
	// (which sql.NullInt64 reports as Valid) passed straight through to the
	// docker provider's own `<= 0` fallback of 8192 — twice what this line
	// promises four characters earlier (#1643). resolveCrewContainer* owns
	// the number now, so the default is written down once.
	memoryMB := defaultCrewContainerMemoryMB
	if data.crewMemoryMB.Valid {
		memoryMB = resolveCrewContainerMemoryMB(int(data.crewMemoryMB.Int64))
	}
	cpus := defaultCrewContainerCPUs
	if data.crewCPUs.Valid {
		cpus = resolveCrewContainerCPUs(data.crewCPUs.Float64)
	}
	// #1662: this yielded 0 for a NULL column, and the reaper reads 0 as
	// "never stop" — the line that made the missing column default visible on
	// every single run.
	var storedTTL *int
	if data.crewTTLHours.Valid {
		v := int(data.crewTTLHours.Int64)
		storedTTL = &v
	}
	ttlHours := resolveCrewContainerTTLHours(storedTTL)
	return memoryMB, cpus, ttlHours
}

// -----------------------------------------------------------------------------
// Skills — system-prompt block + installed-skill materialisation.
// -----------------------------------------------------------------------------

// firstSkillSlug is the playbook that keeps its full text when not all fit: it
// routes a request to the document, artifact and routine tools and names the
// other playbooks.
const firstSkillSlug = "crewship-craft"

// maxSkillsContextChars bounds the skill text every message pays for.
const maxSkillsContextChars = 20000

// skillPrompt is one assigned skill in the two forms the prompt can hold.
type skillPrompt struct {
	slug, name  string
	full, short string
}

// newSkillPrompt renders a skill. The short form says what the skill is for
// and where its full text lies: every CLI adapter writes the assigned skills
// into the run's working directory (orchestrator writeAgentSkills).
func newSkillPrompt(slug, name, category, credentials, description, content string) skillPrompt {
	open := fmt.Sprintf("<skill name=%q category=%q>\n", name, category) + credentials
	about := strings.Join(strings.Fields(description), " ")
	if r := []rune(about); len(r) > 400 {
		about = string(r[:400]) + "…"
	}
	if about != "" {
		about += "\n"
	}
	return skillPrompt{slug: slug, name: name,
		full:  open + content + "\n</skill>",
		short: open + about + "Only a summary. When the request matches, first read the full playbook: " + skillFilePath(slug) + " in your working directory.\n</skill>",
	}
}

func skillFilePath(slug string) string { return ".agents/skills/" + slug + "/SKILL.md" }

// fitSkills picks the form of each skill so that together they stay within
// budget: the full text while it fits next to a summary of every skill still
// to come, otherwise the summary. No skill is cut in the middle unless not
// even the first one fits.
func (h *InternalHandler) fitSkills(skills []skillPrompt, budget int) []string {
	const separator = len("\n\n")
	reserved := 0
	for _, s := range skills {
		reserved += len(s.short) + separator
	}
	var parts []string
	used := 0
	for _, s := range skills {
		reserved -= len(s.short) + separator
		part := s.full
		if used+len(part)+separator+reserved > budget {
			part = s.short
			suffix := "\n...(truncated)\nThe full playbook: " + skillFilePath(s.slug) + " in your working directory.\n</skill>"
			if room := budget - used - separator - reserved - len(suffix); len(parts) == 0 && room > len(s.short) {
				part = strings.ToValidUTF8(s.full[:min(room, len(s.full))], "") + suffix
				h.logger.Warn("skill truncated due to context budget", "skill", s.name, "budget", maxSkillsContextChars)
			} else if used+len(part)+separator > budget {
				h.logger.Warn("skill omitted due to context budget", "skill", s.name, "budget", maxSkillsContextChars)
				continue
			} else {
				h.logger.Debug("skill summarised due to context budget", "skill", s.name, "budget", maxSkillsContextChars)
			}
		}
		parts = append(parts, part)
		used += len(part) + separator
	}
	return parts
}

// resolveSkillsBlock builds the [SKILLS AVAILABLE] system prompt section.
func (h *InternalHandler) resolveSkillsBlock(r *http.Request, creds []mcpCredEntry, agentID string) (string, error) {
	const skillHeader = "[SKILLS AVAILABLE]\nYou have access to the following skill playbooks. Activate them when the user's\nrequest matches each skill's \"When to Activate\" criteria.\n\n"
	const skillFooter = "\n[END SKILLS AVAILABLE]"

	skillRows, err := h.db.QueryContext(r.Context(), `
		SELECT s.slug, s.display_name, s.category, COALESCE(s.credential_requirements, '[]'), COALESCE(s.description, ''), s.content
		FROM agent_skills as2
		JOIN skills s ON s.id = as2.skill_id
		WHERE as2.agent_id = ? AND as2.enabled = 1 AND s.content IS NOT NULL AND s.content != ''
		ORDER BY s.display_name
	`, agentID)
	if err != nil {
		h.logger.Error("resolve agent skills", "error", err)
		return "", nil // non-fatal
	}
	defer skillRows.Close()

	// Build a set of configured env var names for credential status checks
	configuredEnvVars := make(map[string]bool, len(creds))
	for _, c := range creds {
		configuredEnvVars[c.EnvVar] = true
	}

	var skills []skillPrompt
	for skillRows.Next() {
		var slug, displayName, category, credReqJSON, description, content string
		if err := skillRows.Scan(&slug, &displayName, &category, &credReqJSON, &description, &content); err != nil {
			h.logger.Error("scan skill for resolve", "error", err)
			continue
		}

		// Build credential status lines
		var credentials strings.Builder
		var credReqs []string
		if err := json.Unmarshal([]byte(credReqJSON), &credReqs); err == nil && len(credReqs) > 0 {
			credentials.WriteString("Credentials:\n")
			for _, envVar := range credReqs {
				if configuredEnvVars[envVar] {
					fmt.Fprintf(&credentials, "  - %s: configured ✓\n", envVar)
				} else {
					fmt.Fprintf(&credentials, "  - %s: NOT CONFIGURED (skill may not work)\n", envVar)
				}
			}
			credentials.WriteString("\n")
		}
		skills = append(skills, newSkillPrompt(slug, displayName, category, credentials.String(), description, content))
	}
	if err := skillRows.Err(); err != nil {
		h.logger.Error("rows iteration (resolve skills)", "error", err)
		return "", err
	}
	slices.SortStableFunc(skills, func(a, b skillPrompt) int {
		switch {
		case a.slug == b.slug:
			return 0
		case a.slug == firstSkillSlug:
			return -1
		case b.slug == firstSkillSlug:
			return 1
		}
		return 0
	})
	parts := h.fitSkills(skills, maxSkillsContextChars-len(skillHeader)-len(skillFooter))
	if len(parts) > 0 {
		return skillHeader + strings.Join(parts, "\n\n") + skillFooter, nil
	}
	return "", nil
}

// resolveInstalledSkills returns the agent's installed skills as ready-
// to-write SKILL.md blobs. Skills with empty bodies are skipped (the
// orchestrator writer would skip them anyway, but filtering server-side
// keeps the payload smaller).
func (h *InternalHandler) resolveInstalledSkills(r *http.Request, agentID string) ([]installedSkillResponse, error) {
	rows, err := h.db.QueryContext(r.Context(), `
		SELECT s.slug, COALESCE(s.vendor, ''), s.display_name, COALESCE(s.description, ''), COALESCE(s.version, ''), s.content
		FROM agent_skills as2
		JOIN skills s ON s.id = as2.skill_id
		WHERE as2.agent_id = ? AND as2.enabled = 1 AND s.content IS NOT NULL AND s.content != ''
		ORDER BY s.slug
	`, agentID)
	if err != nil {
		return nil, fmt.Errorf("query agent skills: %w", err)
	}
	defer rows.Close()

	var out []installedSkillResponse
	for rows.Next() {
		var slug, vendor, displayName, description, version, content string
		if err := rows.Scan(&slug, &vendor, &displayName, &description, &version, &content); err != nil {
			return nil, fmt.Errorf("scan agent skill: %w", err)
		}
		out = append(out, installedSkillResponse{
			Slug:    slug,
			Vendor:  vendor,
			Content: reconstructSKILLMD(slug, vendor, displayName, description, content, version),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate agent skills: %w", err)
	}
	return out, nil
}

// reconstructSKILLMD synthesises a SKILL.md file from DB columns. The
// body already contains markdown; we prepend a minimal frontmatter so
// CLIs that parse the file (Claude Code, Cursor, OpenCode) get the
// metadata they expect, including the stored release. Normal bundled/import
// paths store the parsed Markdown body; legacy complete SKILL.md bodies
// keep their existing frontmatter unchanged for compatibility.
func reconstructSKILLMD(slug, vendor, displayName, description, body, version string) string {
	trimmed := strings.TrimLeft(body, " \t\r\n")
	if strings.HasPrefix(trimmed, "---") {
		return body
	}

	var sb strings.Builder
	sb.WriteString("---\n")
	fmt.Fprintf(&sb, "name: %s\n", yamlQuote(slug))
	if version != "" {
		fmt.Fprintf(&sb, "version: %s\n", yamlQuote(version))
	}
	if displayName != "" && displayName != slug {
		fmt.Fprintf(&sb, "display_name: %s\n", yamlQuote(displayName))
	}
	if description != "" {
		// SKILL.md spec caps description at 1024 chars and forbids
		// newlines, so we collapse any stray CR/LF to spaces and trust
		// the upstream cap (no truncation here — the parser already
		// validated the field length on import).
		oneLine := strings.ReplaceAll(strings.ReplaceAll(description, "\r", " "), "\n", " ")
		fmt.Fprintf(&sb, "description: %s\n", yamlQuote(oneLine))
	}
	if vendor != "" {
		fmt.Fprintf(&sb, "vendor: %s\n", yamlQuote(vendor))
	}
	sb.WriteString("---\n\n")
	sb.WriteString(body)
	return sb.String()
}

// yamlQuote serialises a string as a YAML 1.2 double-quoted scalar.
// Always quotes — the un-quoted plain scalar form has too many
// pitfalls (colons, hashes, leading dashes, "true"/"false"/"null"
// alias values) for an automated writer.
func yamlQuote(s string) string {
	// ASCII escapes preserve YAML-sensitive Unicode controls and line breaks
	// without allowing the YAML parser to fold them or reject literal controls.
	return strconv.QuoteToASCII(s)
}

// -----------------------------------------------------------------------------
// MCP servers — workspace → crew → agent cascade with credential binding.
// -----------------------------------------------------------------------------

// resolveAgentMCPServers resolves MCP servers using workspace -> crew -> agent
// cascade. It returns none when they cannot be read.
func (h *InternalHandler) resolveAgentMCPServers(r *http.Request, data *agentConfigData, agentID string) []mcpServerEntry {
	servers, err := h.resolveAgentMCPServersGated(r, data, agentID, h.newRunDeliveryGate(agentID))
	if err != nil {
		h.logger.Error("resolve MCP servers of the agent", "agent_id", agentID, "error", err)
		return nil
	}
	return servers
}

// readMCPServerRows adds the servers of a query to merged, by name.
func (h *InternalHandler) readMCPServerRows(ctx context.Context, merged map[string]*mcpServerRow, query, id string) error {
	rows, err := h.db.QueryContext(ctx, query, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var s mcpServerRow
		if err := rows.Scan(&s.id, &s.name, &s.displayName, &s.transport, &s.endpoint, &s.command, &s.argsJSON, &s.envJSON, &s.icon, &s.defaultAccess); err != nil {
			return err
		}
		merged[s.name] = &s
	}
	return rows.Err()
}

// mcpCredConsumer is where an MCP server's bound credential ends up: the
// environment of a stdio server in the agent container, the sidecar MCP
// gateway when credentials.mcp_gateway_v1 routes HTTP servers through it, or
// otherwise the agent-readable MCP config (.mcp.json headers / ${VAR} env).
func (h *InternalHandler) mcpCredConsumer(transport string) creddelivery.Consumer {
	if transport == "stdio" {
		return creddelivery.ConsumerStdioMCP
	}
	if h.mcpGatewayV1.Load() {
		return creddelivery.ConsumerMCPGateway
	}
	return creddelivery.ConsumerAgentFile
}

// defaultComposioConnector reports whether the workspace's default connector
// replaces its legacy MCP servers, and its user and server. Settings that cannot
// be read are an error: taken as inactive, they would put those servers back.
func (h *InternalHandler) defaultComposioConnector(ctx context.Context, workspaceID string) (active bool, userID, serverID string, err error) {
	if !h.composioDefaultConnector.Load() {
		return false, "", "", nil
	}
	var u, s sql.NullString
	if err := h.db.QueryRowContext(ctx,
		`SELECT default_user_id, default_mcp_server_id FROM composio_settings
		  WHERE workspace_id = ? AND label IS NOT NULL AND encrypted_api_key <> ''`, workspaceID).Scan(&u, &s); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return false, "", "", fmt.Errorf("read default connector settings: %w", err)
		}
		return false, "", "", nil
	}
	userID, serverID = strings.TrimSpace(u.String), strings.TrimSpace(s.String)
	if userID == "" || serverID == "" {
		return false, "", "", nil
	}
	return true, userID, serverID, nil
}

// warnBareCredentialNames logs an MCP server variable whose stored value is
// the plain name of a credential the agent receives. Recipes and kind:
// Integration used to store env_mapping that way. It stays literal text: the
// server cannot tell it from a value someone meant literally, and must not
// hand a secret to a process on a guess. Names only, never a value.
func (h *InternalHandler) warnBareCredentialNames(agentID string, servers []mcpServerEntry, creds []mcpCredEntry) {
	names := make(map[string]bool, len(creds))
	for _, cred := range creds {
		names[cred.EnvVar] = true
	}
	for _, server := range servers {
		for variable, value := range server.Env {
			if names[value] {
				h.logger.Warn("MCP server gets the name of a credential instead of its value; write the variable as ${NAME} to pass the credential",
					"agent_id", agentID, "server", server.Name, "variable", variable, "credential", value)
			}
		}
	}
}

// resolveAgentMCPServersGated is resolveAgentMCPServers under the run's
// delivery gate (matrix rows A4, A5). Servers and bindings that cannot be read
// in full are an error: a missing crew row would leave the wider server of the
// workspace in force, and a missing binding one that is off for the agent.
func (h *InternalHandler) resolveAgentMCPServersGated(r *http.Request, data *agentConfigData, agentID string, gate *credDeliveryGate) ([]mcpServerEntry, error) {
	var mcpServers []mcpServerEntry

	// Step 1: Workspace MCP servers (keyed by name)
	merged := make(map[string]*mcpServerRow)
	if err := h.readMCPServerRows(r.Context(), merged, `
		SELECT id, name, display_name, transport, endpoint, command, args_json, env_json, icon, default_access
		FROM workspace_mcp_servers WHERE workspace_id = ? AND enabled = 1 AND deleted_at IS NULL`, data.wsID); err != nil {
		return nil, fmt.Errorf("read workspace MCP servers: %w", err)
	}

	// Step 2: Crew MCP servers override workspace by name
	if data.crewID.Valid {
		if err := h.readMCPServerRows(r.Context(), merged, `
			SELECT cs.id, cs.name, cs.display_name, cs.transport, cs.endpoint, cs.command, cs.args_json, cs.env_json, cs.icon, cs.default_access
			FROM crew_mcp_servers cs
			JOIN crews c ON c.id = cs.crew_id AND c.deleted_at IS NULL
			WHERE cs.crew_id = ? AND cs.enabled = 1 AND cs.deleted_at IS NULL`, data.crewID.String); err != nil {
			return nil, fmt.Errorf("read crew MCP servers: %w", err)
		}
	}

	// Default-connector gate (COMPOSIO_DEFAULT_CONNECTOR). Active only when the
	// flag is ON AND the workspace has a configured default (user + server).
	// When OFF the entire block below is skipped and resolution is byte-for-
	// byte unchanged. When active it (a) turns legacy non-Composio servers off
	// during the build loop and (b) injects a workspace-wide default Composio
	// connector for agents lacking a per-agent Composio binding.
	defaultActive, defaultUserID, defaultSrvID, err := h.defaultComposioConnector(r.Context(), data.wsID)
	if err != nil {
		return nil, err
	}

	// Step 3: Agent bindings (opt-out + credential assignment)
	type bindInfo struct {
		credID     *string
		credType   string
		credHeader string
		envVarName string
		approvedBy string
		enabled    bool
	}
	agentBindings := make(map[string]*bindInfo)
	bindRows, err := h.db.QueryContext(r.Context(), `
		SELECT mcp_server_id, credential_id, enabled, COALESCE(cred_type, ''), COALESCE(cred_header, ''), COALESCE(env_var_name, ''),
			COALESCE(credential_approved_by, '')
		FROM agent_mcp_bindings WHERE agent_id = ?`, agentID)
	if err != nil {
		return nil, fmt.Errorf("read MCP bindings of the agent: %w", err)
	}
	defer bindRows.Close()
	for bindRows.Next() {
		var sid, ct, ch, evn, approved string
		var credID *string
		var enabled int
		if err := bindRows.Scan(&sid, &credID, &enabled, &ct, &ch, &evn, &approved); err != nil {
			return nil, fmt.Errorf("read MCP bindings of the agent: %w", err)
		}
		agentBindings[sid] = &bindInfo{credID: credID, enabled: enabled == 1, credType: ct, credHeader: ch, envVarName: evn, approvedBy: approved}
	}
	if err := bindRows.Err(); err != nil {
		return nil, fmt.Errorf("read MCP bindings of the agent: %w", err)
	}
	// The next queries must not wait for this connection.
	bindRows.Close()
	// A binding alone does not entitle the agent to its credential: an
	// OWNER/ADMIN must have bound it, or it must still be granted to the agent
	// or its crew with its endpoint origin approved by an OWNER/ADMIN
	// (mcp_binding_authz.go). A withheld credential leaves the server looking
	// unbound, as a host-bound one does. Only servers that are delivered are
	// checked, against the endpoint delivered.
	serverByID := make(map[string]*mcpServerRow, len(merged))
	for _, srv := range merged {
		serverByID[srv.id] = srv
	}
	for sid, b := range agentBindings {
		srv := serverByID[sid]
		if srv == nil || !b.enabled || b.credID == nil || *b.credID == "" {
			continue
		}
		endpoint := ""
		if srv.endpoint != nil {
			endpoint = *srv.endpoint
		}
		var typ, provider, sensitivity string
		if err := h.db.QueryRowContext(r.Context(), `SELECT COALESCE(type, ''), COALESCE(provider, ''), COALESCE(sensitivity, '')
			FROM credentials WHERE id = ?`, *b.credID).Scan(&typ, &provider, &sensitivity); err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				h.logger.Warn("MCP binding credential check failed; withholding it", "agent_id", agentID, "credential_id", *b.credID, "error", err)
			}
			b.credID = nil
			continue
		}
		refusal, err := mcpBindingDeliveryRefusal(r.Context(), h.db, agentID, *b.credID, b.approvedBy, endpoint, typ, provider, sensitivity)
		if err != nil {
			h.logger.Warn("MCP binding credential check failed; withholding it", "agent_id", agentID, "credential_id", *b.credID, "error", err)
			b.credID = nil
			continue
		}
		if refusal != "" {
			consumer := h.mcpCredConsumer(srv.transport)
			auditMCPBindingDeliveryRefusal(r.Context(), h.db, h.logger, h.deliveryAuditDedup, agentID, *b.credID, sid, string(consumer), refusal)
			b.credID = nil
			continue
		}
		// Security review 2, finding 10: with the gateway flag on, an SSE
		// server is neither served by the gateway nor given the credential
		// directly. Withhold it visibly (log + audit) instead of silently.
		if h.mcpGatewayV1.Load() {
			for _, srv := range merged {
				if srv.id == sid && isMCPSSETransport(srv.transport) {
					auditMCPBindingDeliveryRefusal(r.Context(), h.db, h.logger, h.deliveryAuditDedup, agentID, *b.credID, sid,
						string(creddelivery.ConsumerMCPGateway), reasonMCPGatewaySSE)
					b.credID = nil
					break
				}
			}
		}
	}

	// Step 4: Batch credential lookup (avoid N+1)
	credIDs := make([]string, 0, len(merged))
	for _, srv := range merged {
		if b, ok := agentBindings[srv.id]; ok && b.enabled && b.credID != nil && *b.credID != "" {
			credIDs = append(credIDs, *b.credID)
		}
	}
	credTokens := make(map[string]string)          // credID -> plaintext
	credMetas := make(map[string]credDeliveryMeta) // credID -> delivery metadata
	// The most exposed consumer among the servers a credential is bound to.
	credConsumer := make(map[string]creddelivery.Consumer, len(credIDs))
	for _, srv := range merged {
		if b, ok := agentBindings[srv.id]; ok && b.enabled && b.credID != nil && *b.credID != "" {
			c := h.mcpCredConsumer(srv.transport)
			if prev, seen := credConsumer[*b.credID]; !seen || prev == creddelivery.ConsumerMCPGateway ||
				(prev == creddelivery.ConsumerAgentFile && c == creddelivery.ConsumerStdioMCP) {
				credConsumer[*b.credID] = c
			}
		}
	}
	if len(credIDs) > 0 {
		// #5045: host-bound credentials the crew boundary does not satisfy are
		// not bound to the MCP server; the server then looks unbound.
		allowed := credhostgate.DeliverableMany(r.Context(), h.db, agentID, credIDs)
		kept := credIDs[:0:0]
		for _, id := range credIDs {
			if allowed[id] {
				kept = append(kept, id)
			}
		}
		credIDs = kept
	}
	if len(credIDs) > 0 {
		placeholders := make([]string, len(credIDs))
		args := make([]interface{}, len(credIDs))
		for i, id := range credIDs {
			placeholders[i] = "?"
			args[i] = id
		}
		if credRows, err := h.db.QueryContext(r.Context(),
			"SELECT "+credDeliveryMetaColumns+", c.encrypted_value FROM credentials c WHERE c.id IN ("+strings.Join(placeholders, ",")+") AND c.deleted_at IS NULL AND c.status = 'ACTIVE'",
			args...); err == nil {
			type boundCred struct {
				meta   credDeliveryMeta
				encVal string
			}
			var bound []boundCred
			for credRows.Next() {
				var b boundCred
				if m, err := scanCredDeliveryMeta(credRows, &b.encVal); err == nil {
					b.meta = m
					bound = append(bound, b)
					credMetas[m.ID] = m
				}
			}
			credRows.Close()
			for _, b := range bound {
				cid, encVal := b.meta.ID, b.encVal
				if credConsumer[cid] == creddelivery.ConsumerMCPGateway && h.mcpGatewayV1.Load() {
					// Bound only to HTTP servers the MCP gateway fronts:
					// the gateway fetches the value itself by cred_id, so
					// the run path never decrypts it.
					continue
				}
				if gate.allowDelivery(r.Context(), b.meta, creddelivery.PartValue, credConsumer[cid]) {
					// Skip empty bodies — they pass the later
					// `_, ok := credTokens[cid]` membership check
					// and would have the MCP server look bound
					// despite carrying no usable token. Mirrors
					// the resolveOAuthAccessTokens guard.
					if plain, err := decryptCredential(encVal); err == nil && plain != "" && !isPendingSentinel(plain) {
						credTokens[cid] = plain
					}
				}
			}
		}
	}

	// Step 5: Build result entries
	for _, srv := range merged {
		// Legacy gate: with the default connector active, turn OFF any
		// non-Composio (legacy) workspace/crew server WITHOUT deleting it.
		// Composio rows (icon='composio') — including per-agent bindings —
		// pass through unchanged.
		if defaultActive && (srv.icon == nil || *srv.icon != "composio") {
			continue
		}
		// A Composio app without the workspace's key is suspended.
		if srv.icon != nil && *srv.icon == "composio" {
			if b := agentBindings[srv.id]; b == nil || b.credID == nil || *b.credID == "" || h.isComposioServerKey(credTokens[*b.credID]) {
				continue
			}
		}
		entry := mcpServerEntry{
			ID: srv.id, Name: srv.name, DisplayName: srv.displayName,
			Transport: srv.transport, Endpoint: srv.endpoint, Command: srv.command,
		}
		// Parse args_json
		if srv.argsJSON != nil && *srv.argsJSON != "" {
			if err := json.Unmarshal([]byte(*srv.argsJSON), &entry.Args); err != nil {
				h.logger.Warn("malformed args_json for MCP server", "server_id", srv.id, "error", err)
			}
		}
		// Parse env_json
		if srv.envJSON != nil && *srv.envJSON != "" {
			if err := json.Unmarshal([]byte(*srv.envJSON), &entry.Env); err != nil {
				h.logger.Warn("malformed env_json for MCP server", "server_id", srv.id, "error", err)
			}
		}
		b, hasBind := agentBindings[srv.id]
		if hasBind {
			if !b.enabled {
				continue // agent opted out
			}
			if srv.transport == "stdio" {
				entry.EnvVarName = b.envVarName
			}
			if b.credID != nil && *b.credID != "" {
				if m, ok := credMetas[*b.credID]; ok {
					entry.CredID = m.ID
					entry.CredCredentialType = m.Type
					entry.CredSensitivity = m.Sensitivity
					entry.CredHandleOnly = m.HandleOnly
					entry.CredAgentDeliveryException = m.AgentDelivery == credAgentDeliveryException
				}
				gatewayFetches := h.mcpCredConsumer(srv.transport) == creddelivery.ConsumerMCPGateway && h.mcpGatewayV1.Load()
				if gatewayFetches {
					if _, ok := credMetas[*b.credID]; ok {
						entry.CredType = b.credType
						entry.CredHeader = b.credHeader
						if entry.CredType == "" {
							entry.CredType = "bearer"
						}
					}
				} else if token, ok := credTokens[*b.credID]; ok {
					entry.CredToken = token
					entry.CredType = b.credType
					entry.CredHeader = b.credHeader
					if entry.CredType == "" {
						entry.CredType = "bearer"
					}
				}
			}
		} else if !openToUnboundAgents(srv.defaultAccess) {
			// Server is bound-only and this agent has no binding -> skip.
			// This used to ask whether ANY agent held a binding, which meant
			// one agent's grant revoked the server for everyone else (#2072)
			// — and the query was not even workspace-scoped, so a binding in
			// a different workspace could do it.
			continue
		}
		mcpServers = append(mcpServers, entry)
	}

	// Step 6: Default-connector injection. When active and the agent has NO
	// per-agent Composio binding (no resolved row named composio-<agentID>-*),
	// append the workspace-wide default connector (full access to all
	// connected apps). A per-agent binding OVERRIDES the default — its scoped
	// server already resolved above, so we skip injection entirely.
	if defaultActive {
		bindingPrefix := "composio-" + agentID + "-"
		hasComposioBinding := false
		for _, s := range mcpServers {
			if strings.HasPrefix(s.Name, bindingPrefix) {
				hasComposioBinding = true
				break
			}
		}
		if !hasComposioBinding {
			if entry, ok := h.buildDefaultComposioEntryGated(r, agentID, data.wsID, defaultSrvID, defaultUserID, gate); ok {
				mcpServers = append(mcpServers, entry)
			}
		}
	}

	// Attach each server's tool bindings in ONE batch query: enabled names
	// feed the [CONNECTED INTEGRATIONS] block (#862), disabled names are
	// enforced by the sidecar gateway (#2178). If the bindings cannot be read,
	// no server is handed out: shipping one without its deny set would let a
	// switched-off tool be called.
	if err := h.attachToolBindings(r, mcpServers); err != nil {
		h.logger.Error("read MCP tool bindings; withholding MCP servers from agent config", "agent_id", agentID, "error", err)
		return nil, nil
	}

	return mcpServers, nil
}

// attachToolBindings populates entry.Tools (enabled != 0) and
// entry.DisabledTools (enabled = 0) for each server from mcp_tool_bindings in
// a single IN-clause query. A tool with no binding row is allowed, matching the
// column default.
func (h *InternalHandler) attachToolBindings(r *http.Request, servers []mcpServerEntry) error {
	if len(servers) == 0 {
		return nil
	}
	placeholders := make([]string, len(servers))
	args := make([]any, len(servers))
	for i, s := range servers {
		placeholders[i] = "?"
		args[i] = s.ID
	}
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT mcp_server_id, tool_name, enabled != 0 FROM mcp_tool_bindings
		 WHERE mcp_server_id IN (`+strings.Join(placeholders, ",")+`)
		 ORDER BY tool_name ASC`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	enabled := make(map[string][]string, len(servers))
	disabled := make(map[string][]string)
	for rows.Next() {
		var sid, tool string
		var on bool
		if err := rows.Scan(&sid, &tool, &on); err != nil {
			return err
		}
		if on {
			enabled[sid] = append(enabled[sid], tool)
		} else {
			disabled[sid] = append(disabled[sid], tool)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range servers {
		servers[i].Tools = enabled[servers[i].ID]
		servers[i].DisabledTools = disabled[servers[i].ID]
	}
	return nil
}

// buildDefaultComposioEntryGated synthesises the default Composio MCP server
// entry every agent inherits under the default-connector flag, under the run's
// delivery gate (matrix row A5): the managed key is a streamable-http
// credential, so it is Protected only when the MCP gateway holds it. It reads
// ONLY DB columns (the shared composio-managed-key credential) and builds the
// per-user transport URL locally — NO Composio API call, since this runs on
// the agent-config hot path. Any failure (missing key, decrypt error) logs and
// returns ok=false so the agent still resolves without the default rather than
// failing the whole config.
func (h *InternalHandler) buildDefaultComposioEntryGated(r *http.Request, agentID, wsID, serverID, userID string, gate *credDeliveryGate) (mcpServerEntry, bool) {
	if serverID == "" || userID == "" {
		return mcpServerEntry{}, false
	}
	var encVal string
	meta, err := scanCredDeliveryMeta(h.db.QueryRowContext(r.Context(),
		`SELECT `+credDeliveryMetaColumns+`, c.encrypted_value FROM credentials c
		 WHERE c.workspace_id = ? AND c.id = (SELECT managed_credential_id FROM composio_settings
        WHERE workspace_id=c.workspace_id AND default_user_id=? AND default_mcp_server_id=?)
        AND c.deleted_at IS NULL AND c.status = 'ACTIVE'`,
		wsID, userID, serverID), &encVal)
	credID := meta.ID
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			h.logger.Warn("default composio: read managed key", "workspace_id", wsID, "error", err)
		} else {
			h.logger.Warn("default composio: managed key missing", "workspace_id", wsID)
		}
		return mcpServerEntry{}, false
	}
	// #5045: the managed key is delivered to the sidecar as CredToken.
	if ok, why := credhostgate.Deliverable(r.Context(), h.db, agentID, credID); !ok {
		h.logger.Warn("default composio: managed key withheld (host-bound)", "credential_id", credID, "reason", why)
		return mcpServerEntry{}, false
	}
	// MCPUserURL is pure string-building on the base URL (no network).
	endpoint := composio.NewClient("", h.composioBase()).MCPUserURL(serverID, userID)
	entry := mcpServerEntry{
		ID:          "composio-default",
		Name:        "composio-default",
		DisplayName: "Composio",
		Transport:   "streamable-http",
		Endpoint:    &endpoint,
		CredType:    "api_key",
		CredHeader:  "x-api-key",

		CredID:                     meta.ID,
		CredCredentialType:         meta.Type,
		CredSensitivity:            meta.Sensitivity,
		CredHandleOnly:             meta.HandleOnly,
		CredAgentDeliveryException: meta.AgentDelivery == credAgentDeliveryException,
	}
	if h.mcpCredConsumer(entry.Transport) == creddelivery.ConsumerMCPGateway {
		// The MCP gateway fetches the key itself by cred_id; the run path
		// never decrypts it.
		return entry, true
	}
	// The default connector is injected, not chosen by the operator for this
	// agent: a refused managed key drops the connector instead of failing
	// the run.
	if gate == nil {
		gate = &credDeliveryGate{}
	}
	withhold := *gate
	withhold.withholdOnly = true
	if !withhold.allowDelivery(r.Context(), meta, creddelivery.PartValue, h.mcpCredConsumer(entry.Transport)) {
		return mcpServerEntry{}, false
	}
	token, derr := decryptCredential(encVal)
	if derr != nil || token == "" || isPendingSentinel(token) || h.isComposioServerKey(token) {
		h.logger.Warn("default composio: managed key not usable", "workspace_id", wsID, "error", derr)
		return mcpServerEntry{}, false
	}
	entry.CredToken = token
	return entry, true
}

// -----------------------------------------------------------------------------
// Keeper — credential-access-control prompt block for SECRET-typed creds.
// -----------------------------------------------------------------------------

// withholdKeeperSecretValues blanks the decrypted plaintext of every
// Keeper-gated credential type (per the credpolicy table) in place, so it is
// never serialized into the resolved agent config. Under Keeper, gated values
// are reachable only through /keeper/request; withholding here — at the single
// resolver chokepoint — keeps the plaintext from ever leaving the API process,
// which is what makes the orchestrator env/file/MCP gates defense-in-depth
// rather than the sole line. Which types are gated is table-driven (SECRET
// today; GENERIC_SECRET / CLI_TOKEN and the vault types are explicitly NOT
// gated — see internal/credpolicy). Caller must gate on h.keeperEnabled.Load().
func withholdKeeperSecretValues(creds []mcpCredEntry) {
	for i := range creds {
		if !credpolicy.IsKeeperGated(creds[i].Type) {
			continue
		}
		creds[i].Value = ""
		// A SECRET part is credential material and is withheld with the value:
		// the agent's prompt states the credential is NOT in its environment,
		// and a passphrase sitting in /proc/self/environ under a derived name
		// would make that statement false while routing around the
		// /keeper/request audit gate.
		//
		// NON-secret parts stay. They are identifiers — region, account id,
		// host — cleartext at rest by design, on exactly the footing as
		// credentials.username, which Keeper has never withheld either. Keeper
		// gates access to secrets, not to the shape of the account.
		if len(creds[i].Fields) == 0 {
			continue
		}
		kept := creds[i].Fields[:0]
		for _, f := range creds[i].Fields {
			if !f.IsSecret {
				kept = append(kept, f)
			}
		}
		if len(kept) == 0 {
			creds[i].Fields = nil
			continue
		}
		creds[i].Fields = kept
	}
}

// buildKeeperBlock builds the [CREDENTIAL ACCESS CONTROL] system prompt section
// for agents with Keeper-guarded SECRET credentials. Returns empty string if no
// SECRET credentials exist.
func (h *InternalHandler) buildKeeperBlock(_ string, creds []mcpCredEntry) string {
	// Read-only: list the Keeper-gated credential names for the prompt. The
	// actual value withholding is done once, explicitly, by
	// withholdKeeperSecretValues at the resolver chokepoint — not as a side
	// effect here — so the invariant is testable and can't be lost in a refactor
	// of this prompt builder. Gated set is table-driven (internal/credpolicy).
	var secretCreds []mcpCredEntry
	for i := range creds {
		// A handle-only credential (#2376) is listed here whatever its type:
		// /keeper/execute is the only way it can be used, so the block that
		// teaches that call is where its name belongs.
		if credpolicy.IsKeeperGated(creds[i].Type) || creds[i].HandleOnly {
			secretCreds = append(secretCreds, creds[i])
		}
	}
	if len(secretCreds) == 0 {
		return ""
	}

	var keeperBlock strings.Builder
	keeperBlock.WriteString("[CREDENTIAL ACCESS CONTROL — KEEPER]\n")
	keeperBlock.WriteString("Some credentials require explicit approval before use.\n")
	keeperBlock.WriteString("These credentials are withheld from your startup environment and files.\n")
	keeperBlock.WriteString("Use the read-only Crewship runtime CLI at /usr/local/bin/crewship; it authenticates the current run automatically.\n")
	keeperBlock.WriteString("Use the credential ID listed below, rather than guessing a credential name from its slot:\n\n")
	keeperBlock.WriteString("  /usr/local/bin/crewship keeper request CREDENTIAL_ID --id --intent 'purpose of access'\n\n")
	keeperBlock.WriteString("The Keeper (AI gatekeeper) evaluates the request and replies with ALLOW, DENY or ESCALATE.\n")
	keeperBlock.WriteString("The reply is a decision only — it never carries the credential value, and no Keeper\n")
	keeperBlock.WriteString("endpoint will ever hand you one. Do not try to parse a secret out of it.\n")
	keeperBlock.WriteString("  ALLOW    — authorization for the evaluated operation; execute still evaluates its command.\n")
	keeperBlock.WriteString("  DENY     — do NOT retry; explain to the user why access was denied.\n")
	keeperBlock.WriteString("  ESCALATE — a human was asked to approve; tell the user it is pending.\n\n")
	keeperBlock.WriteString("This is how you USE an approved credential — the value is injected server-side,\n")
	keeperBlock.WriteString("your command runs in this container via /keeper/execute, and its output is scrubbed:\n")
	keeperBlock.WriteString("  printf '%s\\n' 'COMMAND_USING_ASSIGNED_SLOT' | /usr/local/bin/crewship keeper execute CREDENTIAL_ID --id --intent 'purpose of access' --command-stdin\n\n")
	keeperBlock.WriteString("Prefer standard tools that read the assigned environment slot. Never paste a credential value into a command.\n")
	keeperBlock.WriteString("Poll an escalation with: /usr/local/bin/crewship keeper request-status REQUEST_ID\n")
	keeperBlock.WriteString("After human approval of an execute request, retry its IDENTICAL command with --approval-request-id REQUEST_ID.\n")
	keeperBlock.WriteString("An access-request approval is not an execute approval. Approval binding and replay protection remain server-side.\n")
	keeperBlock.WriteString("A CLI ALLOW or exit zero alone does not prove remote authentication. Inspect the tool's actual result.\n")
	keeperBlock.WriteString("A lost/cancelled reply has an unknown execution outcome: inspect before retrying.\n\n")
	keeperBlock.WriteString("Keeper-guarded credentials available to you:\n")
	for _, cred := range secretCreds {
		if cred.ID == "" {
			fmt.Fprintf(&keeperBlock, "  - %s; credential ID unavailable — ask the operator to repair its assignment\n", cred.EnvVar)
		} else {
			fmt.Fprintf(&keeperBlock, "  - %s; credential ID: %s\n", cred.EnvVar, cred.ID)
		}
	}
	keeperBlock.WriteString("[END CREDENTIAL ACCESS CONTROL]")
	return keeperBlock.String()
}

// -----------------------------------------------------------------------------
// Connected integrations — make the agent aware UP FRONT of the third-party
// apps it can already drive through its MCP tools.
// -----------------------------------------------------------------------------

// buildConnectedIntegrationsBlock renders the [CONNECTED INTEGRATIONS] system
// prompt section from the agent's resolved MCP servers (Composio apps + any
// other MCP servers). Returns "" when the agent has no servers.
//
// Why this exists: MCP/Composio tools are wired into the runtime, but nothing
// in the system prompt told the agent which apps it can reach. So when a user
// asked "what YouTube videos did I watch?", the model — especially smaller ones
// like Haiku — reflexively answered "I have no access to your YouTube account"
// instead of reaching for the YouTube tools it actually had. This block names
// the connected apps (and their access mode, already encoded in the display
// name as e.g. "Composio: youtube · Full") and instructs the agent to USE the
// tools rather than disclaim access — without having to be told to "go look at
// the MCP server" first.
func buildConnectedIntegrationsBlock(servers []mcpServerEntry) string {
	// Each line pairs the integration label with its enabled tool names so the
	// agent knows the exact tools to call (#862), not just that an app is
	// connected. Tools omitted → the label alone still surfaces the integration.
	lines := make([]string, 0, len(servers))
	for _, s := range servers {
		label := strings.TrimSpace(s.DisplayName)
		if label == "" {
			label = strings.TrimSpace(s.Name)
		}
		if label == "" {
			continue // unlabeled server — nothing useful to surface
		}
		if len(s.Tools) > 0 {
			lines = append(lines, label+": "+strings.Join(s.Tools, ", "))
		} else {
			lines = append(lines, label)
		}
	}
	if len(lines) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString("[CONNECTED INTEGRATIONS]\n")
	b.WriteString("The following third-party integrations are connected and available to you RIGHT NOW through your tools. They are already authenticated on the user's behalf — you do NOT need the user to log in, paste credentials, or do anything manually.\n\n")
	for _, line := range lines {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	b.WriteString("\nWhen a request relates to one of these apps, use the matching tools directly to fulfil it. Do NOT tell the user you have no access, and do NOT ask them to do it themselves. Only state that a specific operation isn't possible AFTER you have checked the tools available for that app and confirmed none of them cover it.\n")
	b.WriteString("[END CONNECTED INTEGRATIONS]")
	return b.String()
}

// connectedAgentEntry is one agent in a crew the caller's crew is linked to.
type connectedAgentEntry struct {
	Slug      string `json:"slug"`
	RoleTitle string `json:"role_title,omitempty"`
	IsLead    bool   `json:"is_lead,omitempty"`
}

// connectedCrewEntry is a crew reachable from the caller's crew.
//
// Direction is stated from the CALLER's side: "bidirectional" and
// "unidirectional" mean work can go out, "inbound" means the stored link
// points the other way and this crew may not dispatch across it.
type connectedCrewEntry struct {
	Slug      string                `json:"slug"`
	Name      string                `json:"name"`
	Direction string                `json:"direction"`
	Agents    []connectedAgentEntry `json:"agents,omitempty"`
}

// resolveConnectedCrews lists the crews linked to crewID, with their agents.
//
// This is what makes a link usable: the gate on cross-crew dispatch has always
// been enforced, but nothing ever told the model that another crew was
// reachable or who was in it, so a lead would report a linked crew as
// unreachable. Errors are logged and swallowed — a lead that loses this list
// degrades to same-crew work, which is strictly better than failing the run.
func (h *InternalHandler) resolveConnectedCrews(r *http.Request, wsID, crewID string) []connectedCrewEntry {
	if crewID == "" || wsID == "" {
		return nil
	}

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT c.id, c.slug, c.name,
		       CASE
		         WHEN cc.from_crew_id = ?1 THEN cc.direction
		         WHEN cc.direction = 'bidirectional' THEN 'bidirectional'
		         ELSE 'inbound'
		       END AS side
		FROM crew_connections cc
		JOIN crews c
		  ON c.id = CASE WHEN cc.from_crew_id = ?1 THEN cc.to_crew_id ELSE cc.from_crew_id END
		 AND c.deleted_at IS NULL
		WHERE cc.status = 'active'
		  AND cc.workspace_id = ?2
		  AND (cc.from_crew_id = ?1 OR cc.to_crew_id = ?1)
		ORDER BY c.name`, crewID, wsID)
	if err != nil {
		h.logger.Error("resolve connected crews", "crew_id", crewID, "error", err)
		return nil
	}
	defer rows.Close()

	var out []connectedCrewEntry
	byID := map[string]int{}
	for rows.Next() {
		var id string
		var e connectedCrewEntry
		if err := rows.Scan(&id, &e.Slug, &e.Name, &e.Direction); err != nil {
			h.logger.Error("scan connected crew", "error", err)
			continue
		}
		byID[id] = len(out)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		h.logger.Error("rows iteration (connected crews)", "error", err)
	}
	if len(out) == 0 {
		return nil
	}

	// One batch query for every linked crew's roster rather than one per crew:
	// a workspace can link a crew to all of its siblings.
	ids := make([]any, 0, len(byID))
	placeholders := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
		placeholders = append(placeholders, "?")
	}
	agentRows, err := h.db.QueryContext(r.Context(), `
		SELECT a.crew_id, a.slug, COALESCE(a.role_title, ''), a.agent_role
		FROM agents a
		WHERE a.crew_id IN (`+strings.Join(placeholders, ",")+`) AND a.deleted_at IS NULL
		ORDER BY a.agent_role = 'LEAD' DESC, a.name`, ids...)
	if err != nil {
		h.logger.Error("resolve connected crew agents", "error", err)
		return out
	}
	defer agentRows.Close()
	for agentRows.Next() {
		var crew, role string
		var a connectedAgentEntry
		if err := agentRows.Scan(&crew, &a.Slug, &a.RoleTitle, &role); err != nil {
			h.logger.Error("scan connected crew agent", "error", err)
			continue
		}
		a.IsLead = role == "LEAD"
		if i, ok := byID[crew]; ok {
			out[i].Agents = append(out[i].Agents, a)
		}
	}
	if err := agentRows.Err(); err != nil {
		h.logger.Error("rows iteration (connected crew agents)", "error", err)
	}
	return out
}
