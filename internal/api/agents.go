package api

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/policy"
	"github.com/crewship-ai/crewship/internal/ws"
)

// ScheduleUpdater is implemented by the scheduler to receive live schedule changes.
type ScheduleUpdater interface {
	UpdateSchedule(ctx context.Context, agentID, cronExpr, prompt string, enabled bool) error
}

// AgentHandler provides CRUD endpoints for managing AI agents within a workspace.

type AgentHandler struct {
	agentInboxEnabled func(string) bool
	db                *sql.DB
	// runStopper stops a deleted agent's live runs (server-wired). Nil in
	// tests and headless boots: the server's periodic pass still stops them.
	runStopper AgentRunStopper
	// provisioner rebuilds a crew whose image is not verified for a new
	// agent's adapter CLI (agents_adapter_rebuild.go). Nil = skip.
	provisioner     agentProvisionEnqueuer
	hub             *ws.Hub
	logger          *slog.Logger
	license         *license.License
	scheduleUpdater ScheduleUpdater
	journal         journal.Emitter
	// policyResolver gates the PR-D F5 ephemeral hire/rehire flow.
	// Nil-safe: the Hire handler falls back to the documented safe
	// default (guided → DecisionInboxApprove) when the router hasn't
	// wired one yet, so tests built with the legacy 2-arg
	// NewAgentHandler keep compiling.
	policyResolver *policy.Resolver
	// storagePath is the host filesystem root that bind-mounts crew file
	// storage (== cfg.Storage.BasePath). DeleteChat uses it to unlink a
	// chat's attachment blobs under <root>/<crewID>/<slug>/attachments/
	// <chatId>/ (#1148). Empty when unwired (legacy test routers): the
	// blob cleanup silently no-ops, matching every other storagePath
	// consumer in this package.
	storagePath string
}

// NewAgentHandler creates an AgentHandler with the given database and logger.

func NewAgentHandler(db *sql.DB, logger *slog.Logger) *AgentHandler {
	return &AgentHandler{db: db, logger: logger, journal: noopEmitter{}}
}

// SetHub attaches a WebSocket hub for broadcasting agent events to connected clients.

func (h *AgentHandler) SetHub(hub *ws.Hub) { h.hub = hub }

// SetJournal wires a journal emitter so per-agent skill assignment
// changes land in the workspace audit feed alongside the registry-level
// import/delete events the SkillHandler emits.
func (h *AgentHandler) SetJournal(j journal.Emitter) {
	if j == nil {
		h.journal = noopEmitter{}
		return
	}
	h.journal = j
}

func (h *AgentHandler) broadcastAgentEvent(eventType, workspaceID string, payload map[string]string) {
	broadcastWorkspaceEvent(h.hub, workspaceID, eventType, payload)
}

// SetLicense attaches the license for enforcing agent-per-crew limits.

func (h *AgentHandler) SetLicense(lic *license.License) { h.license = lic }

// SetScheduler attaches a ScheduleUpdater for live-updating agent cron schedules.
func (h *AgentHandler) SetScheduler(su ScheduleUpdater) { h.scheduleUpdater = su }

// SetPolicyResolver wires the shared per-crew autonomy resolver
// (PR-B F2) so the Hire / Rehire handlers can gate ephemeral spawn
// per the crew's autonomy_level. Nil is allowed — handlers fall
// back to the documented safe default (guided ⇒ inbox_approve)
// when the resolver isn't wired, which matches the v100 column
// default the DB ships with.
func (h *AgentHandler) SetPolicyResolver(r *policy.Resolver) { h.policyResolver = r }

// SetStoragePath wires the host storage root so DeleteChat can unlink a
// chat's attachment blobs (#1148). Empty is allowed — cleanup no-ops.
func (h *AgentHandler) SetStoragePath(path string) { h.storagePath = path }

// CrewsStatus returns lightweight agent counts by status for the toolbar.
//
// The "queued" field counts ASSIGNMENTS (not agents) currently in the
// QUEUED state — the per-crew admission queue introduced in PR #396
// (Phase 1B) can park dispatches when a crew's slot budget is
// saturated. Without surfacing this distinctly, queued dispatches
// were mis-counted as agents-in-error in the toolbar (because no
// underlying agent is in ERROR — the dispatcher simply hasn't
// claimed a slot yet).
//
// Agents and assignments are two different tables, and one
// assignment can target an agent that's otherwise IDLE, so the two
// counts are independent and reported as separate fields. The widget
// renders "X running, Y queued, Z idle" when Y > 0, hiding the
// queued segment entirely when nobody is queued so we don't spam
// "0 queued" on idle workspaces.
//
// On a server that pre-dates the QUEUED migration, the assignments
// table has no rows with status='QUEUED' so the count returns 0 —
// the field is present in the JSON shape but semantically inert.
// Old clients that don't read the field are unaffected.

func (h *AgentHandler) CrewsStatus(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT status, COUNT(*) FROM agents WHERE workspace_id = ? AND deleted_at IS NULL GROUP BY status`,
		workspaceID)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer rows.Close()

	result := struct {
		Total   int `json:"total"`
		Running int `json:"running"`
		Error   int `json:"error"`
		Idle    int `json:"idle"`
		Queued  int `json:"queued"`
	}{}
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			continue
		}
		result.Total += count
		switch status {
		case "RUNNING":
			result.Running += count
		case "ERROR":
			result.Error += count
		default:
			result.Idle += count
		}
	}

	// Queued assignments are a workspace-scoped, in-flight count.
	// Failure here is non-fatal: degrade to queued=0 rather than
	// 500-ing the whole toolbar — the rest of the payload is still
	// useful and the next poll cycle will re-attempt. Errors are
	// logged so a persistent issue surfaces in the engine log.
	var queued int
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM assignments WHERE workspace_id = ? AND status = 'QUEUED'`,
		workspaceID,
	).Scan(&queued); err != nil {
		if h.logger != nil {
			h.logger.Warn("crews-status: count queued assignments failed",
				"workspace_id", workspaceID, "error", err)
		}
	} else {
		result.Queued = queued
	}

	writeJSON(w, http.StatusOK, result)
}

// validAgentRoles lists all accepted agent_role values.
//
// COORDINATOR was a workspace-level cross-crew role. It was deprecated
// 2026-04-16 and removed from the accepted set in v0.1. The orchestrator
// branches that handled it remain in the codebase but are unreachable
// from the public API. v0.2 will replace cross-crew orchestration with a
// crew-to-crew handoff primitive.
var validAgentRoles = map[string]bool{
	"AGENT": true,
	"LEAD":  true,
}

// Bounds POST /api/v1/agents (agents_create.go) enforces on name and slug,
// in bytes of UTF-8 — the same unit len(string) counts elsewhere in this
// package. Named, and shared with agents_create.go, so a caller that must
// promise a lineup the create endpoint will accept — crew_ai.go's
// validateSuggestion — derives from the same numbers rather than restating
// them, the way validAgentRoles above is shared rather than duplicated.
// #2204, following #2200's role check for the same reason.
const (
	agentNameMinLen = 2
	agentNameMaxLen = 100
	agentSlugMinLen = 2
	agentSlugMaxLen = 50
)

var validLeadModes = map[string]bool{
	"active":  true,
	"passive": true,
}

// validCLIAdapters mirrors lib/validations.ts cli_adapter enum + the
// orchestrator's adapter registry (internal/orchestrator/cli_adapter.go init).
// Pre-fix: API endpoints accepted any string, allowing typos / schema-migration
// drift to silently land in DB and only fail at getAdapter() runtime dispatch.
var validCLIAdapters = map[string]bool{
	"CLAUDE_CODE":   true,
	"OPENCODE":      true,
	"CODEX_CLI":     true,
	"GEMINI_CLI":    true,
	"CURSOR_CLI":    true,
	"FACTORY_DROID": true,
}

// validLLMProviders mirrors lib/validations.ts llm_provider enum. CURSOR
// and FACTORY are first-class for credential routing (see validations.ts
// comment) — their CLI adapters auth via CURSOR_API_KEY / FACTORY_API_KEY
// rather than the underlying model provider's key.
var validLLMProviders = map[string]bool{
	"ANTHROPIC":       true,
	"OPENAI":          true,
	"GOOGLE":          true,
	"CURSOR":          true,
	"FACTORY":         true,
	"OLLAMA":          true,
	"OPENCODE":        true,
	"OPENCODE_GO":     true,
	"ZAI_CODING_PLAN": true,
	"AWS_BEDROCK":     true,
}

// validToolProfiles mirrors lib/validations.ts tool_profile enum.
// MESSAGING was retired in pre-beta hygiene (#261) — only the three
// profiles below are accepted; the orchestrator's gating in exec.go was
// updated to drop the MESSAGING branch at the same time.
var validToolProfiles = map[string]bool{
	"MINIMAL": true,
	"CODING":  true,
	"FULL":    true,
}

type agentCrewInfo struct {
	Name        string  `json:"name"`
	Slug        string  `json:"slug"`
	Color       *string `json:"color"`
	AvatarStyle *string `json:"avatar_style"`
}

type agentCounts struct {
	Skills      int `json:"skills"`
	Credentials int `json:"credentials"`
	Chats       int `json:"chats"`
}

type agentResponse struct {
	// CurrentUserCanShareFiles says whether the caller may share a chat file
	// with this agent's crew, by the same rule the upload applies. Only List
	// and Get answer it; a response without it claims nothing.
	CurrentUserCanShareFiles   *bool                             `json:"current_user_can_share_files,omitempty"`
	HumanInboxEnabled          bool                              `json:"human_inbox_enabled,omitempty"`
	CredentialReadiness        *agentCredentialReadinessResponse `json:"credential_readiness,omitempty"`
	RestrictedExecutionProfile string                            `json:"restricted_execution_profile"`
	ID                         string                            `json:"id"`
	CrewID                     *string                           `json:"crew_id"`
	WorkspaceID                string                            `json:"workspace_id"`
	Name                       string                            `json:"name"`
	Slug                       string                            `json:"slug"`
	Description                *string                           `json:"description"`
	RoleTitle                  *string                           `json:"role_title"`
	AgentRole                  string                            `json:"agent_role"`
	LeadMode                   *string                           `json:"lead_mode"`
	Status                     string                            `json:"status"`
	CLIAdapter                 string                            `json:"cli_adapter"`
	LLMProvider                *string                           `json:"llm_provider"`
	LLMModel                   *string                           `json:"llm_model"`
	// Deprecated: PR-Z Z.3 marked agents.system_prompt for removal.
	// PR-E replaces it with the PERSONA.md memory tier (per-agent with
	// crew-level default). New write paths should target PERSONA via the
	// F1 memory.write tool. Reads remain valid until PR-E migration.
	SystemPrompt *string `json:"system_prompt"`
	AvatarSeed   *string `json:"avatar_seed"`
	AvatarStyle  *string `json:"avatar_style"`
	// AvatarURL points at the stored render (#1297) when the agent has
	// one, and is null otherwise — null means "generate from the seed",
	// which is what every agent did before persistence existed. Carries a
	// content hash as ?v= so it can be cached immutably. Never the SVG
	// itself: inlining ~2.6 KB per agent would add ~500 KB to a
	// 200-agent roster response.
	AvatarURL       *string `json:"avatar_url"`
	TimeoutSeconds  int     `json:"timeout_seconds"`
	ToolProfile     string  `json:"tool_profile"`
	MemoryEnabled   bool    `json:"memory_enabled"`
	CLITools        *string `json:"cli_tools"`
	ScheduleCron    *string `json:"schedule_cron"`
	SchedulePrompt  *string `json:"schedule_prompt"`
	ScheduleEnabled bool    `json:"schedule_enabled"`
	ScheduleLastRun *string `json:"schedule_last_run"`
	ScheduleNextRun *string `json:"schedule_next_run"`
	// ScheduleArtifactAccess is "active" or "stopped": whether runs of this
	// schedule reach artifacts. ScheduleStoppedReason says why not. Both are
	// absent without a schedule, in lists, and where the workspace did not turn
	// agent access modes on.
	ScheduleArtifactAccess string `json:"schedule_artifact_access,omitempty"`
	ScheduleStoppedReason  string `json:"schedule_stopped_reason,omitempty"`
	// The same for runs started with the current webhook secret.
	WebhookArtifactAccess string `json:"webhook_artifact_access,omitempty"`
	WebhookStoppedReason  string `json:"webhook_stopped_reason,omitempty"`
	// WebhookRequireTimestamp opts this agent into mandatory timestamped
	// webhook signatures (#815); replayable body-only/plaintext deliveries are
	// then rejected 400.
	WebhookRequireTimestamp bool `json:"webhook_require_timestamp"`
	// WebhookSecretSet reports whether a webhook signing secret is
	// configured. The secret value itself is show-once (#999) — never
	// readable back; POST .../webhook-secret/rotate mints and returns a
	// new one exactly once. List and Get compute this boolean without
	// returning the secret. Pointer + omitempty keeps mutation responses
	// that do not load it from claiming a false "not configured".
	WebhookSecretSet *bool `json:"webhook_secret_set,omitempty"`
	// SuggestedPrompts is the agent's own chat suggestions, one per line
	// (PRD chat-as-a-primary-surface, Step 7). null when unconfigured, which
	// is the majority case and means "use the role packs" — the client falls
	// back in lib/agent-suggestions.ts. Present on the list response too,
	// because the chat page resolves its agent out of GET /agents by slug and
	// never fetches the detail.
	SuggestedPrompts *string `json:"suggested_prompts"`
	// AskForms is the agent's own questionnaires: a JSON array of form
	// definitions, canonical as stored (internal/askforms). null when
	// unconfigured, which is the majority case and means the agent offers
	// only its suggested questions. Present on the list response for the
	// same reason SuggestedPrompts is — the chat page resolves its agent out
	// of GET /agents by slug and never fetches the detail, and the composer
	// needs the definitions to open a form at all.
	AskForms      *string        `json:"ask_forms"`
	MCPConfigJSON *string        `json:"mcp_config_json,omitempty"`
	CreatedAt     string         `json:"created_at"`
	UpdatedAt     string         `json:"updated_at"`
	Crew          *agentCrewInfo `json:"crew"`
	Count         agentCounts    `json:"_count"`
	// PaysWith is the provider login this agent's model is paid with
	// (docs/prd/provider-logins.md §10.3): derived from the agent's resolved
	// credentials and its adapter's provider. Present on GET /agents/{id}
	// only — null when nothing in the delivery pays for the adapter.
	PaysWith *agentPaysWith `json:"pays_with"`
	// Patch M3 — surfaces the agent's creator to the UI. The
	// per-agent edit gate (canEditAgent) lets the user identified
	// here edit/delete the agent without workspace ADMIN role; the
	// AgentCard in the frontend renders an "Owner" badge so a team
	// scanning the list can answer "who maintains this one" without
	// diving into agent detail. Empty string when the agent predates
	// the v100 migration (legacy rows have NULL created_by_user_id);
	// the JSON `omitempty` keeps such responses untouched.
	CreatedByUserID string `json:"created_by_user_id,omitempty"`
	// PR-D F5 ephemeral lifecycle fields. Permanent agents serialize
	// ephemeral=false with the rest as null; the UI ghost path
	// keys off Ephemeral=true + ExpiredAt!=nil.
	Ephemeral    bool    `json:"ephemeral"`
	ExpiresAt    *string `json:"expires_at"`
	ExpiredAt    *string `json:"expired_at"`
	ParentLeadID *string `json:"parent_lead_id"`
	HireReason   *string `json:"hire_reason"`
}

// List returns all non-deleted agents in the workspace with their crew and count metadata.
// GET /api/v1/agents
