package chatbridge

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// IPCResolver implements ChatResolver by making HTTP calls to the internal API
// endpoints, authenticated with X-Internal-Token headers.
type IPCResolver struct {
	baseURL       string
	internalToken string
	httpClient    *http.Client
	logger        *slog.Logger
	hostChatWork  sync.Map
}

// BaseURL returns the internal-API base URL this resolver dials. Exposed so
// callers/tests can verify which surface a resolver targets — e.g. the pipeline
// runner must dial the daemon's own loopback, not NextjsURL (a scheduled run
// fires while Next.js may be down).
func (r *IPCResolver) BaseURL() string { return r.baseURL }

// resolverTransport is the connection pool every IPCResolver dials on.
//
// Deliberately NOT http.DefaultTransport. The default is process-global, and
// httptest.Server.Close() closes its idle connections as a courtesy to whoever
// might be using it — so in a test binary, any parallel test tearing down its
// own server reaps connections belonging to everyone else. That is how
// TestIncrementMessageCount failed on linux-arm64 with "HTTP/1.x transport
// connection broken: http: CloseIdleConnections called" while touching nothing
// that test owned. See TestResolverDoesNotShareTheGlobalTransport.
//
// One package-level transport rather than one per resolver: the six
// construction sites all run at wiring time, and they dial the same internal
// API, so they should share a pool — just not the whole process's.
var resolverTransport http.RoundTripper = http.DefaultTransport.(*http.Transport).Clone()

// NewIPCResolver creates an IPCResolver that calls the internal API at the given URL.
func NewIPCResolver(nextjsURL, internalToken string, logger *slog.Logger) *IPCResolver {
	return &IPCResolver{
		baseURL:       nextjsURL,
		internalToken: internalToken,
		httpClient: &http.Client{
			Timeout:   10 * time.Second,
			Transport: resolverTransport,
		},
		logger: logger,
	}
}

type chatResolveResponse struct {
	AskForms              string                   `json:"ask_forms"`
	HumanAuthority        *chataudience.Receipt    `json:"human_authority"`
	AgentID               string                   `json:"agent_id"`
	AgentSlug             string                   `json:"agent_slug"`
	AgentRole             string                   `json:"agent_role"`
	AgentStatus           string                   `json:"agent_status"`
	CrewID                string                   `json:"crew_id"`
	CrewSlug              string                   `json:"crew_slug"`
	ContainerID           string                   `json:"container_id"`
	CLIAdapter            string                   `json:"cli_adapter"`
	LLMModel              string                   `json:"llm_model"`
	LLMProvider           string                   `json:"llm_provider"`
	SystemPrompt          string                   `json:"system_prompt"`
	ToolProfile           string                   `json:"tool_profile"`
	Credentials           []credentialResponse     `json:"credentials"`
	ExpiredLogins         []expiredLoginResponse   `json:"expired_logins"`
	TimeoutSecs           int                      `json:"timeout_seconds"`
	WorkspaceID           string                   `json:"workspace_id"`
	PreferredLanguage     string                   `json:"preferred_language,omitempty"`
	MemoryEnabled         bool                     `json:"memory_enabled"`
	MemoryRevision        int64                    `json:"memory_revision"`
	CrewMembers           []crewMemberResponse     `json:"crew_members"`
	ConnectedCrews        []connectedCrewResponse  `json:"connected_crews,omitempty"`
	AllCrews              []crewInfoResponse       `json:"all_crews,omitempty"`
	ActiveMissions        []missionSummaryResponse `json:"active_missions,omitempty"`
	NetworkMode           string                   `json:"network_mode"`
	AllowedDomains        []string                 `json:"allowed_domains"`
	AllowPrivateEndpoints bool                     `json:"allow_private_endpoints"`
	PrivilegedAllowed     bool                     `json:"workspace_allows_privileged"`
	MemoryMB              int                      `json:"memory_mb"`
	CPUs                  float64                  `json:"cpus"`
	TTLHours              int                      `json:"ttl_hours"`
	RuntimeImage          string                   `json:"runtime_image"`
	CachedImage           string                   `json:"cached_image"`
	CachedRequirements    string                   `json:"cached_requirements"`
	DevcontainerConfig    string                   `json:"devcontainer_config"`
	MiseConfig            string                   `json:"mise_config"`
	ServicesJSON          string                   `json:"services_json"`
	// ServiceEnv is the value of every env_ref the crew's services name,
	// resolved by the server from the CREW's delivery set and decided as
	// crew_service (internal/api crewServiceEnvForRefs). The agent's own
	// credentials above are never a service's env source.
	ServiceEnv         map[string]string     `json:"service_env,omitempty"`
	MCPServers         []mcpServerResponse   `json:"mcp_servers,omitempty"`
	CrewMCPConfigJSON  string                `json:"crew_mcp_config_json"`
	AgentMCPConfigJSON string                `json:"agent_mcp_config_json"`
	MCPConfigNotices   []string              `json:"mcp_config_notices,omitempty"`
	InstalledSkills    []installedSkillEntry `json:"installed_skills,omitempty"`

	// PR-E F6 — opener identity + role title for PERSONA / peer
	// card injection. Resolver populates from chats.created_by and
	// agents.role_title; empty for non-chat resolves.
	OpenedByUserID string `json:"opened_by_user_id,omitempty"`
	RoleTitle      string `json:"role_title,omitempty"`

	// Group-chat visibility: "group" means the agent runs only when
	// @mentioned; anything else (incl. empty/"private") is a normal 1:1 chat
	// where every message runs the agent. Resolver populates from
	// chats.visibility.
	Visibility string `json:"visibility,omitempty"`

	// ApprovalMode is the harbormaster gate mode derived from the crew's
	// autonomy_level policy (#810). "none"|"async"|"sync"; empty → none.
	ApprovalMode string `json:"approval_mode,omitempty"`

	// LocalModelBaseURL is the OpenAI-compatible local-model endpoint the
	// server resolved from the vault (per-agent ENDPOINT_URL cred → workspace
	// default, #955). Empty → the orchestrator applies the deprecated
	// CREWSHIP_LOCAL_MODEL_BASE_URL env fallback.
	LocalModelBaseURL string `json:"local_model_base_url,omitempty"`

	// LocalModelAPIKey / LocalModelHeaders carry optional auth for an
	// authenticated local endpoint (#961). They ride this internal resolve
	// channel and land in OpenCode's OPENCODE_CONFIG_CONTENT — never in the
	// agent env and never on a user-facing credential read path.
	LocalModelAPIKey  string            `json:"local_model_api_key,omitempty"`
	LocalModelHeaders map[string]string `json:"local_model_headers,omitempty"`
	// LocalModelCredential is the value-less delivery metadata of the
	// credential the key came from; the orchestrator's write gate decides an
	// inlined key on it (credentials v2, security review 3 finding 6).
	LocalModelCredential *localModelCredentialEntry `json:"local_model_credential,omitempty"`
}

// localModelCredentialEntry mirrors internal/api.localModelCredentialMeta.
type localModelCredentialEntry struct {
	ID                     string `json:"id,omitempty"`
	Type                   string `json:"type,omitempty"`
	Provider               string `json:"provider,omitempty"`
	Sensitivity            string `json:"sensitivity,omitempty"`
	AgentDeliveryException bool   `json:"agent_delivery_exception,omitempty"`
}

// orchestratorCredential is the value-less orchestrator.Credential the write
// gate decides the local-model key as; nil stays nil.
func (e *localModelCredentialEntry) orchestratorCredential() *orchestrator.Credential {
	if e == nil {
		return nil
	}
	return &orchestrator.Credential{
		ID: e.ID, Type: e.Type, Provider: e.Provider,
		Sensitivity: e.Sensitivity, AgentDeliveryException: e.AgentDeliveryException,
	}
}

// installedSkillEntry mirrors internal/api.installedSkillResponse.
// Bridge-side decode of the resolver's per-skill payload that gets
// turned into orchestrator.SkillBundle for the per-CLI writer.
type installedSkillEntry struct {
	Slug    string `json:"slug"`
	Vendor  string `json:"vendor,omitempty"`
	Content string `json:"content"`
}

type mcpServerResponse struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	DisplayName string            `json:"display_name"`
	Transport   string            `json:"transport"`
	Endpoint    string            `json:"endpoint,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	CredToken   string            `json:"cred_token,omitempty"`
	CredType    string            `json:"cred_type,omitempty"`
	CredHeader  string            `json:"cred_header,omitempty"`
	EnvVarName  string            `json:"env_var_name,omitempty"`
	// Delivery metadata of the bound credential for creddelivery.Decide
	// (credentials v2). Absent from an API that predates it.
	CredID                     string `json:"cred_id,omitempty"`
	CredCredentialType         string `json:"cred_credential_type,omitempty"`
	CredSensitivity            string `json:"cred_sensitivity,omitempty"`
	CredHandleOnly             bool   `json:"cred_handle_only,omitempty"`
	CredAgentDeliveryException bool   `json:"cred_agent_delivery_exception,omitempty"`
	// DisabledTools: switched-off mcp_tool_bindings, enforced by the sidecar
	// MCP gateway (#2178).
	DisabledTools []string `json:"disabled_tools,omitempty"`
}

type crewInfoResponse struct {
	ID      string               `json:"id"`
	Name    string               `json:"name"`
	Slug    string               `json:"slug"`
	Members []crewMemberResponse `json:"members"`
}

type missionSummaryResponse struct {
	ID       string `json:"id"`
	CrewSlug string `json:"crew_slug"`
	Title    string `json:"title"`
	Status   string `json:"status"`
}

type memberIntegrationResponse struct {
	Name       string   `json:"name"`
	ServerName string   `json:"server_name"`
	Tools      []string `json:"tools"`
}

type crewMemberResponse struct {
	ID            string                      `json:"id"`
	Name          string                      `json:"name"`
	Slug          string                      `json:"slug"`
	RoleTitle     string                      `json:"role_title"`
	Description   string                      `json:"description"`
	Status        string                      `json:"status"`
	ChatID        string                      `json:"chat_id,omitempty"`
	Integrations  []memberIntegrationResponse `json:"integrations,omitempty"`
	MemoryEnabled bool                        `json:"memory_enabled,omitempty"`
}

// connectedCrewResponse mirrors the agent-config payload's connected_crews:
// the crews this crew is linked to, so a LEAD's prompt can name them.
type connectedCrewResponse struct {
	Slug      string                   `json:"slug"`
	Name      string                   `json:"name"`
	Direction string                   `json:"direction"`
	Agents    []connectedAgentResponse `json:"agents,omitempty"`
}

type connectedAgentResponse struct {
	Slug      string `json:"slug"`
	RoleTitle string `json:"role_title,omitempty"`
	IsLead    bool   `json:"is_lead,omitempty"`
}

type credentialResponse struct {
	ID           string `json:"id"`
	EnvVar       string `json:"env_var"`
	Value        string `json:"value"`
	Priority     int    `json:"priority"`
	Type         string `json:"type"`
	OAuthPrimary bool   `json:"oauth_primary,omitempty"`
	// Provider, BaseURL and Headers mirror api.mcpCredEntry's fields of the
	// same JSON names — this struct decodes that payload. Dropping any of them
	// here silently strips the provider identity between the API and the
	// orchestrator, which is the whole channel phase 2 adds.
	Provider string            `json:"provider,omitempty"`
	BaseURL  string            `json:"base_url,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	// Username is populated for USERPASS credentials only — see the
	// per-type behaviour table in orchestrator.buildCredFileScript.
	Username string `json:"username,omitempty"`
	// LeaseExpiresAt mirrors mcpCredEntry.LeaseExpiresAt: the delivering grant's
	// #1373 lease deadline (RFC3339 UTC), empty for a standing grant. Must be
	// threaded through to the orchestrator or the crew sidecar receives no
	// deadline and holds a leased key for the container's whole life.
	LeaseExpiresAt string `json:"lease_expires_at,omitempty"`
	// AgentIDs mirrors mcpCredEntry.AgentIDs: the crew members this credential
	// is granted to (#2052), empty meaning crew-wide. Dropped here it would
	// reach the orchestrator empty, the boot payload would call every
	// credential crew-wide, and the sidecar's CredStore would go back to
	// serving one member's endpoint credential to another with nothing said.
	AgentIDs    []string          `json:"agent_ids,omitempty"`
	AgentGrants map[string]string `json:"agent_grants,omitzero"`
	// GraceToken / GraceExpiresAt / GraceRotationID mirror mcpCredEntry's
	// rotation grace (#1882): the previous value while a rotation's window is
	// open. Dropped here, the sidecar would boot with nothing to replay a 401
	// with and the documented grace overlap would silently not exist.
	GraceToken      string `json:"grace_token,omitempty"`
	GraceExpiresAt  string `json:"grace_expires_at,omitempty"`
	GraceRotationID string `json:"grace_rotation_id,omitempty"`
	// SourceRevision mirrors mcpCredEntry.SourceRevision: the revision of the
	// exact Vault value behind the ENDPOINT_URL proxy projection. The host
	// admits that projection only with it, so dropping it made every chat run
	// through an authenticated endpoint fail with 403 (#5542).
	SourceRevision string `json:"source_revision,omitempty"`
	// HandleOnly mirrors mcpCredEntry.HandleOnly (#2376): the value is
	// deliberately empty and must not be delivered as an empty env value.
	HandleOnly bool `json:"handle_only,omitempty"`
	// Sensitivity / AgentDeliveryException feed creddelivery.Decide
	// (credentials v2): credentials.sensitivity and agent_delivery='exception'.
	Sensitivity            string `json:"sensitivity,omitempty"`
	AgentDeliveryException bool   `json:"agent_delivery_exception,omitempty"`
	// Fields are the credential's additional named parts (PRD-CREDENTIALS-V2
	// §2.2). Absent for every credential that has none, so an unchanged
	// credential decodes to an unchanged struct. Dropping this key here would
	// be a silent half-delivery: the API resolves the parts and the container
	// never sees them, with nothing logged on either side.
	Fields []credentialFieldEntry `json:"fields,omitempty"`
}

// credentialFieldEntry mirrors the API's mcpCredFieldEntry. The env var name is
// derived and checked server-side (internal/api/credential_field_delivery.go);
// nothing on this side of the socket rewrites it.
type credentialFieldEntry struct {
	Key      string `json:"key"`
	EnvVar   string `json:"env_var"`
	Value    string `json:"value"`
	IsSecret bool   `json:"is_secret"`
}

// CreateChatRequest holds the parameters for creating a new chat session.
type CreateChatRequest struct {
	ChatID      string `json:"chat_id"`
	AgentID     string `json:"agent_id"`
	WorkspaceID string `json:"workspace_id"`
	UserID      string `json:"user_id,omitempty"`
	Title       string `json:"title,omitempty"`
	// Origin is how the chat came to exist ("ROUTINE" for a routine step,
	// "AGENT" for a delegation). It is what lets the conversations column
	// keep machine work out of a person's list — omitted, the row is
	// indistinguishable from a conversation somebody opened by hand.
	Origin         string `json:"origin,omitempty"`
	PipelineRunID  string `json:"pipeline_run_id,omitempty"`
	PipelineStepID string `json:"pipeline_step_id,omitempty"`
}

// CreateChat creates a new chat session via the internal API.
func (r *IPCResolver) CreateChat(ctx context.Context, req CreateChatRequest) error {
	url := fmt.Sprintf("%s/api/v1/internal/chats", r.baseURL)

	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal create chat request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", r.internalToken)

	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("create chat %s: %w", req.ChatID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		r.logger.Error("chat create failed", "chat_id", req.ChatID, "status", resp.StatusCode)
		return fmt.Errorf("chat create returned %d", resp.StatusCode)
	}

	return nil
}

// ChatCapacityUnavailableCode is the machine-readable code of the 429 that
// POST /internal/runs returns when the agent's chat work slot is held.
const ChatCapacityUnavailableCode = "chat_capacity_unavailable"

// ErrChatCapacityUnavailable reports that run admission was refused because
// the agent is still finishing or recovering a previous turn.
var ErrChatCapacityUnavailable = errors.New("chat execution capacity unavailable")

// ErrChatSessionBusy reports a turn refused because the chat's own previous
// turn still occupies its session: it is finishing, or it awaits
// reconciliation after a crash. Unlike ErrChatCapacityUnavailable it does
// not clear when other work ends, so the chat's queue pauses on it.
var ErrChatSessionBusy = errors.New("chat session still holds a previous turn")

// chatSessionBusyNotice is the error a person sees for ErrChatSessionBusy.
const chatSessionBusyNotice = "The agent is still finishing or recovering a previous turn in this chat, so this message did not run. Send it again shortly."

// CreateRun records a new agent run via the internal API.
func (r *IPCResolver) CreateRun(ctx context.Context, runID, agentID, chatID, workspaceID, triggerType string, metadata map[string]interface{}) error {
	reqURL := fmt.Sprintf("%s/api/v1/internal/runs", r.baseURL)
	requestedWork, _ := ctx.Value(hostChatAdmissionKey{}).(bool)
	// Inherited dispatcher provenance keeps its existing settlement owner,
	// including when a caller context also retains a human receipt/marker.
	requestedWork = requestedWork && runauthority.OriginIDFromContext(ctx) == ""
	payload := map[string]interface{}{
		"id": runID, "agent_id": agentID, "chat_id": chatID,
		"workspace_id": workspaceID, "trigger_type": triggerType,
	}
	if requestedWork {
		payload["host_chat_work"] = true
	}
	if queueID, _ := ctx.Value(networkContinuationAdmissionKey{}).(string); queueID != "" {
		if !requestedWork {
			return chatqueue.ErrNetworkContinuationUnavailable
		}
		payload["network_continuation_queue_id"] = queueID
	}
	if originID := runauthority.OriginIDFromContext(ctx); originID != "" {
		payload["chat_origin_id"] = originID
	} else if receipt := chataudience.ReceiptFromContext(ctx); receipt != nil {
		payload["human_authority"] = receipt
		payload["trigger_message_id"] = runauthority.TriggerMessageFromContext(ctx)
	}
	if metadata != nil {
		cleanMetadata := make(map[string]interface{}, len(metadata))
		for k, v := range metadata {
			switch k {
			case "artifact_project_intent", "artifact_human_receipt", "artifact_human_message_id", "document_request_id", "artifact_request_id", "board_request_id", "slides_request_id", "document_creation_intent", "document_iteration_intent", "human_authority", "trigger_message_id", "chat_origin_id":
			default:
				cleanMetadata[k] = v
			}
		}
		payload["metadata"] = cleanMetadata
		intent, ok := metadata["document_creation_intent"].(*documents.CreationIntent)
		receipt := chataudience.ReceiptFromContext(ctx)
		if ok && intent != nil && intent.Validate() == nil && receipt != nil && receipt.UserID != "" && receipt.ChatID == chatID && receipt.AgentID == agentID && receipt.WorkspaceID == workspaceID && runauthority.TriggerMessageFromContext(ctx) != "" && runauthority.OriginIDFromContext(ctx) == "" {
			payload["document_creation_intent"] = intent
		}
		iteration, ok := metadata["document_iteration_intent"].(*documents.IterationIntent)
		if ok && iteration != nil && iteration.Validate() == nil && receipt != nil && receipt.UserID != "" && receipt.ChatID == chatID && receipt.AgentID == agentID && receipt.WorkspaceID == workspaceID && runauthority.TriggerMessageFromContext(ctx) != "" && runauthority.OriginIDFromContext(ctx) == "" {
			payload["document_iteration_intent"] = iteration
		}

		project, ok := metadata[artifacts.ProjectIntentMetadataKey].(*artifacts.ProjectIntent)
		if ok && project != nil && project.Validate() == nil && receipt != nil && receipt.UserID != "" && receipt.ChatID == chatID && receipt.AgentID == agentID && receipt.WorkspaceID == workspaceID && runauthority.TriggerMessageFromContext(ctx) != "" && runauthority.OriginIDFromContext(ctx) == "" {
			payload[artifacts.ProjectIntentMetadataKey] = project
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("create run: marshal: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", r.internalToken)
	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("create run: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusConflict {
			var refusal struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(respBody, &refusal) == nil {
				if resp.StatusCode == http.StatusTooManyRequests && refusal.Code == ChatCapacityUnavailableCode {
					return fmt.Errorf("create run: %w", ErrChatCapacityUnavailable)
				}
				if resp.StatusCode == http.StatusConflict && refusal.Code == chatqueue.NetworkContinuationUnavailableCode {
					return fmt.Errorf("create run: %w", chatqueue.ErrNetworkContinuationUnavailable)
				}
			}
		}
		return fmt.Errorf("create run: server returned %d: %s", resp.StatusCode, respBody)
	}
	if requestedWork {
		var receipt struct {
			HostChatWork string `json:"host_chat_work"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8*1024)).Decode(&receipt); err != nil {
			return fmt.Errorf("host run ownership acknowledgement unavailable: %w", err)
		}
		switch receipt.HostChatWork {
		case "v1":
			r.hostChatWork.Store(runID, true)
		case "external":
		default:
			return errors.New("host run ownership acknowledgement unavailable")
		}
	}
	return nil
}

// finishRetryDelays are the waits before the outcome of a chat turn is sent again.
var finishRetryDelays = []time.Duration{200 * time.Millisecond, 800 * time.Millisecond}

// UpdateRun updates a run's status, exit code, and metadata via the internal API.
func (r *IPCResolver) UpdateRun(ctx context.Context, runID, status string, exitCode *int, errorMsg *string, metadata map[string]interface{}) error {
	return r.UpdateRunWithCompletion(ctx, runID, status, exitCode, errorMsg, metadata, "")
}

// CompletionTimeUpdater carries host-captured time independently of arbitrary
// provider metadata. Legacy callers omit it and retain their original bytes.
type CompletionTimeUpdater interface {
	UpdateRunWithCompletion(context.Context, string, string, *int, *string, map[string]interface{}, string) error
}

func (r *IPCResolver) UpdateRunWithCompletion(ctx context.Context, runID, status string, exitCode *int, errorMsg *string, metadata map[string]interface{}, completedAt string) error {
	_, err := r.updateRunOutcome(ctx, runID, status, exitCode, errorMsg, metadata, completedAt, false)
	return err
}

// UpdateEndedRun records a run's end with the best time known for it: the
// captured one, which must be kept, else the observed one, else none.
func UpdateEndedRun(ctx context.Context, resolver ChatResolver, runID, status string, exitCode *int, errorMsg *string, metadata map[string]interface{}, captured, observed string) error {
	updater, ok := resolver.(CompletionTimeUpdater)
	switch {
	case captured != "" && !ok:
		return errors.New("resolver cannot retain captured completion time")
	case captured != "":
		return updater.UpdateRunWithCompletion(ctx, runID, status, exitCode, errorMsg, metadata, captured)
	case observed != "" && ok:
		return updater.UpdateRunWithCompletion(ctx, runID, status, exitCode, errorMsg, metadata, observed)
	}
	return resolver.UpdateRun(ctx, runID, status, exitCode, errorMsg, metadata)
}

// RunOutcomeUpdater acknowledges the actual persisted terminal outcome, which
// may differ from a requested update after idempotency or work settlement.
type RunOutcomeUpdater interface {
	UpdateRunOutcome(context.Context, string, string, *int, *string, map[string]interface{}, string) (string, error)
}

func (r *IPCResolver) UpdateRunOutcome(ctx context.Context, runID, status string, exitCode *int, errorMsg *string, metadata map[string]interface{}, completedAt string) (string, error) {
	return r.updateRunOutcome(ctx, runID, status, exitCode, errorMsg, metadata, completedAt, true)
}

func (r *IPCResolver) updateRunOutcome(ctx context.Context, runID, status string, exitCode *int, errorMsg *string, metadata map[string]interface{}, completedAt string, confirm bool) (string, error) {
	reqURL := fmt.Sprintf("%s/api/v1/internal/runs/%s", r.baseURL, url.PathEscape(runID))
	payload := map[string]interface{}{"status": status}
	tries := 1
	if proof, ok := ctx.Value(hostChatProofKey{}).(*hostChatProof); ok && proof != nil {
		payload["host_chat_proof"] = proof
		if proof.Phase == "finish" {
			// Until this arrives the chat refuses every message. Repeating it
			// is safe: the first outcome of an attempt stays.
			tries = len(finishRetryDelays) + 1
		}
	}
	if completedAt != "" {
		payload["completed_at"] = completedAt
	}
	if exitCode != nil {
		payload["exit_code"] = *exitCode
	}
	if errorMsg != nil {
		payload["error_message"] = *errorMsg
	}
	if metadata != nil {
		payload["metadata"] = metadata
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("update run: marshal: %w", err)
	}
	var resp *http.Response
	for try := 1; ; try++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, reqURL, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("X-Internal-Token", r.internalToken)
		resp, err = r.httpClient.Do(httpReq)
		if (err == nil && resp.StatusCode < 500) || try >= tries || ctx.Err() != nil {
			if err != nil {
				return "", fmt.Errorf("update run: %w", err)
			}
			break
		}
		if err == nil {
			_ = resp.Body.Close()
		}
		select {
		case <-ctx.Done():
		case <-time.After(finishRetryDelays[try-1]):
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
		return "", fmt.Errorf("update run: server returned %d: %s", resp.StatusCode, respBody)
	}
	if !confirm {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("update run: unconfirmed HTTP status %d", resp.StatusCode)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if readErr != nil {
		return "", fmt.Errorf("read run outcome: %w", readErr)
	}
	if len(raw) > 8192 {
		return "", errors.New("run outcome exceeds limit")
	}
	var outcome struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &outcome); err != nil {
		return "", fmt.Errorf("decode run outcome: %w", err)
	}
	if outcome.ID != runID || outcome.Status == "" {
		return "", errors.New("run outcome identity/status missing or mismatched")
	}
	return outcome.Status, nil
}

// RecordCost forwards a completed run's CLI-reported token usage to the
// paymaster cost ledger (#1205), reusing the exact same internal endpoint
// (`POST /api/v1/internal/cost/record`) and wire format the in-container
// sidecar already posts to after intercepting an LLM-provider HTTP response
// (see internal/api/internal_cost.go's sidecarCostRecordRequest /
// handleSidecarCostRecord). CostUSD is deliberately omitted from the body —
// the handler derives it server-side via paymaster.Estimate from the token
// counts and the shared rate card, keeping every ledger row priced from the
// same source of truth regardless of which path wrote it.
func (r *IPCResolver) RecordCost(ctx context.Context, usage RunCostUsage) error {
	reqURL := fmt.Sprintf("%s/api/v1/internal/cost/record", r.baseURL)
	payload := map[string]interface{}{
		"workspace_id":  usage.WorkspaceID,
		"crew_id":       usage.CrewID,
		"agent_id":      usage.AgentID,
		"provider":      usage.Provider,
		"model":         usage.Model,
		"input_tokens":  usage.InputTokens,
		"output_tokens": usage.OutputTokens,
		"billing_mode":  "metered",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("record cost: marshal: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", r.internalToken)
	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("record cost: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8*1024))
		return fmt.Errorf("record cost: server returned %d: %s", resp.StatusCode, respBody)
	}
	return nil
}

// IncrementMessageCount increments the message count for a chat session.
func (r *IPCResolver) IncrementMessageCount(ctx context.Context, chatID string, delta int) error {
	reqURL := fmt.Sprintf("%s/api/v1/internal/chats/%s/message-count", r.baseURL, url.PathEscape(chatID))
	body, err := json.Marshal(map[string]int{"delta": delta})
	if err != nil {
		return fmt.Errorf("increment message count: marshal: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, reqURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", r.internalToken)
	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("increment message count: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("increment message count: server returned %d", resp.StatusCode)
	}
	return nil
}

// UpdateChatTitle updates the display title of a chat session.
func (r *IPCResolver) UpdateChatTitle(ctx context.Context, chatID, title string) error {
	reqURL := fmt.Sprintf("%s/api/v1/internal/chats/%s/title", r.baseURL, url.PathEscape(chatID))
	body, err := json.Marshal(map[string]string{"title": title})
	if err != nil {
		return fmt.Errorf("update chat title: marshal: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, reqURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("update chat title: create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Internal-Token", r.internalToken)
	resp, err := r.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("update chat title: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("update chat title: server returned %d", resp.StatusCode)
	}
	return nil
}

// ResolveChat resolves a chat ID to the full agent configuration via the internal API.
func (r *IPCResolver) ResolveChat(ctx context.Context, chatID string) (*ChatInfo, error) {
	// Plain multi-string concat — Go's compiler fuses this into a single
	// allocation sized to the total length. The previous fmt.Sprintf paid
	// for the format machinery on every chat message.
	resolveURL := r.baseURL + "/api/v1/internal/chats/" + url.PathEscape(chatID) + "/resolve"
	return r.resolve(ctx, resolveURL)
}

// ResolveHumanChat binds context materialization to the authenticated sender.
// The bridge obtains userID from the connection or server-owned queued message,
// never message metadata. Only the host's internal token can call this route.
func (r *IPCResolver) ResolveHumanChat(ctx context.Context, userID, chatID string) (*ChatInfo, error) {
	if userID == "" || chatID == "" {
		return nil, fmt.Errorf("human chat identity required")
	}
	resolveURL := r.baseURL + "/api/v1/internal/chats/" + url.PathEscape(chatID) + "/resolve-human?user_id=" + url.QueryEscape(userID)
	if receipt := chataudience.ReceiptFromContext(ctx); receipt != nil {
		raw, err := json.Marshal(receipt)
		if err != nil {
			return nil, err
		}
		resolveURL += "&receipt=" + base64.RawURLEncoding.EncodeToString(raw)
	} else if original := auth.OriginalCredentialFromContext(ctx); original != nil {
		if original.UserID != userID {
			return nil, fmt.Errorf("original credential identity mismatch")
		}
		raw, err := json.Marshal(original)
		if err != nil {
			return nil, err
		}
		resolveURL += "&source_credential=" + base64.RawURLEncoding.EncodeToString(raw)
	}
	info, err := r.resolve(ctx, resolveURL)
	if err != nil {
		return nil, err
	}
	if info.HumanAuthority == nil {
		return nil, fmt.Errorf("human authority receipt missing")
	}
	return info, nil
}

// ResolveAgent resolves an agent ID to its configuration via the internal API.
// When workspaceID is non-empty it is sent as ?workspace_id= so the server
// constrains the lookup to that tenant (404 on cross-tenant id).
func (r *IPCResolver) ResolveAgent(ctx context.Context, agentID, workspaceID string) (*ChatInfo, error) {
	return r.resolve(ctx, r.agentResolveURL(agentID, workspaceID, ""))
}

// ResolveAgentForPeerQuery is ResolveAgent for an agent-to-agent query. The
// query runs the agent without a sidecar path, so the server must know: it
// decides every key the agent's own runs keep in the sidecar for the queried
// agent's env, before decrypting it (SEALED refused, anything else refused
// under credentials.delivery_v2 or delivered with a warning and an audit row
// without it, unless an admin exception).
func (r *IPCResolver) ResolveAgentForPeerQuery(ctx context.Context, agentID, workspaceID string) (*ChatInfo, error) {
	return r.resolve(ctx, r.agentResolveURL(agentID, workspaceID, purposePeerQuery))
}

// purposePeerQuery is the resolve purpose of an agent-to-agent query
// (internal/api purposePeerQuery).
const purposePeerQuery = "peer_query"

// ResolveAgentForDelegation is ResolveAgent for a delegated sub-agent run
// (an assignment). It resolves exactly what ResolveAgent does; the purpose
// only labels the run's delivery audit rows (security review 6, finding 5).
func (r *IPCResolver) ResolveAgentForDelegation(ctx context.Context, agentID, workspaceID string) (*ChatInfo, error) {
	return r.resolve(ctx, r.agentResolveURL(agentID, workspaceID, purposeDelegation))
}

// purposeDelegation is the resolve purpose of a delegated sub-agent run
// (internal/api purposeDelegation).
const purposeDelegation = "delegation"

func (r *IPCResolver) agentResolveURL(agentID, workspaceID, purpose string) string {
	resolveURL := fmt.Sprintf("%s/api/v1/internal/agents/%s/resolve", r.baseURL, url.PathEscape(agentID))
	q := url.Values{}
	if workspaceID != "" {
		q.Set("workspace_id", workspaceID)
	}
	if purpose != "" {
		q.Set("purpose", purpose)
	}
	if len(q) > 0 {
		resolveURL += "?" + q.Encode()
	}
	return resolveURL
}

func (r *IPCResolver) resolve(ctx context.Context, resolveURL string) (*ChatInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resolveURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("X-Internal-Token", r.internalToken)

	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("resolve agent: %w", err)
	}
	defer resp.Body.Close()

	// Bound the read at 1 MiB: resolve responses are small JSON envelopes
	// (agent metadata + a credential list). A runaway peer must not OOM us.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		r.logger.Error("resolve failed", "url", resolveURL, "status", resp.StatusCode)
		return nil, &ResolveStatusError{Status: resp.StatusCode, Refusal: credentialRefusalFromBody(resp.StatusCode, body)}
	}

	var data chatResolveResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("decode resolve response: %w", err)
	}

	creds := make([]orchestrator.Credential, len(data.Credentials))
	for i, c := range data.Credentials {
		creds[i] = orchestrator.Credential{
			ID:              c.ID,
			EnvVarName:      c.EnvVar,
			PlainValue:      c.Value,
			Priority:        c.Priority,
			Type:            c.Type,
			OAuthPrimary:    c.OAuthPrimary,
			Provider:        c.Provider,
			BaseURL:         c.BaseURL,
			Headers:         c.Headers,
			Username:        c.Username,
			LeaseExpiresAt:  c.LeaseExpiresAt,
			AgentIDs:        c.AgentIDs,
			AgentGrants:     c.AgentGrants,
			GraceToken:      c.GraceToken,
			GraceExpiresAt:  c.GraceExpiresAt,
			GraceRotationID: c.GraceRotationID,
			SourceRevision:  c.SourceRevision,
			HandleOnly:      c.HandleOnly,

			Sensitivity:            c.Sensitivity,
			AgentDeliveryException: c.AgentDeliveryException,
		}
		for _, f := range c.Fields {
			creds[i].Fields = append(creds[i].Fields, orchestrator.CredentialField{
				Key: f.Key, EnvVar: f.EnvVar, Value: f.Value, IsSecret: f.IsSecret,
			})
		}
	}

	var crewMembers []orchestrator.CrewMember
	for _, m := range data.CrewMembers {
		cm := orchestrator.CrewMember{
			ID:            m.ID,
			Name:          m.Name,
			Slug:          m.Slug,
			RoleTitle:     m.RoleTitle,
			Description:   m.Description,
			Status:        m.Status,
			ChatID:        m.ChatID,
			MemoryEnabled: m.MemoryEnabled,
		}
		for _, ig := range m.Integrations {
			cm.Integrations = append(cm.Integrations, orchestrator.MemberIntegration{
				Name:       ig.Name,
				ServerName: ig.ServerName,
				Tools:      ig.Tools,
			})
		}
		crewMembers = append(crewMembers, cm)
	}

	var connectedCrews []orchestrator.ConnectedCrew
	for _, c := range data.ConnectedCrews {
		cc := orchestrator.ConnectedCrew{Name: c.Name, Slug: c.Slug, Direction: c.Direction}
		for _, a := range c.Agents {
			cc.Agents = append(cc.Agents, orchestrator.ConnectedAgent{
				Slug: a.Slug, RoleTitle: a.RoleTitle, IsLead: a.IsLead,
			})
		}
		connectedCrews = append(connectedCrews, cc)
	}

	networkMode := data.NetworkMode
	if networkMode == "" {
		networkMode = "free"
	}
	allowedDomains := data.AllowedDomains
	if allowedDomains == nil {
		allowedDomains = []string{}
	}

	var mcpServers []orchestrator.MCPServerConfig
	for _, s := range data.MCPServers {
		cfg := orchestrator.MCPServerConfig{
			ID: s.ID, Name: s.Name, DisplayName: s.DisplayName,
			Transport: s.Transport, Endpoint: s.Endpoint,
			Command: s.Command, Args: s.Args, Env: s.Env,
			DisabledTools: s.DisabledTools,
		}
		if s.CredToken != "" {
			header := s.CredHeader
			// For stdio servers, env_var_name takes precedence over header
			if s.Transport == "stdio" && s.EnvVarName != "" {
				header = s.EnvVarName
			}
			cfg.Credential = &orchestrator.MCPCredential{
				PlainValue: s.CredToken,
				Type:       s.CredType,
				Header:     header,

				CredentialID:           s.CredID,
				CredentialType:         s.CredCredentialType,
				Sensitivity:            s.CredSensitivity,
				HandleOnly:             s.CredHandleOnly,
				AgentDeliveryException: s.CredAgentDeliveryException,
			}
		}
		mcpServers = append(mcpServers, cfg)
	}

	// Extract containerEnv and postStartCommand from devcontainer_config so
	// they can flow into CrewConfig at container create time. Use a tolerant
	// local decode (not the full ParseBytes validator) so that future schema
	// changes — or fields added/removed by other writers — don't cause us to
	// silently drop runtime fields for already-saved crews. We only need two
	// fields here, so a minimal struct is the right level of coupling.
	var containerEnv map[string]string
	var rootPostStart []string
	if data.DevcontainerConfig != "" {
		var runtimeFields struct {
			ContainerEnv     map[string]string `json:"containerEnv"`
			PostStartCommand any               `json:"postStartCommand"`
		}
		if err := json.Unmarshal([]byte(data.DevcontainerConfig), &runtimeFields); err != nil {
			r.logger.Warn("failed to decode stored devcontainer_config for runtime fields",
				"error", err)
		} else {
			if len(runtimeFields.ContainerEnv) > 0 {
				containerEnv = runtimeFields.ContainerEnv
			}
			rootPostStart = devcontainer.NormalizeCommand(runtimeFields.PostStartCommand)
		}
	}

	// Parse cached_requirements — runtime requirements (privileged, capAdd,
	// mounts, containerEnv) bubbled up from the devcontainer features that
	// were installed at provision time. Without applying these at runtime,
	// features like DinD silently don't work: the feature installs fine,
	// but the container runs without privileged and without the docker.sock
	// mount that the feature requires. Parse failures are logged but
	// non-fatal — we fall back to "no extra requirements".
	var cachedReqs *devcontainer.AggregatedRequirements
	if data.CachedRequirements != "" {
		var req devcontainer.AggregatedRequirements
		if err := json.Unmarshal([]byte(data.CachedRequirements), &req); err != nil {
			r.logger.Warn("failed to parse cached_requirements JSON",
				"error", err)
		} else {
			cachedReqs = &req
			// Merge feature-declared containerEnv with devcontainer.json
			// root-level (already in containerEnv). Root-level wins, but
			// feature env should still reach the container for features
			// that rely on their own env (e.g. GOPATH).
			if len(req.ContainerEnv) > 0 {
				if containerEnv == nil {
					containerEnv = map[string]string{}
				}
				for k, v := range req.ContainerEnv {
					if _, exists := containerEnv[k]; !exists {
						containerEnv[k] = v
					}
				}
			}
		}
	}

	// #1380: fold the operator-declared top-level privilege controls
	// (privileged / init / capAdd / mounts) from devcontainer_config into the
	// effective runtime requirements. These are validated + gated at save time
	// (crews create/update), then HONOURED here — this is what makes the
	// Security-tab toggles actually reach the container's HostConfig instead of
	// being parsed-and-discarded. caps/mounts are re-filtered through the
	// allowlists inside ParseConfigSecurity (defense in depth against a
	// tampered stored blob); privileged/init are OR-ed onto the feature set.
	// The headless builder (internal/api/crew_runtime_config.go) folds the
	// same fragment through the same helper, so every start path agrees.
	if data.DevcontainerConfig != "" {
		cachedReqs = devcontainer.MergeConfigSecurity(cachedReqs, data.DevcontainerConfig)
	}

	return &ChatInfo{
		AskForms:              data.AskForms,
		AgentID:               data.AgentID,
		AgentSlug:             data.AgentSlug,
		AgentRole:             data.AgentRole,
		AgentStatus:           data.AgentStatus,
		CrewID:                data.CrewID,
		CrewSlug:              data.CrewSlug,
		ContainerID:           data.ContainerID,
		CLIAdapter:            data.CLIAdapter,
		LLMModel:              data.LLMModel,
		LLMProvider:           data.LLMProvider,
		SystemPrompt:          data.SystemPrompt,
		ToolProfile:           data.ToolProfile,
		Credentials:           creds,
		ExpiredLogins:         expiredLogins(data.ExpiredLogins),
		TimeoutSecs:           data.TimeoutSecs,
		WorkspaceID:           data.WorkspaceID,
		PreferredLanguage:     data.PreferredLanguage,
		MemoryEnabled:         data.MemoryEnabled,
		MemoryRevision:        data.MemoryRevision,
		CrewMembers:           crewMembers,
		ConnectedCrews:        connectedCrews,
		NetworkMode:           networkMode,
		AllowedDomains:        allowedDomains,
		AllowPrivateEndpoints: data.AllowPrivateEndpoints,
		PrivilegedAllowed:     data.PrivilegedAllowed,
		MemoryMB:              data.MemoryMB,
		CPUs:                  data.CPUs,
		TTLHours:              data.TTLHours,
		RuntimeImage:          data.RuntimeImage,
		CachedImage:           data.CachedImage,
		DevcontainerConfig:    data.DevcontainerConfig,
		MiseConfig:            data.MiseConfig,
		ServicesJSON:          data.ServicesJSON,
		ServiceEnvLookup:      serviceEnvLookup(data.ServiceEnv),
		ContainerEnv:          containerEnv,
		CachedRequirements:    cachedReqs,
		RootPostStart:         rootPostStart,
		MCPServers:            mcpServers,
		CrewMCPConfigJSON:     data.CrewMCPConfigJSON,
		AgentMCPConfigJSON:    data.AgentMCPConfigJSON,
		MCPConfigNotices:      data.MCPConfigNotices,
		InstalledSkills:       convertInstalledSkills(data.InstalledSkills),
		LocalModelBaseURL:     data.LocalModelBaseURL,
		LocalModelAPIKey:      data.LocalModelAPIKey,
		LocalModelHeaders:     data.LocalModelHeaders,
		LocalModelCredential:  data.LocalModelCredential.orchestratorCredential(),
		OpenedByUserID:        data.OpenedByUserID,
		RoleTitle:             data.RoleTitle,
		Visibility:            data.Visibility,
		HumanAuthority:        data.HumanAuthority,
		ApprovalMode:          data.ApprovalMode,
	}, nil
}

// convertInstalledSkills lifts the resolver's wire-format skills into the
// orchestrator's SkillBundle type. Empty slugs or content are dropped
// here so the writer doesn't have to re-check.
func convertInstalledSkills(in []installedSkillEntry) []orchestrator.SkillBundle {
	if len(in) == 0 {
		return nil
	}
	out := make([]orchestrator.SkillBundle, 0, len(in))
	for _, s := range in {
		if s.Slug == "" || s.Content == "" {
			continue
		}
		out = append(out, orchestrator.SkillBundle{
			Slug:    s.Slug,
			Vendor:  s.Vendor,
			Content: s.Content,
		})
	}
	return out
}

// ResolveStatusError is a resolve the host answered with a non-200 status.
type ResolveStatusError struct {
	Status int
	// Refusal is the host's credential delivery refusal ("credential delivery
	// refused: ..."), which names the refused credentials and never carries
	// a value. Empty for every other failure.
	Refusal string
}

func (e *ResolveStatusError) Error() string { return fmt.Sprintf("resolve returned %d", e.Status) }

// credentialDeliveryRefusalPrefix starts the host's 422 message when a run is
// refused before decryption (internal/api credentialDeliveryRefusedError).
const credentialDeliveryRefusalPrefix = "credential delivery refused: "

// credentialRefusalFromBody returns the refusal message of a 422 resolve
// answer, or "" when the body is anything else. The message is bounded so a
// misbehaving host cannot flood the chat.
func credentialRefusalFromBody(status int, body []byte) string {
	if status != http.StatusUnprocessableEntity {
		return ""
	}
	var env struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil || !strings.HasPrefix(env.Error, credentialDeliveryRefusalPrefix) {
		return ""
	}
	const maxRefusal = 2000
	msg := env.Error
	if len(msg) > maxRefusal {
		msg = msg[:maxRefusal] + "…"
	}
	return msg
}

// chatResolveFailureMessage is what the user sees when a chat cannot be
// resolved: the credential refusal when there is one, so the user learns
// which credential blocked the run, otherwise the generic message.
func chatResolveFailureMessage(err error) string {
	var status *ResolveStatusError
	if errors.As(err, &status) && status.Refusal != "" {
		return status.Refusal
	}
	return "failed to resolve chat"
}

// expiredLoginResponse is one entry of the resolve's expired_logins.
type expiredLoginResponse struct {
	CredentialID string `json:"credential_id"`
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	NeedsRelogin bool   `json:"needs_relogin"`
}

func expiredLogins(in []expiredLoginResponse) []orchestrator.ExpiredLogin {
	if len(in) == 0 {
		return nil
	}
	out := make([]orchestrator.ExpiredLogin, 0, len(in))
	for _, e := range in {
		out = append(out, orchestrator.ExpiredLogin{CredentialID: e.CredentialID, Name: e.Name, Provider: e.Provider, NeedsRelogin: e.NeedsRelogin})
	}
	return out
}
