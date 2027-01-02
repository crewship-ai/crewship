package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/crewstart"
	"github.com/crewship-ai/crewship/internal/managedipc"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/providerlogin"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// validSlugRe gates every AgentSlug before it is interpolated into an
// in-container path (/crew/agents/<slug>, /output/<slug>, /secrets/<slug>,
// /workspace/<slug>), a tmux session name, or a shell command — see
// assembleSystemPrompt below, the one call site that checks it, ahead of
// every other use in this package. What it actually defends against is
// path traversal ("..", "/") and shell metacharacters; leading underscore
// is neither. The leading underscore is deliberately admitted so the
// onboarding setup crew/agent slugs (internal/api/onboarding_setup_crew.go:
// "_crewship-setup" / "_crewship-setup-guide") can run at all — that
// underscore is load-bearing there for a DIFFERENT reason: every slug a
// user can type is validated by api.validSlugFormat
// (`^[a-z0-9][a-z0-9_-]*$`) or produced by a generator that only emits
// [a-z0-9-], so a leading underscore cannot collide with a user's crew or
// agent slug, by construction, with no reservation list to keep in sync.
// Rejecting it here would silence that agent completely (#actual bug: every
// send failed with "invalid agent slug"), for a character this regex was
// never trying to keep out. path.Base is still checked separately below to
// close the traversal case outright, so widening the charset here does not
// weaken it.
var validSlugRe = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]*$`)

// AgentRunRequest describes everything needed to execute an agent run inside
// a container, including identity, credentials, prompts, and resource limits.
// ErrExecRefused is returned by RunAgent when the request's ExecGate refused
// the creation. No exec was created; nothing the agent could have done has
// happened. Callers that classify failures may treat it as before-agent.
var ErrExecRefused = errors.New("agent exec refused at the creation gate; no process was created")

type AgentRunRequest struct {
	// CapturedExit is called only with a validated protected capture timestamp.
	// It is not populated from model output and never grants terminal authority.
	CapturedExit func(completedAt string)
	// ObservedEnd is called once with the time RunAgent saw the process gone,
	// for a run without a protected capture. Without it the run's history ends
	// at its start.
	ObservedEnd func(endedAt string)

	// ObservedTerminalAfterStop reports that a cancelled observer raced a
	// non-signal terminal exit. Callers may settle the actual outcome under a
	// fresh bounded context; this does not authorize or report cancellation.
	ObservedTerminalAfterStop func()

	// InventoryAfter moves the post-run package inventory out of RunAgent: it
	// starts once the channel is closed, so a caller that still has to save the
	// agent's reply never waits for it. The caller must close the channel on
	// every path. Nil takes the inventory before RunAgent returns.
	InventoryAfter <-chan struct{}

	// OnContextReport receives what the composed context contains (history,
	// summarised older messages, token estimates) once the prompt is
	// assembled and before the CLI starts. Chat runs forward it to the
	// person (chat v5, B5). Nil means nobody listens.
	OnContextReport func(ContextReport)

	// RuntimeUse pins the concrete container acquired by the caller. RunAgent
	// retains its own handle, so callers may release theirs after RunAgent
	// returns even when a detached process still needs the container.
	RuntimeUse *provider.RuntimeUse
	// Set by RunAgent from provider inspection, never a caller's desired image.
	runtimeImageID string
	managedLaunch  *managedlaunch.Descriptor
	// ExecGate, when set, is asked SYNCHRONOUSLY immediately before the
	// agent's exec is created, and nothing external happens between its
	// answer and the creation. It is the authoritative "a process is about
	// to be requested" boundary: an error refuses the creation — no exec is
	// created, RunAgent returns ErrExecRefused wrapping it — and a nil answer
	// means the caller has durably recorded that a process was requested.
	//
	// It exists because telemetry is not a protocol. The exec.command journal
	// entry is emitted asynchronously and its failure is ignored, so "no
	// journal row" never meant "no creation was attempted"; a caller that
	// needs to know whether a process could exist needs to be told at the
	// boundary, not to look for evidence afterwards.
	ExecGate func(ctx context.Context) error
	// NoAdmissionWait is for synchronous child queries: the caller may hold
	// the capacity being requested. Return ErrAdmissionBusy rather than wait
	// on the parent. This does not bypass either admission limit.
	NoAdmissionWait bool

	// GridCraftMCPRead is set by the chat bridge after validating an attachment.
	GridCraftMCPRead bool `json:"-"`
	AgentID          string
	AgentSlug        string
	AgentRole        string // AGENT, LEAD
	CrewID           string
	CrewSlug         string
	ChatID           string
	// RunID names THIS ATTEMPT, and is the runtime identity every per-run
	// path is derived from: the tmux session, the args / env / script / FIFO
	// / exit files under /tmp, the wait-for channel, the scratch dir, and the
	// key RunState is persisted under. Same namespace as the journal's
	// trace_id — see internal/work/work.go and run_identity.go.
	//
	// ChatID is NOT a substitute and never was: the agent webhook used one
	// constant chat id per agent while permitting 8 concurrent runs of it,
	// and the peer-query / assignment paths reuse the CALLER's chat id, so
	// two live runs routinely shared one. Deriving runtime paths from the
	// agent slug (what the code did before E0) is worse still — every run of
	// that agent collided, and starting B killed A's tmux session outright.
	//
	// Every dispatch site passes the id it already minted for the journal.
	// Empty is filled in by ensureRunID (NewRunID) with a log line; it is
	// never silently derived from the slug.
	RunID       string
	MissionID   string // mission this run belongs to; threaded into every journal emit so Cartographer checkpoints can anchor on per-mission journal cursors.
	WorkspaceID string
	ContainerID string
	// DurableOutputDir enables the experimental detached capture transport for
	// this run. It must be an absolute, provisioned, instance-local persistent
	// parent directory. No production dispatch enables this until replay and
	// recovery ownership are wired. It is not accepted from user YAML/API.
	DurableOutputDir string
	// HostOutputDir selects the protected host capture transport. It is an
	// internal admission input, never a workload path or public request field.
	HostOutputDir   string
	durableDeadline time.Time
	CLIAdapter      string // CLAUDE_CODE, OPENCODE, CODEX_CLI, GEMINI_CLI, CURSOR_CLI, FACTORY_DROID
	LLMModel        string // optional model override (e.g. claude-haiku-4-5-20251001)
	// LLMProvider is the agent's configured provider (ANTHROPIC, OPENAI,
	// GOOGLE, OLLAMA, …). Used by the OPENCODE adapter to qualify a bare
	// model name into OpenCode's required "provider/model" form (#1007);
	// other adapters ignore it. Empty for dispatch paths that never set a
	// provider — the adapter then passes the model through unchanged.
	LLMProvider  string
	SystemPrompt string
	UserMessage  string
	// Attachments are the files the person attached to THIS turn, verified
	// against the chat's stored attachment rows by the caller. Their paths
	// are already named in UserMessage (lib/attachment-message.ts); adapters
	// whose CLI takes files natively also pass them as arguments (B8): Codex
	// `--image` for images, OpenCode `--file` within its size limit, Claude
	// Code image and PDF content blocks over stdin (claude_attachments.go).
	// Whatever a CLI cannot take natively it reads through its own tools.
	Attachments []RunAttachment
	// claudeBlocks are the attachments read for Claude Code's stdin message
	// (loadClaudeAttachmentBlocks); host-only, never from JSON.
	claudeBlocks []claudeContentBlock
	// StreamReasoning asks runtimes that stream reasoning only behind a flag
	// (OpenCode --thinking) to do so. Off keeps the pre-v5 command line.
	StreamReasoning bool
	ToolProfile     string // MINIMAL, CODING, FULL
	Credentials     []Credential
	// ExpiredLogins: provider logins the server left out of Credentials
	// because their access token expired and could not be renewed. A run
	// with no model credential left is refused with a re-login message.
	ExpiredLogins []ExpiredLogin
	TimeoutSecs   int
	// InteractiveChat identifies a user turn. Background runs can also have a ChatID.
	InteractiveChat bool `json:"-"`
	// MaxTurns caps the agent's turns when positive. Routine steps set RoutineMaxTurns.
	MaxTurns       int
	MemoryEnabled  bool
	MemoryRevision int64
	CrewMembers    []CrewMember // Populated by bridge for LEAD agents
	// ConnectedCrews lists the crews this crew is linked to, for LEAD agents.
	// Without it a link is invisible to the model: it cannot learn another
	// crew is reachable, so it refuses the work or guesses a crew-local
	// endpoint and reports the crew as unreachable.
	ConnectedCrews []ConnectedCrew
	SkipSidecar    bool // Reuse the existing crew sidecar without starting/restarting it.
	// sidecarActive is set by ensureSidecar after the instance-level switch and
	// peer-reuse decision have been applied. Adapter command builders use it to
	// emit provider-specific routing only when the loopback proxy really exists.
	sidecarActive bool
	// runEnv is the environment the run receives, set by the preflight before it
	// writes the MCP configuration.
	runEnv []string
	// runtimeNetworkKnown records policy from the retained container reservation.
	// Request fields alone cannot grant Codex shell network access.
	runtimeNetworkKnown bool
	// sidecarHealthy is set by ensureSidecar once THIS run has confirmed a
	// healthy crew sidecar: settleSidecar returned nil, or the Bedrock peer
	// branch's checkSidecar passed. The MCP writers then advertise the memory
	// tools on that answer instead of probing /health again (one exec plus a
	// forced preflight flush). A Bedrock peer query is a SkipSidecar worker
	// too, and sets it through that check. Every other (non-Bedrock)
	// SkipSidecar worker, and a run with the sidecar switched off, never sets
	// it and keeps the live probe, because its run confirmed nothing.
	sidecarHealthy bool
	// A healthy shared sidecar can have been started by an agent with memory off.
	sidecarMemoryUnavailable bool
	ApprovalMode             string // "none" | "async" | "sync" — drives Harbor Master gate in RunAgent
	SkipConvHistory          bool   // When true, skip injecting conversation history (used by assignment sub-agents)
	// SuppressSessionStream opts this run OUT of the automatic publication of
	// its events on `session:{ChatID}` (see session_stream.go). Two callers set
	// it, both because the frames are already accounted for: the WebSocket send
	// path, where ws.Client records the whole turn itself, and delegated/peer
	// sub-agent runs, whose output belongs to the parent's turn rather than to
	// a turn of their own. Default false — a new dispatch path is watchable by
	// construction, which is the point of #1823.
	SuppressSessionStream bool
	// RecordToolSpans journals this run's tool calls (see ChatSpanRecorder).
	// The chat bridge and routine steps install their own recorder instead.
	RecordToolSpans bool
	// RequireCompleteChatOutput protects the durable transcript owned by the chat bridge.
	RequireCompleteChatOutput bool
	// RecordChatAudit stores bounded, credential-redacted capture under the caller's chat and run.
	// Privacy-restricted runs pass an omitted status and no content.
	RecordChatAudit      func(context.Context, string, []byte) error
	strictContentPrivacy bool // Host-only; JSON cannot create or clear this policy.
	withoutMemory        bool // Host-only: no memory read, no memory tools (WithoutMemory).
	agentMemory          bool // Host-only: the agent has memory on, whatever this run may use.
	memoryOnRequest      bool // Host-only: told to save only what a person asks for (savesMemoryOnRequest).
	mooringDocumentTools bool // Host-only actual D1 task: fixed MCP surface, no builtin tools.
	nativeCraftTools     bool // Host-only confirmed whole-native-document task.
	craftAgentTools      bool // With nativeCraftTools: the document's own tools (craft_call).
	// mcpGatewayV1 and credDeliveryV2 are the credentials-v2 rollout flags
	// (config.CredentialsConfig), stamped from the orchestrator in runAgent.
	// Host-only: a request body can neither set nor clear them.
	mcpGatewayV1   bool
	credDeliveryV2 bool
	// credWrites, when set, records every decision of the credential write
	// gate (credential_write_gate.go). The run's preflight attaches one to a
	// dry run of every writer, so the refusals that fail the run come from the
	// writers themselves and not from a second copy of their selection rules.
	credWrites            *credWriteLog
	NetworkMode           string            // "free" (default) or "restricted" — crew-level network policy
	AllowedDomains        []string          // Extra allowed domains for restricted mode
	AllowPrivateEndpoints bool              // #961: crew opted in to reach a private/LAN model endpoint (RFC1918/loopback). Link-local/metadata stay blocked regardless.
	LocalModelBaseURL     string            // OpenAI-compatible local model endpoint; resolved from an ENDPOINT_URL credential by the chat resolver (#955), with the CREWSHIP_LOCAL_MODEL_BASE_URL env as a deprecated fallback applied in RunAgent. Empty = local models disabled.
	LocalModelAPIKey      string            // Optional bearer token for an authenticated local endpoint (#961). On the sidecar-routed path it is NOT emitted at all — options.apiKey carries a dummy and the real key is held by the sidecar's CredStore. On the direct path it is inlined into OPENCODE_CONFIG_CONTENT, which IS an agent env var, so the key is visible in the container. See localModelConfigEnv.
	LocalModelHeaders     map[string]string // Optional custom headers for the local endpoint (#961); injected into OPENCODE_CONFIG_CONTENT options.headers.
	// LocalModelCredential is the delivery metadata (no value) of the
	// ENDPOINT_URL credential LocalModelAPIKey/LocalModelHeaders came from, so
	// the write gate decides the inlined key like any other credential
	// (security review 3, finding 6). Nil for an API tier that predates it,
	// which the gate decides as an unclassified credential.
	LocalModelCredential *Credential
	MemoryMB             int
	CPUs                 float64
	TTLHours             int
	MCPServers           []MCPServerConfig // Resolved MCP server configs for this agent
	CrewMCPConfigJSON    string            // Raw crew .mcp.json (merged with agent's at runtime)
	AgentMCPConfigJSON   string            // Raw agent .mcp.json additions
	MCPConfigNotices     []string          // What the user should know about the MCP servers of this run
	PreferredLanguage    string            // Workspace language (e.g. "Czech", "English")
	Skills               []SkillBundle     // Installed skills, written to per-CLI discovery paths in addition to the [SKILLS AVAILABLE] system-prompt block

	// PR-E F6 — PERSONA + per-user peer card injection. RoleTitle
	// seeds the DefaultPersona fallback when both PERSONA layers
	// are empty so the system prompt always has at least a one-line
	// role identifier. OpenedByUserID is the chat opener (chats.
	// created_by); empty for non-chat runs (routine dispatch,
	// system jobs), in which case no peer card is injected.
	RoleTitle      string
	OpenedByUserID string
	ChatVisibility string // group conversations never receive a personal opener profile
	// ChatFileCount is how many files of this private chat the run can list
	// with `crewship agent attachment list` (chatbridge counts them). >0 adds
	// one line naming the count and the command to the session context; no
	// name or content of any file. Host-only.
	ChatFileCount int `json:"-"`
	// OpenDocumentLine is the one line chatbridge builds about the chat
	// document the person had open beside the chat when they sent the
	// message (P1b): verified, pinned to the message, read-only. Added to the
	// session context, never to the cached system prompt. Host-only.
	OpenDocumentLine string `json:"-"`

	// Creator attribution ([4], #810). Captured on missions (v129:
	// author_agent_id / created_by_user_id) but never threaded into the
	// run, so run + journal showed the executor, not the reporter.
	// Exactly one is typically set: CreatedByUserID for a human-authored
	// mission (public API), AuthorAgentID for an agent-authored one
	// (sidecar tool-call). Both empty for chat/system runs with no
	// distinct reporter. Plain strings (no FK) so attribution survives
	// the referenced actor being deleted, mirroring the v129 columns.
	CreatedByUserID string
	AuthorAgentID   string

	// OnExecStarted, when set, is invoked the moment the agent's own CLI
	// exec is created (internal/orchestrator/orchestrator_run.go, right
	// after the container.Exec that runs BuildCLICommand's argv) — before
	// any output has streamed. execID is ExecResult.ExecID.
	//
	// This is the one hook a caller needs to persist "which exec is this
	// run's live process" onto its own run row (PRD-ISSUES-AND-ROUTINES-2026
	// §10.3 Tier 2, work package B7): Tier 2 hard termination discovers a
	// pid from an exec id via provider.ExecPIDProvider, so a stop requested
	// before this fires would have nothing to signal yet. Deliberately a
	// plain callback rather than a new AgentEvent type on the handler
	// stream — that stream reaches the chat UI, and "an exec started" is
	// not something a user should see as a turn event. nil is the default
	// and a legitimate choice: it just means this run's exec id is never
	// persisted anywhere, exactly like every run before B7.
	//
	// Called synchronously on the run goroutine, so it must not block; a
	// caller wanting a DB write should keep it fire-and-forget internally
	// (best-effort, like the journal emits alongside it) rather than making
	// this run wait on it.
	OnExecStarted func(execID string)

	// OnExecTerminal reports an inspected process exit, including a confirmed
	// stop, never an inferred status from an error or an observation timeout.
	OnExecTerminal func(exitCode int)

	// MemoryBinding is the seam the memory Ledger Store.Write plugs into
	// (dev3 spec). Declared here so the one request-builder carries it and
	// the two specs don't diverge on the field-set; the Ledger schema +
	// Store.Write wiring land in dev3's separate PR and must be reconciled
	// before either ships. Not consumed by the orchestrator yet.
	MemoryBinding MemoryBinding

	// ArtifactRunCapability is the capability crewshipd minted for a run
	// without a human after recording it (internal/artifactrun, #5339). It is
	// handed to the crew sidecar in this run's preflight, before the agent
	// starts, and never enters the agent's environment. Host-only: JSON can
	// neither set nor read it. Empty for every other run.
	ArtifactRunCapability string `json:"-"`
}

// MemoryBinding scopes an agent run's durable memory writes for the memory
// Ledger (dev3 spec). AgentSlug is the write scope and MUST be non-empty
// when Enabled. Carried by AgentRunRequest so every dispatch path advertises
// the same binding; the Store.Write implementation is out of scope for #810.
type MemoryBinding struct {
	Enabled   bool
	AgentSlug string // write scope — MUST be non-empty when Enabled
	Tier      string
	Profile   string
}

// SkillBundle is a single agent-installed skill rendered as a SKILL.md
// file ready for materialisation into a CLI-specific discovery path
// (.claude/skills/, .agents/skills/, .cursor/rules/, etc.). Slug becomes
// the folder/filename; Content is the full SKILL.md text including
// frontmatter — already reconstructed by the resolver since we don't
// keep raw frontmatter in the DB. Vendor is informational; per-CLI
// writers don't currently namespace by vendor (would diverge from
// upstream tooling that walks flat slugs).
type SkillBundle struct {
	Slug    string
	Vendor  string
	Content string
}

// MCPServerConfig is a resolved MCP server ready for sidecar injection.
type MCPServerConfig struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	DisplayName string            `json:"display_name"`
	Transport   string            `json:"transport"`
	Endpoint    string            `json:"endpoint,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Credential  *MCPCredential    `json:"credential,omitempty"`
	// DisabledTools are the server's switched-off mcp_tool_bindings; the
	// sidecar MCP gateway refuses them (#2178).
	DisabledTools []string `json:"disabled_tools,omitempty"`
}

// MCPCredential holds a decrypted credential for MCP server authentication.
type MCPCredential struct {
	PlainValue string `json:"token"`
	Type       string `json:"type"` // "bearer", "api_key", "basic"
	Header     string `json:"header,omitempty"`
	// Delivery metadata for creddelivery.Decide (credentials v2). Readable
	// without the key; empty for a resolver that predates them, which Decide
	// treats as an unclassified, non-SEALED credential without an exception.
	CredentialID           string `json:"credential_id,omitempty"`
	CredentialType         string `json:"credential_type,omitempty"` // credentials.type
	Sensitivity            string `json:"sensitivity,omitempty"`
	HandleOnly             bool   `json:"handle_only,omitempty"`
	AgentDeliveryException bool   `json:"agent_delivery_exception,omitempty"`
}

// Credential holds a decrypted credential ready for injection into a container
// environment, with priority ordering for failover selection.
type Credential struct {
	SourceRevision string `json:"source_revision,omitempty"`
	ID             string `json:"id,omitempty"`
	EnvVarName     string `json:"env_var"`
	PlainValue     string `json:"value"`
	// brokeredValue is the real GitHub token when PlainValue is a placeholder
	// (github_broker.go). Only the sidecar payload and the scrubber read it.
	brokeredValue string
	Priority      int `json:"priority"`
	// Type is one of: AI_CLI_TOKEN, API_KEY, CLI_TOKEN, SECRET, OAUTH2,
	// USERPASS, SSH_KEY, CERTIFICATE, GENERIC_SECRET, ENDPOINT_URL. See
	// internal/api/credentials_types.go for the closed enum.
	Type string `json:"type,omitempty"`
	// OAuthPrimary is set only by the trusted grant/binding resolver for the
	// stored OAUTH2 access token. MCP client parts and synthetic token entries
	// share the type but must not acquire generic process-env delivery.
	OAuthPrimary bool `json:"oauth_primary,omitempty"`
	// Provider is credentials.provider as delivered by the API tier: the
	// service label, UPPERCASE, equal to llmroute.Spec.ID for a routable LLM
	// provider and free-form ("GITHUB", "NONE", "") for everything else.
	//
	// It exists because a credential's agent-facing env-var name is not a
	// reliable provider identity — OPENROUTER_API_KEY names no arm of
	// credTypeToProvider's switch, so before this field an OpenRouter
	// credential stored perfectly was dropped on the way to the sidecar. It is
	// consulted ONLY when that switch declines; see credTypeToProvider.
	Provider string `json:"provider,omitempty"`
	// BaseURL and Headers carry the upstream for a provider whose endpoint is
	// part of the credential rather than a constant (llmroute
	// UpstreamFromCredential — OPENAI_COMPAT). Empty for every other
	// credential. PlainValue holds the bare token in that case, never the
	// stored {baseURL,apiKey,headers} object.
	BaseURL string            `json:"base_url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// Username is the cleartext identifier half of a USERPASS credential
	// (e.g. "user@gmail.com"). Empty for all other types. Kept separate
	// from PlainValue so the env-var pair X_USERNAME / X_PASSWORD can
	// be emitted at mount time without re-parsing a JSON blob.
	Username string `json:"username,omitempty"`
	// HandleOnly (#2376): PlainValue is deliberately empty — the API tier
	// never decrypted it — and every env/file/MCP delivery path already
	// treats an empty value as "not delivered". Carried so a run can tell a
	// withheld credential from a missing one in its own logs.
	HandleOnly bool `json:"handle_only,omitempty"`
	// Sensitivity is credentials.sensitivity and AgentDeliveryException is
	// credentials.agent_delivery = 'exception' (an admin approved plaintext
	// delivery to the agent). Both feed creddelivery.Decide; empty/false for a
	// resolver that predates credentials v2.
	Sensitivity            string `json:"sensitivity,omitempty"`
	AgentDeliveryException bool   `json:"agent_delivery_exception,omitempty"`
	// LeaseExpiresAt is the delivering agent_credentials grant's credential-lease
	// deadline in RFC3339 UTC, empty for a standing grant (#1373). Passed through
	// to the sidecar boot payload so the crew's CredStore can refuse and then
	// evict the credential once its lease lapses — the server-side gates only
	// cover the moment of delivery, not the container's whole lifetime.
	LeaseExpiresAt string `json:"lease_expires_at,omitempty"`
	// AgentIDs is the set of crew members this credential is granted to (#2052),
	// EMPTY meaning crew-wide — a credential linked to the crew, or bound at
	// crew/workspace scope, which every member of the crew receives.
	//
	// It exists for the sidecar's CredStore, which is crew-wide by construction
	// (one sidecar per crew container) and until #2052 answered "which
	// credential for this provider?" with a round-robin counter and nothing
	// about the caller. That decided whose key paid; for OPENAI_COMPAT, whose
	// upstream comes FROM the credential, it also decided which gateway received
	// the prompt.
	//
	// The set is computed per CREDENTIAL by the API tier — the grantees within
	// the agent's own crew — not "the agent this delivery is for". The
	// difference is load-bearing: the latter would put a different value in
	// every member's boot payload, move sidecarConfigFingerprint on every
	// alternation, and restart the shared sidecar each time (the thrash #1160
	// removed). See internal/api/credential_delivery.go.
	AgentIDs []string `json:"agent_ids,omitempty"`
	// AgentGrants is the authoritative per-agent lease map. Nil is legacy;
	// an empty non-nil map denies everyone and must survive JSON serialization.
	AgentGrants map[string]string `json:"agent_grants,omitzero"`
	// GraceToken is the credential's PREVIOUS value while a rotation's grace
	// window is open (#1882), GraceExpiresAt that window's end (RFC3339 UTC)
	// and GraceRotationID the rotation it came from. Delivered to the sidecar
	// CredStore beside PlainValue and nowhere else — never an env var, never
	// a file — so the proxy can replay a request once with it after the
	// upstream answers 401 to PlainValue. Empty for every credential with no
	// open rotation.
	GraceToken      string `json:"grace_token,omitempty"`
	GraceExpiresAt  string `json:"grace_expires_at,omitempty"`
	GraceRotationID string `json:"grace_rotation_id,omitempty"`
	// Fields are the credential's additional named parts (PRD-CREDENTIALS-V2
	// §2.2): AWS = access key id + secret + region, a service account = blob +
	// filename. Nil for every credential that has none, which is the shape the
	// entire install base is in.
	//
	// A sub-list rather than N sibling Credential entries, deliberately. A
	// synthetic sibling would inherit Type and then be treated as a credential
	// in its own right by everything that scans this slice: the OAuth-token
	// selector would pick a part's value as the agent's session, the USERPASS
	// layout would demand a username the part does not have, and the sidecar
	// CredStore's provider mapping would register an AWS region as an Anthropic
	// API key. Keeping the parts subordinate means only code that has been
	// taught about them can see them.
	Fields []CredentialField `json:"fields,omitempty"`
}

// CredentialField is one named part of a multi-part credential, resolved to
// cleartext and already named by the API tier (<SLOT>_<KEY UPCASED>, checked
// against every other name in the delivery — see
// internal/api/credential_field_delivery.go). Nothing in this package derives
// or rewrites the name; it is the delivery contract, not a suggestion.
type CredentialField struct {
	// Key is the part's name in credential_fields (lower_snake_case). It is
	// how a delivery step that renders a file from a credential's parts —
	// the Codex auth.json from a PROVIDER_LOGIN's id_token and account_id
	// (codex_auth_file.go) — finds the part it needs; EnvVar is derived from
	// the slot and cannot be matched on. Empty on payloads from an API tier
	// that predates it, which only means no file can be rendered from them.
	Key    string `json:"key,omitempty"`
	EnvVar string `json:"env_var"`
	Value  string `json:"value"`
	// IsSecret says whether this part is credential material (encrypted at
	// rest) or an identifier (cleartext at rest — region, account id, host).
	// It is the flag every isolation decision keys off: a secret part follows
	// its credential's channel exactly, an identifier is delivered as an env
	// var regardless, because no channel here can carry an identifier for us.
	IsSecret bool `json:"is_secret"`
}

// part returns the value of the credential's part named key, or "" when it
// has none. Parts are keyed by name, never by their delivered variable.
func (c Credential) part(key string) string {
	for _, f := range c.Fields {
		if f.Key == key {
			return f.Value
		}
	}
	return ""
}

// isProviderLogin reports whether this is a PROVIDER_LOGIN row (PRD
// provider-logins §10.2) — a seat that pays for a model, delivered as a
// derivative (an env var or a rendered file) and never as its parts.
func (c Credential) isProviderLogin() bool { return c.Type == providerlogin.Type }

// loginMode is the PROVIDER_LOGIN's mode part, defaulting to subscription:
// the API tier always stores the part, so a missing one is a hand-edited
// row, and a seat is the safer reading — an api_key reading would put a JWT
// into the sidecar CredStore as a bearer.
func (c Credential) loginMode() string {
	if m := c.part(providerlogin.PartMode); m != "" {
		return m
	}
	return providerlogin.ModeSubscription
}

// RunState tracks the runtime state of an active agent run, persisted in the
// state provider for crash recovery.
type RunState struct {
	// MemoryAllowed is an upper bound persisted before launch. Older records grant nothing.
	MemoryAllowed  bool  `json:"memory_allowed,omitempty"`
	MemoryRevision int64 `json:"memory_revision,omitempty"`
	// Non-nil marks a replay-capable transport. Process absence alone must not
	// terminalize it before its retained output/result has been reconciled.
	Output        *RunOutputState           `json:"output,omitempty"`
	ManagedLaunch *managedlaunch.Descriptor `json:"managed_launch,omitempty"`
	// WorkspaceID preserves the original history scope even without run.started.
	WorkspaceID string `json:"workspace_id,omitempty"`
	CrewID      string `json:"crew_id,omitempty"`
	MissionID   string `json:"mission_id,omitempty"`
	// RuntimeImageID is source-image evidence, not the mutable filesystem or
	// proof of the binary eventually selected by PATH. Empty means unknown.
	RuntimeImageID string    `json:"runtime_image_id,omitempty"`
	ID             string    `json:"id"`
	AgentID        string    `json:"agent_id"`
	ChatID         string    `json:"chat_id"`
	Status         string    `json:"status"`
	StartedAt      time.Time `json:"started_at"`
	ContainerID    string    `json:"container_id"`
	ExecID         string    `json:"exec_id"`
	// AgentSlug names the run's tmux session together with ID. Recorded so a
	// run outliving its server process can still be stopped by location
	// after the agent row's slug was released for reuse.
	AgentSlug    string    `json:"agent_slug,omitempty"`
	LastActivity time.Time `json:"last_activity"`
	CredentialID string    `json:"credential_id,omitempty"`
	// StopJournalPending is a durable outbox for confirmed stops without a
	// process-local completion owner. The server drains it without overriding
	// work-owned outcomes or already terminal journal entries.
	StopJournalPending bool `json:"stop_journal_pending,omitempty"`
	// StopOrigin distinguishes detected absence from an explicit user stop.
	StopOrigin string `json:"stop_origin,omitempty"`
	// CommandMayFinish: the agent was stopped, a command it had started was not.
	CommandMayFinish bool `json:"command_may_finish,omitempty"`
	// StopRequest is the last stop a person asked for while the run was live.
	StopRequest *RunStopRequest `json:"stop_request,omitempty"`
	// StartingExecID names the process the runtime was asked to start, until the
	// start is confirmed. A server that finds it knows that the process may still
	// appear, see startRuledOut. StartRuledOut: the runtime has excluded that.
	StartingExecID string `json:"starting_exec_id,omitempty"`
	StartRuledOut  bool   `json:"start_ruled_out,omitempty"`
	// StartReleased: that start is over for good, so a restart does not hold the
	// agent for it again. How the run ended, and its stop, are told elsewhere.
	StartReleased bool `json:"start_released,omitempty"`
	// NoTimeLimit: the run was started without a time limit, so only evidence
	// that it still works can tell a later server how long it counts.
	NoTimeLimit bool `json:"no_time_limit,omitempty"`
}

type RunOutputState struct {
	Acknowledged bool            `json:"acknowledged,omitempty"`
	Collected    bool            `json:"collected,omitempty"`
	Endpoint     string          `json:"endpoint,omitempty"`
	Version      int             `json:"version"`
	Directory    string          `json:"directory"`
	Deadline     time.Time       `json:"deadline"`
	Adapter      string          `json:"adapter"`
	Authority    json.RawMessage `json:"authority,omitempty"`
	// RetainedResult is observed terminal evidence, not acknowledgement of
	// output projection. Status cannot become successful until replay commits.
	RetainedResult *runoutput.Snapshot `json:"retained_result,omitempty"`
	// Unprojected records why an ended retained run was settled without its
	// output: its ownership could never be verified. It is not a projection
	// acknowledgement, and the output is never replayed after it is set.
	Unprojected string `json:"unprojected,omitempty"`
	// Secrets lets recovery prove that it can mask every secret of the run.
	Secrets *RunSecretProof `json:"secrets,omitempty"`
}

// AgentEvent is a streaming event emitted during an agent run, such as text
// output, tool calls, thinking steps, or completion signals.
type AgentEvent struct {
	// Host-only payer decision. CLI metadata cannot suppress metered billing.
	subscriptionUsage bool
	Type              string    `json:"type"`
	Content           string    `json:"content"`
	Metadata          any       `json:"metadata,omitempty"`
	Timestamp         time.Time `json:"ts"`
}

// EventHandler is a callback that receives streaming events during an agent run.
type EventHandler func(event AgentEvent)

// crewState tracks per-crew runtime state (activity, TTL, container).
//
// holds refcounts the in-container occupants that must keep the container up
// regardless of how long ago the last activity was: a running `type: script`
// step, an attached terminal, an in-flight agent run. It is the same
// refcount shape as secretsHolds (secrets_cleanup.go) and it fails the same
// way on purpose — a leaked hold leaves the container running, which is
// exactly the pre-#1662 behaviour, whereas a missed hold kills live work.
type crewState struct {
	lastActivity time.Time
	ttl          time.Duration
	containerID  string
	holds        int
}

// CrewRuntimeActivity is the reaper's view of one crew, exposed so the wake
// paths that register a container can assert they did (and so a future status
// endpoint can report why a container is still up).
type CrewRuntimeActivity struct {
	ContainerID  string
	TTLHours     int
	LastActivity time.Time
	Holds        int
}

// CrewTTLResolver returns the effective container TTL in hours for every crew
// the instance knows about, keyed by crew id. 0 means "never stop"; a crew
// absent from the map is unknown and is never reaped.
//
// This exists because the TTL must not live in process memory. It used to:
// refreshActivity took ttlHours off whatever run happened to arrive, and
// routes_agent.go reads that value straight off the HTTP body with a default
// of 0 — so any run that didn't mention a TTL erased the one that had been
// registered. Reading the crews table once per sweep (a single SELECT every
// five minutes) makes the row authoritative, removes the clobber entirely,
// and lets a TTL edit take effect on the next tick rather than the next
// daemon restart.
type CrewTTLResolver func(ctx context.Context) map[string]int

// ContainerBusyProbe reports whether something outside this package still
// needs the crew container — today, a live port exposure whose reverse-proxy
// entry points at it. Injected rather than polled: the port-exposure registry
// is an in-memory map that rehydrates from the DB at boot, so asking it is a
// lookup, and unlike a hold it survives the restart that drops every hold.
type ContainerBusyProbe func(ctx context.Context, crewID, containerID string) bool

// Orchestrator manages agent execution lifecycle: building CLI commands,
// running them inside containers, streaming output, handling credential
// failover, and managing container TTLs.
// StatsRegisterFunc is an optional callback that the Orchestrator invokes
// whenever it creates or reuses a crew container. Wired from server.go to
// StatsCollector.Register so the dashboard's live resource tile can stream
// container.stats events regardless of whether the container was created
// via the direct-run path (server/routes.go handleAgentStart) or the
// mission-orchestration path (this file's GetOrCreateContainer).
type StatsRegisterFunc func(containerID, crewID, workspaceID string)

type Orchestrator struct {
	// sidecarEgress holds, per crew ID, the SidecarNetworkPolicy its running
	// sidecar was last settled with (see SidecarEgressPolicy).
	sidecarEgress         sync.Map
	sidecarEgressObserver atomic.Value // func(string, SidecarNetworkPolicy)
	// stopEscalations holds adapter-specific stop state per run (see
	// stop_signal.go); stopNow overrides its clock in tests.
	stopEscalations sync.Map
	stopNow         func() time.Time
	stopRequests    runStopRequests

	agentInboxEnabled        func(string) bool
	gridCraftEnabled         bool // startup-only, experimental offline workbook tools
	craftSheetEnabled        bool // startup-only, native Sheet tools for chat runs
	gridCraftMCPPilot        func(context.Context, string, string) bool
	hostOutputRoot           string
	hostOutputCapacityBytes  int64
	hostOutputCapacityRuns   int
	managedLaunchCrews       map[string]bool
	managedLaunchResolver    ManagedLaunchResolver
	runRecoveryMu            sync.Mutex // serializes recovered publication with local admission
	recoveredStarts          recoveredStarts
	unknownStarts            sync.Map // run id -> struct{}; the runtime has not ruled out a late start
	agentRuns                sync.Map // run id -> *agentRunControl; independent of credential HOME cleanup
	userModelReader          func(context.Context, string, string) (string, error)
	feedbackPreferenceReader func(context.Context, string, string, string) (string, error)
	personalizationAllowed   func(context.Context, string, string) (bool, error)
	chatWithArtifacts        func(context.Context, string) (bool, error)
	// agentLive refuses process creation for an agent that may no longer run
	// (soft-deleted). Asked at the creation boundary of every run.
	agentLive func(context.Context, string) error
	// runEndRecorder keeps how long a run that is about to start may last
	// (run_end.go).
	runEndRecorder func(context.Context, RunEnd) error
	// credentialLive drops a credential deleted or revoked after the run
	// read it. Asked under the delivery hold (credential_delivery_guard.go).
	credentialLive CredentialLiveness
	container      provider.ContainerProvider
	state          provider.StateProvider
	convStore      *conversation.Store
	scrubber       *scrubber.Scrubber
	logger         *slog.Logger
	cooldown       *CooldownManager
	sidecarEnabled bool
	keeperEnabled  bool
	ipcBaseURL     string
	ipcRoot        []byte
	ipcToken       string
	// localModelBaseURL is the OpenAI-compatible local model endpoint
	// (cfg.LocalModels.BaseURL) used only as a deprecated fallback when no
	// ENDPOINT_URL credential resolved a URL (#955); see SetLocalModelBaseURL.
	localModelBaseURL string
	// credDeliveryV2 / mcpGatewayV1 mirror config.CredentialsConfig; see
	// SetCredentialDeliveryFlags.
	credDeliveryV2 bool
	mcpGatewayV1   bool
	// githubBroker mirrors config.CredentialsConfig.GitHubBroker; crewGitHub
	// is the per-container union of the tokens it holds (github_broker.go).
	githubBroker bool
	crewGitHub   sync.Map // containerID -> *crewGitHubState
	// crewMCPGateway is the per-container union of gateway-routed MCP server
	// identities, keyed by agent, folded into the sidecar config fingerprint.
	crewMCPGateway sync.Map // containerID -> *crewMCPGatewayState
	// localModelEnvFallbackWarned fires the deprecation warning for the
	// CREWSHIP_LOCAL_MODEL_BASE_URL env fallback at most once per process so
	// it doesn't spam the log on every run.
	localModelEnvFallbackWarned sync.Once
	// credentialIsolationFailOpenWarned fires once per process when a run
	// carries routed provider credentials but no internal token, so
	// sidecarConfigFingerprint returns "" and authorizeLLMRoute's per-agent
	// isolation degrades to the legacy fail-open path (#2047/#2051).
	credentialIsolationFailOpenWarned sync.Once
	statsRegister                     StatsRegisterFunc
	// crewTTL and containerBusy are the reaper's two injected inputs; see the
	// type docs. Both nil-safe: with neither wired the reaper falls back to
	// the TTL each run registered, which is the pre-#1662 behaviour.
	crewTTL       CrewTTLResolver
	containerBusy ContainerBusyProbe
	// crewCompleter resolves a crew id into its full container config
	// (provisioned image, declared sidecars, limits) for the crew-start
	// contract — see SetCrewCompleter. nil in tests/headless.
	crewCompleter crewstart.Completer
	// detachedWaitBudget and detachedPollInterval parameterise the
	// detached-exec monitoring loop in RunAgent (see
	// SetDetachedExecMonitoring). A stream that ends while ExecInspect still
	// reports the exec alive is monitored until the run's own time limit, or for
	// up to the budget when one is set.
	detachedWaitBudget   time.Duration
	detachedPollInterval time.Duration
	// tmuxProbePaths overrides the pane identity file and process-table root
	// the tmux probes read. Tests only; nil means the container's real paths.
	tmuxProbePaths func(RunLocation) (paneFile, procRoot string)
	// detached holds one entry per run that returned the sentinel
	// with a stop that could not be confirmed: the process may still be
	// alive, so the agent's admission is refused and the departed run's
	// slot stays held until the hold's watcher confirms the runtime gone
	// (#2626). See detached_hold.go.
	detachedMu       sync.Mutex
	detached         map[string]*detachedHold
	agentAdmissionMu sync.Mutex
	agentAdmissions  map[string]*agentAdmission
	// sessionPublisher publishes a run's events on its chat's session channel
	// so routine/webhook/pipeline/IPC runs are watchable, not just WebSocket
	// ones (#1823). nil in tests/headless — see session_stream.go.
	sessionPublisher SessionPublisher
	mu               sync.RWMutex
	accepting        bool
	leaving          atomic.Bool // see LeaveRuns
	// protectedStopWait bounds one attempt to end a protected run for certain.
	protectedStopWait time.Duration
	crews             map[string]*crewState

	// runSem bounds concurrent agent-run exec fan-outs. RunAgent acquires a
	// token before its container.Exec fan-out (sidecar start, the mkdir/setup
	// pass, and the heavy agent CLI exec) and releases it on every exit path.
	// Without it, N concurrent RunAgent calls translate into N simultaneous
	// heavy execs against a single Docker daemon — finding P1 (HIGH) in the
	// 2026-06 security audit. The lighter git-diff path already had a cap
	// (gitDiffSem, internal/server/routes_container.go); this is the
	// ~15×-heavier run path's equivalent. Capacity is runSemCap, configurable
	// via cfg.orchestrator.max_concurrent_runs (WithMaxConcurrentRuns) or the
	// CREWSHIP_MAX_CONCURRENT_RUNS env var, which takes precedence — see
	// resolveRunSemCap. The token is acquired AFTER the
	// `accepting` drain check (so a draining orchestrator rejects fast without
	// consuming a slot) and with ctx-cancellation in the acquire (so a stopped
	// or timed-out run never blocks forever on a full pool — no deadlock with
	// drain).
	runSem    chan struct{}
	runSemCap int

	// secretsHolds refcounts live runs per container+agent so post-run
	// /secrets/<slug> cleanup only fires when the LAST overlapping run of
	// that agent finishes; secretsKeyLocks serializes that cleanup rm
	// against concurrent credential writes for the same key (TOCTOU, see
	// secrets_cleanup.go). Both lazily initialized under secretsHoldsMu so
	// zero-value Orchestrators (tests) work.
	secretsHoldsMu  sync.Mutex
	secretsHolds    map[string]int
	runHomeSweep    runHomeSweep // run_home_sweep.go
	secretsKeyLocks map[string]*sync.Mutex

	// tmuxCache memoizes whether each container has tmux installed. Avoids a
	// `command -v tmux` exec on every agent run (was ~50ms per call). Key is
	// the container ID; value is true if tmux was found. Invalidated when the
	// container is recreated (new ID) so stale entries are harmless.
	tmuxCacheMu sync.RWMutex
	tmuxCache   map[string]bool

	// tmuxWarned de-duplicates the "tmux setup failed" warning per
	// container. Missing tmux is a property of the container image, so
	// re-warning on EVERY agent exec turned a one-time fact into the
	// loudest line in the log (43× in an hour on dev2). First failure
	// per container logs at Warn, repeats at Debug.
	tmuxWarned sync.Map

	// staleSidecarJournaled de-duplicates the stale-sidecar journal entry
	// (#1160) per (container_id, running_sidecar_hash). Stale-sidecar
	// detection runs on EVERY RunAgent, so without this the severity:error
	// entry emitted once per detection just moves the #1008 log-spam problem
	// into the DB — hundreds of identical rows/day per stuck container. The
	// hash is in the key so a redeploy that swaps the sidecar binary (new
	// hash, still stale vs. an even-newer deploy) re-emits once; the
	// per-run logger.Error is kept unconditionally for local stdout tails.
	// Zero-value sync.Map is usable, so tests with a bare Orchestrator work.
	staleSidecarJournaled sync.Map

	// crewEgressExtras holds one *crewEgressExtras per container ID, carrying
	// the per-agent half of the restricted-mode allowlist so every member of a
	// crew computes the same desired set — see crewDesiredDomains
	// (sidecar_domains.go). Zero-value works.
	crewEgressExtras sync.Map

	// sidecarLifecycleLocks holds one *sync.Mutex per container ID,
	// serializing the sidecar check→decide→stop→start sequence across
	// concurrent execs in the same shared crew container (#1220) — see
	// lockSidecarLifecycle (sidecar_lifecycle_lock.go). Zero-value works.
	sidecarLifecycleLocks sync.Map

	// snapshotHashCache stores the most recent container.snapshot hash
	// per container so the post-run probe can skip emitting a fresh
	// journal entry when nothing actually changed. Stale entries (after
	// container recreation) are harmless — a new container ID gets a
	// fresh slot and the first snapshot lands as expected.
	//
	// snapshotPending maps containerID -> the hash currently being emitted
	// by some goroutine. A concurrent caller with the *same* hash skips
	// (the in-flight emit dedupes for it); a caller with a *different*
	// hash falls through and emits its own — silently dropping a
	// different-hash snapshot would lose real state changes that happened
	// while a prior probe was mid-flight. The mutex covers both maps so
	// claim+publish is atomic relative to the read path.
	snapshotHashMu    sync.Mutex
	snapshotHashCache map[string]string
	snapshotPending   map[string]string

	// snapshotInFlightMu protects snapshotInFlight itself. The per-container
	// locks inside it serialize concurrent recordContainerSnapshot calls
	// for the same containerID so only the first emits while the rest
	// short-circuit on the cached hash. Without this, N goroutines that
	// all complete a run at the same instant each pass the cache check
	// before any of them stores the hash — and every goroutine emits a
	// duplicate journal entry. Different containers don't contend.
	snapshotInFlightMu sync.Mutex
	snapshotInFlight   map[string]*sync.Mutex

	// containerRuns tracks the agent runs per container (container ID to
	// *containerRuns). An inventory uses it to tell whether the state it read
	// can only be the work of the run it follows.
	containerRuns sync.Map

	// missedInventories holds the containers (by ID) where a run ended without
	// a completed inventory. The next one may find that run's packages, so it
	// names no run.
	missedInventories sync.Map

	// Inventories that run after RunAgent returned (deferContainerSnapshot).
	// StopAccepting cancels snapshotCtx and waits for them.
	snapshotCtx    context.Context
	snapshotCancel context.CancelFunc
	snapshotWg     sync.WaitGroup
	// deferredInventories maps each of them to its crew, under
	// snapshotInFlightMu. See YieldCrewInventories.
	deferredInventories map[*deferredInventory]string

	// journal is the Crew Journal emitter. Nil-safe: SetJournal replaces it
	// with a no-op. Used by Crow's Nest emit points (exec.command,
	// container.metrics) so live visibility into containers flows through
	// the same append-only stream as everything else.
	journal JournalEmitter

	// auditLog is the compliance audit-log recorder. Nil-safe: SetAuditLog
	// replaces it with a no-op. Used to record one agent.run.* row per
	// terminal run outcome (completed/error/cancelled) so `crewship audit`
	// surfaces agent-run activity (#1207) — previously invisible to it.
	auditLog                  AuditEmitter
	subscriptionUsageRecorder func(context.Context, SubscriptionUsage) error

	// hooks + approvalGate + episodicRecall are optional integration
	// points. Each is nil-safe: callers always exercise them through the
	// getter helpers which fall back to no-ops. SetHooksDispatcher /
	// SetApprovalGate / SetEpisodicRecall wire them from server.New.
	hooks          HookDispatcher
	approvalGate   ApprovalGate
	episodicRecall EpisodicRecaller
	presence       PresenceTracker
	memoryMetrics  MemoryMetricsReader
	// postToolCallObs is the optional PR-C F4.2 behavior monitor hook.
	// Wired from server.New via SetPostToolCallObserver; nil-safe via
	// the getter so a server without behaviorhook installed (e.g. dev
	// builds without ANTHROPIC_API_KEY) just no-ops on the hot path.
	postToolCallObs PostToolCallObserver
	// postToolCallSem is a bounded semaphore (channel as token bucket)
	// that caps in-flight Observe goroutines. Without this, a chatty
	// tool-call stream could fan out one goroutine per call (LLM
	// latency ~8s × call rate) and pile up before the observer's own
	// sampling gate fires. Initialised in New(); buffered to
	// postToolCallSemCap. Non-blocking send → drop policy is correct
	// here: the observer's sampling means we're already discarding
	// most events by design, and dropping the overflow is preferable
	// to back-pressuring the agent's tool-result loop.
	postToolCallSem chan struct{}
	// skillInvocationObs is the optional PR #7 skill-invocation telemetry
	// hook. Wired from server.New via SetSkillInvocationObserver; nil-safe
	// via getSkillInvocationObserver so a server without the observer
	// installed just no-ops on the hot path. Sibling to postToolCallObs:
	// both ride the same tool_call event tap.
	skillInvocationObs SkillInvocationObserver
	// skillInvocationSem bounds in-flight Observe goroutines for the skill
	// telemetry observer, identical token-bucket-with-drop policy to
	// postToolCallSem. The observer's work is a small bounded SQL txn (no
	// LLM call), so saturation is far less likely than the behavior
	// monitor's — but the cap keeps a pathological tool storm from
	// spawning unbounded goroutines all the same.
	skillInvocationSem chan struct{}
	// workspaceMemory resolves cross-crew memory for a workspace into a
	// [WORKSPACE MEMORY] system-prompt block. Nil-safe — when no
	// provider is wired (default), buildWorkspaceMemoryBlock returns
	// ("", 0) and the budget reclaims to the agent tier unchanged.
	// Wired from server.New via SetWorkspaceMemoryProvider.
	workspaceMemory WorkspaceMemoryProvider

	// convSummarizer compacts the overflow (oldest) slice of a long
	// conversation into a short summary block instead of dropping it
	// outright. Nil-safe: when unwired (no aux model configured) the
	// conversation builder falls back to plain newest-first truncation,
	// byte-for-byte unchanged. Wired from server.New via
	// SetConversationSummarizer.
	convSummarizer ConversationSummarizer

	// now is an injectable clock for resolving "today" when temporally
	// anchoring a compaction summary. Production leaves it nil and nowUTC()
	// falls back to time.Now().UTC() — the same shape as
	// consolidate.Consolidator.Now. Tests pin it to a fixed instant.
	now func() time.Time

	// episodicUnreachableLastLogged tracks when we last surfaced an
	// "ollama unreachable" log so we can dedup the spam without going
	// permanently silent. N parallel agent runs each hit recall every
	// turn; without this dedup we'd log every miss. With it we log the
	// first miss, then nothing until the suppression window elapses —
	// long enough to keep logs quiet, short enough that a *new* outage
	// after recovery still surfaces.
	episodicUnreachableLastLogged atomic.Int64 // unix nano of last log
}

// episodicUnreachableLogInterval is the minimum gap between two
// "ollama unreachable" log lines. Picked at the human-attention scale —
// short enough to flag a recurring problem within one work block, long
// enough that a stuck Ollama doesn't drown the log.
const episodicUnreachableLogInterval = 10 * time.Minute

// HookDispatcher is the narrow interface the orchestrator uses to fire
// lifecycle hook events (pre/post agent start, pre/post LLM call, etc.)
// without importing internal/hooks directly. The adapter in server/ maps
// this to the full hooks.Dispatch signature.
type HookDispatcher interface {
	Dispatch(ctx context.Context, event string, eventCtx HookEventContext) error
}

// PostToolCallObserver is the narrow interface the orchestrator uses to
// notify the PR-C F4.2 behavior monitor of each tool_call event. The
// adapter in server/ (post_tool_call_adapter.go) forwards to
// behaviorhook.Get().MaybeEvaluate — the hook itself owns sampling, LLM
// budget, and the decision-to-journal/inbox mapping. The orchestrator's
// job is just to invoke it on the hot path.
//
// Decoupled via a narrow interface (rather than direct import of
// internal/keeper/behaviorhook) so this package stays free of keeper
// dependencies — the dependency direction is one-way: server → keeper.
type PostToolCallObserver interface {
	// Observe is called synchronously from the orchestrator's tool_call
	// handler. Implementations MUST be cheap or asynchronous — the
	// orchestrator already calls Observe from a goroutine but
	// implementations should still treat the call as best-effort. Errors
	// are not returned (logged inside the observer).
	Observe(ToolCallObservation)
}

// ToolCallObservation carries the EventPostToolCall payload across the
// narrow PostToolCallObserver interface. Fields mirror hooks.EventContext
// but stay in orchestrator's vocabulary so we don't pull internal/hooks
// types into this package's exported surface.
type ToolCallObservation struct {
	WorkspaceID string
	CrewID      string
	AgentID     string
	MissionID   string
	ToolName    string
	Payload     map[string]any
}

// SkillInvocationObserver is the narrow interface the orchestrator uses
// to notify the PR #7 skill-invocation telemetry consumer of each
// tool_call event. The adapter in server/ (skill_invocation_observer.go)
// resolves the agent's assigned skill slugs, matches the tool call
// against them, and — on a hit — writes a skill_invocations audit row,
// denormalises the skills lifecycle counters, and emits a skill.invoked
// journal entry, all in one transaction.
//
// Decoupled via a narrow interface (rather than a direct import of the
// server-side SQL implementation) so this package stays free of database
// and journal dependencies on its exported surface — same one-way
// dependency direction as PostToolCallObserver (server → orchestrator).
type SkillInvocationObserver interface {
	// Observe is called from the orchestrator's tool_call event tap,
	// already inside a goroutine bounded by skillInvocationSem.
	// Implementations MUST treat the call as best-effort: errors are
	// logged inside the observer, never returned. A tool call that does
	// not correspond to one of the agent's assigned skills is a no-op.
	Observe(SkillInvocation)
}

// SkillInvocation carries the tool_call payload the skill-invocation
// observer needs to resolve + record an invocation. Mirrors
// ToolCallObservation but kept distinct so the two observers can evolve
// independently (e.g. duration/exit-code fields the behavior monitor
// doesn't care about).
type SkillInvocation struct {
	WorkspaceID string
	CrewID      string
	AgentID     string
	MissionID   string
	// ToolName is the raw tool name from the event ("Skill", "Read",
	// "Bash", or a slug). The observer decides whether it maps to an
	// assigned skill.
	ToolName string
	// Payload carries the tool input under the "input" key (the skill
	// slug for a "Skill" tool call lives there). Bounded upstream.
	Payload map[string]any
}

// HookEventContext mirrors hooks.EventContext in a narrow form so
// orchestrator stays independent of internal/hooks.
type HookEventContext struct {
	WorkspaceID string
	CrewID      string
	AgentID     string
	MissionID   string
	ToolName    string
	Severity    string
	Payload     map[string]any
}

// ApprovalGate is the narrow interface the orchestrator uses to check
// whether an action needs human approval before proceeding. The
// adapter in server/ wraps harbormaster.Gate so this package stays
// decoupled.
type ApprovalGate interface {
	Check(ctx context.Context, input ApprovalCheckInput) (ApprovalDecision, error)
}

type ApprovalCheckInput struct {
	Correlation map[string]any // trusted host provenance, excluded from rule/reward input
	WorkspaceID string
	CrewID      string
	AgentID     string
	MissionID   string
	Tool        string
	// Args is both the rule-evaluator input and the reward-tuning
	// fingerprint (harbormaster.HashArgs hashes it verbatim — key and
	// value). It must therefore hold only values that are stable across
	// repeated, unrelated calls of the same shape; a per-invocation value
	// (a prompt, a path, a timestamp) hashes every call into its own
	// cohort and silently defeats gate auto-tuning (#2234).
	Args map[string]any
	// Review carries extra context for a human deciding the approval —
	// e.g. a scrubbed, bounded preview of the prompt that triggered the
	// call. It is stored alongside Args in the approval row but is NOT
	// part of the reward fingerprint, so a caller can put per-invocation,
	// scrubbed text here without breaking cohorting.
	Review map[string]any
	Mode   string // "none" | "async" | "sync"
	UserID string
}

type ApprovalDecision struct {
	EffectiveMode string // actual gate mode after tuning
	Required      bool
	Approved      bool
	Denied        bool
	Pending       bool
	RequestID     string
	Reason        string
}

// EpisodicRecaller retrieves past similar journal entries for prompt
// injection. A nil recaller produces an empty recall — the orchestrator
// just skips the injection without erroring.
type EpisodicRecaller interface {
	Recall(ctx context.Context, input EpisodicRecallInput) (string, error)
}

type EpisodicRecallInput struct {
	WorkspaceID string
	CrewID      string
	AgentID     string
	Role        string // AGENT / LEAD
	Query       string
	MaxChars    int
}

// SetHooksDispatcher wires the hooks dispatcher. nil → no-op so
// emit sites never need to nil-check.
func (o *Orchestrator) SetHooksDispatcher(h HookDispatcher) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hooks = h
}

// SetApprovalGate wires the Harbor Master approval gate.
func (o *Orchestrator) SetApprovalGate(g ApprovalGate) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.approvalGate = g
}

// SetEpisodicRecall wires episodic memory recall for prompt injection.
func (o *Orchestrator) SetEpisodicRecall(r EpisodicRecaller) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.episodicRecall = r
}

// PresenceTracker is the narrow interface the orchestrator uses to flip
// an agent's Watch Roster row (busy / online / offline) on lifecycle
// transitions. A real adapter (in server/) wraps presence.Upsert;
// the no-op fallback keeps call sites nil-free — the orchestrator
// never imports internal/presence directly (that would form a cycle
// via internal/api).
type PresenceTracker interface {
	// Track writes the new snapshot row. The implementation is
	// responsible for emitting agent.status_change only on actual
	// transitions (same-status writes are idempotent).
	Track(ctx context.Context, in PresenceInput) error
}

// PresenceInput carries the minimum the tracker needs to upsert. Status
// uses the same string values as presence.Status (online/busy/blocked/
// offline) — keeping the string form here avoids pulling the presence
// package into orchestrator's import set.
//
// MissionID is forwarded to the journal.Entry emitted by
// presence.Upsert on a real transition, keeping the mission-scoped
// timeline correct (mirrors the AgentRunRequest → JournalEntry
// MissionID threading fixed in PR #205).
type PresenceInput struct {
	WorkspaceID string
	CrewID      string
	AgentID     string
	MissionID   string
	Status      string
	Details     map[string]any
}

// SetPresenceTracker wires the Watch Roster tracker. nil is accepted
// and swapped with a no-op so emit sites can stay nil-check-free.
func (o *Orchestrator) SetPresenceTracker(p PresenceTracker) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.presence = p
}

func (o *Orchestrator) getPresence() PresenceTracker {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.presence == nil {
		return noopPresence{}
	}
	return o.presence
}

type noopPresence struct{}

func (noopPresence) Track(_ context.Context, _ PresenceInput) error { return nil }

// MemoryMetricsReader is the narrow surface the orchestrator uses to
// build the in-session nudge + cost-awareness blocks. Same adapter
// pattern as the other integration points: orchestrator stays
// decoupled from internal/journal + cost_ledger SQL; a server-side
// adapter wraps *sql.DB. Both methods are best-effort — errors
// degrade to "skip the nudge / cost line" rather than blocking a run.
type MemoryMetricsReader interface {
	// EntriesSinceLastMemoryUpdate returns how many journal entries
	// the agent has emitted since its last memory.updated entry,
	// falling back to a 30-day window when no memory.updated exists.
	EntriesSinceLastMemoryUpdate(ctx context.Context, workspaceID, agentID string) (int64, error)

	// AgentSpendLast24h returns the paymaster rollup for a single
	// agent over the last 24h. Zero counts mean no calls — caller
	// should skip the block rather than print "0 calls / 0 spent".
	AgentSpendLast24h(ctx context.Context, workspaceID, agentID string) (usd float64, tokens int64, calls int64, err error)
}

// SetMemoryMetrics wires the nudge / cost-awareness reader. nil is
// accepted and swapped with a no-op so call sites don't need a
// nil check.
func (o *Orchestrator) SetMemoryMetrics(m MemoryMetricsReader) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.memoryMetrics = m
}

func (o *Orchestrator) getMemoryMetrics() MemoryMetricsReader {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.memoryMetrics == nil {
		return noopMemoryMetrics{}
	}
	return o.memoryMetrics
}

type noopMemoryMetrics struct{}

func (noopMemoryMetrics) EntriesSinceLastMemoryUpdate(_ context.Context, _, _ string) (int64, error) {
	return 0, nil
}
func (noopMemoryMetrics) AgentSpendLast24h(_ context.Context, _, _ string) (float64, int64, int64, error) {
	return 0, 0, 0, nil
}

func (o *Orchestrator) getHooks() HookDispatcher {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.hooks == nil {
		return noopHooks{}
	}
	return o.hooks
}

func (o *Orchestrator) getApprovalGate() ApprovalGate {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.approvalGate == nil {
		return noopGate{}
	}
	return o.approvalGate
}

func (o *Orchestrator) getEpisodicRecall() EpisodicRecaller {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.episodicRecall // nil allowed; caller checks
}

// SetPostToolCallObserver wires the PR-C F4.2 behavior monitor onto the
// orchestrator hot path. nil is accepted and treated as "no observer
// configured" — the tappedHandler tool_call branch just no-ops when
// getPostToolCallObserver returns nil.
func (o *Orchestrator) SetPostToolCallObserver(obs PostToolCallObserver) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.postToolCallObs = obs
}

func (o *Orchestrator) getPostToolCallObserver() PostToolCallObserver {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.postToolCallObs // nil allowed; caller guards
}

// SetSkillInvocationObserver wires the PR #7 skill-invocation telemetry
// consumer onto the orchestrator hot path. nil is accepted and treated
// as "no observer configured" — the tool_call branch no-ops when
// getSkillInvocationObserver returns nil.
func (o *Orchestrator) SetSkillInvocationObserver(obs SkillInvocationObserver) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.skillInvocationObs = obs
}

func (o *Orchestrator) getSkillInvocationObserver() SkillInvocationObserver {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.skillInvocationObs // nil allowed; caller guards
}

// dispatchToolCallObservers fans a single tool_call event out to both the
// behavior monitor (PR-C F4.2) and the skill-invocation telemetry
// consumer (PR #7). Both ride this one tap, so the tool_name + input are
// extracted once and shared. Each observer runs in a goroutine bounded by
// its own token-bucket semaphore: a non-blocking claim spawns the
// goroutine, an overflow drops the event (and logs) rather than piling up
// unbounded goroutines under a tool storm. The behavior monitor's own
// sampling already discards most calls, and the skill consumer's work is
// a small bounded SQL txn, so a dropped overflow is acceptable on both.
//
// Extracted from RunAgent's event tap so the dispatch contract (which
// tools reach which observer, and the bounded-fan-out policy) is unit-
// testable without driving a full agent run. event MUST be a tool_call
// event; the caller guards the type check.
func (o *Orchestrator) dispatchToolCallObservers(req AgentRunRequest, event AgentEvent) {
	if req.strictContentPrivacy {
		return
	}
	toolName := event.Content
	if toolName == "" {
		if m, ok := event.Metadata.(map[string]interface{}); ok {
			if tn, ok := m["tool_name"].(string); ok {
				toolName = tn
			}
		}
	}
	if toolName == "" {
		return
	}
	payload := map[string]any{}
	if m, ok := event.Metadata.(map[string]interface{}); ok {
		if in, ok := m["input"]; ok {
			payload["input"] = in
		}
	}

	if obs := o.getPostToolCallObserver(); obs != nil {
		select {
		case o.postToolCallSem <- struct{}{}:
			go func() {
				defer func() { <-o.postToolCallSem }()
				obs.Observe(ToolCallObservation{
					WorkspaceID: req.WorkspaceID,
					CrewID:      req.CrewID,
					AgentID:     req.AgentID,
					MissionID:   req.MissionID,
					ToolName:    toolName,
					Payload:     payload,
				})
			}()
		default:
			o.logger.Debug("post_tool_call: observer saturated, dropping event",
				"agent_id", req.AgentID, "tool", toolName)
		}
	}

	if obs := o.getSkillInvocationObserver(); obs != nil {
		select {
		case o.skillInvocationSem <- struct{}{}:
			go func() {
				defer func() { <-o.skillInvocationSem }()
				obs.Observe(SkillInvocation{
					WorkspaceID: req.WorkspaceID,
					CrewID:      req.CrewID,
					AgentID:     req.AgentID,
					MissionID:   req.MissionID,
					ToolName:    toolName,
					Payload:     payload,
				})
			}()
		default:
			o.logger.Debug("skill_invocation: observer saturated, dropping event",
				"agent_id", req.AgentID, "tool", toolName)
		}
	}
}

type noopHooks struct{}

func (noopHooks) Dispatch(_ context.Context, _ string, _ HookEventContext) error { return nil }

type noopGate struct{}

func (noopGate) Check(_ context.Context, _ ApprovalCheckInput) (ApprovalDecision, error) {
	return ApprovalDecision{Required: false, Approved: true}, nil
}

// JournalEmitter is a narrow interface the orchestrator uses to emit Crow's
// Nest events without importing the full journal package (avoids an import
// cycle with internal/api, which imports orchestrator).
type JournalEmitter interface {
	Emit(ctx context.Context, e JournalEntry) (string, error)
}

// JournalEntry mirrors the subset of journal.Entry fields the orchestrator
// populates. Callers should map it to journal.Entry at the boundary.
type JournalEntry struct {
	WorkspaceID string
	CrewID      string
	AgentID     string
	MissionID   string
	Type        string
	Severity    string
	ActorType   string
	ActorID     string
	Summary     string
	Payload     map[string]any
	Refs        map[string]any
}

// SetJournal wires the journal emitter. nil is accepted and swapped with
// a no-op emitter so emit call sites never need to nil-check. Called by
// server.New after the journal writer is constructed.
func (o *Orchestrator) SetJournal(j JournalEmitter) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if j == nil {
		o.journal = noopJournal{}
		return
	}
	o.journal = j
}

// getJournal returns the configured emitter or a no-op. Safe under
// concurrent reads because SetJournal holds mu.Lock and readers use
// mu.RLock via this helper.
func (o *Orchestrator) getJournal() JournalEmitter {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.journal == nil {
		return noopJournal{}
	}
	return o.journal
}

// noopJournal is the fallback used in tests and pre-wiring code paths so
// emit calls never panic and never need an `if j != nil` guard.
type noopJournal struct{}

func (noopJournal) Emit(_ context.Context, _ JournalEntry) (string, error) {
	return "", nil
}

// AuditEmitter is a narrow interface the orchestrator uses to record
// compliance audit-log rows without importing internal/api — same
// import-cycle rationale as JournalEmitter above (internal/api imports
// internal/orchestrator, so orchestrator can't import api back).
type AuditEmitter interface {
	RecordAudit(ctx context.Context, action, entityType, entityID, userID, workspaceID string, metadata map[string]any)
}

// SetAuditLog wires the audit-log recorder. nil is accepted and swapped
// with a no-op so call sites never need to nil-check. Called by
// server.New alongside SetJournal.
func (o *Orchestrator) SetAuditLog(a AuditEmitter) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if a == nil {
		o.auditLog = noopAudit{}
		return
	}
	o.auditLog = a
}

// getAuditLog returns the configured recorder or a no-op. Safe under
// concurrent reads because SetAuditLog holds mu.Lock and readers use
// mu.RLock via this helper.
func (o *Orchestrator) getAuditLog() AuditEmitter {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.auditLog == nil {
		return noopAudit{}
	}
	return o.auditLog
}

// noopAudit is the fallback used in tests and pre-wiring code paths so
// RecordAudit calls never panic and never need an `if a != nil` guard.
type noopAudit struct{}

func (noopAudit) RecordAudit(context.Context, string, string, string, string, string, map[string]any) {
}

// truncateStr clips a string to n runes with an ellipsis, used for
// approval-gate payloads where the full user message is unnecessary
// (and potentially sensitive).
func truncateStr(s string, n int) string {
	if n <= 0 {
		return s
	}
	// Operate on runes consistently — the prior `len(s) <= n` byte
	// early-return let multi-byte UTF-8 strings shorter than n bytes
	// but longer than n runes slip through without truncation, giving
	// journal summaries unexpected width for non-ASCII content.
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// truncateCmd renders an argv slice into a single-line summary suitable for
// journal.Entry.Summary. argv is joined with spaces; the result is clipped
// to n runes with an ellipsis so the UI table row stays one line.
//
// It joins and clips; it sanitises NOTHING. Callers pass journalCmd.argv, the
// form whose prompt-bearing elements are already placeholders and whose
// remainder is scrubbed and capped (journal_exec_command.go) — the summary
// renders in the same UI row as payload.cmd and must carry no more than it
// does. Handing this the raw argv would put the whole prompt in a summary,
// which is why the static guard in exec_command_scrub_test.go does not accept
// truncateCmd as a bounding helper.
func truncateCmd(argv []string, n int) string {
	s := strings.Join(argv, " ")
	if n <= 0 || len(s) <= n {
		return s
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

// New creates an Orchestrator with the given container and state providers.
// postToolCallSemCap is the max number of concurrent behavior-monitor
// observations in flight. Sized for the worst case where every active
// crew has an agent firing tool calls in lockstep: 64 should comfortably
// cover the realistic crew count on a single instance while keeping the
// goroutine ceiling bounded. Overflow drops; the observer's sampling
// already reduces the effective rate so dropped events are statistically
// indistinguishable from un-sampled ones.
const postToolCallSemCap = 64

// skillInvocationSemCap bounds concurrent skill-invocation telemetry
// observations. The observer's work is a small bounded SQL transaction
// (no LLM latency), so it drains far faster than the behavior monitor;
// the cap exists only to keep a pathological tool storm from spawning
// unbounded goroutines. Overflow drops the telemetry event — the same
// statistically-acceptable loss policy as the behavior observer.
const skillInvocationSemCap = 64

// defaultRunSemCap bounds concurrent agent-run exec fan-outs when the
// CREWSHIP_MAX_CONCURRENT_RUNS env override is unset or invalid. The run path
// is far heavier than the git-diff path (gitDiffSem=4): each run fans out a
// sidecar start, ~6 setup execs, and a long-lived agent CLI exec, all against
// one Docker daemon. 8 trades a little queueing latency under burst for
// protection against daemon saturation / host OOM (finding P1).
const defaultRunSemCap = 8

// runSemCapWarnThreshold is the soft ceiling above which a configured agent-run
// concurrency cap is almost certainly a mistake. The run path is the heaviest
// work the daemon does — each admitted run fans out a sidecar start, ~6 setup
// execs, and a long-lived agent CLI exec, all against one Docker daemon — which
// is exactly why the semaphore exists (2026-06 audit finding P1, daemon
// saturation / host OOM). A cap far above the default of 8 reopens that window
// and can also turn into a provider rate-limit storm. We deliberately do NOT
// clamp: an operator on a large host may legitimately want more, and silently
// capping their value would be its own footgun. Instead we warn loudly at
// construction so an accidental extra zero (an intended 80 typed as 800, or a
// stray 1000000) is visible at startup rather than discovered under load.
const runSemCapWarnThreshold = 128

// resolveRunSemCap resolves the agent-run concurrency cap with precedence
// env > config > built-in default: CREWSHIP_MAX_CONCURRENT_RUNS wins when
// set to a valid positive integer; otherwise configDefault (typically
// cfg.Orchestrator.MaxConcurrentRuns, threaded in via WithMaxConcurrentRuns)
// wins when positive; otherwise defaultRunSemCap (8). configDefault==0 means
// "no config value supplied" (e.g. New() called directly, as ~20 existing
// call sites/tests do), so it never overrides the built-in default.
func resolveRunSemCap(configDefault int) int {
	if v := strings.TrimSpace(os.Getenv("CREWSHIP_MAX_CONCURRENT_RUNS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	if configDefault > 0 {
		return configDefault
	}
	return defaultRunSemCap
}

// MaxConcurrentRuns is the resolved agent-run cap (env > config > default).
// The server hands it to the work ledger so both admit against one number.
func (o *Orchestrator) MaxConcurrentRuns() int { return o.runSemCap }

// acquireRunSlot blocks until a run-concurrency token is free or ctx is
// cancelled. The returned release func must be called exactly once on every
// exit path (it is idempotent). A nil runSem (constructed outside New) yields
// an immediate no-op release so the run path never deadlocks on an
// uninitialised orchestrator.
func (o *Orchestrator) acquireRunSlot(ctx context.Context) (func(), error) {
	if o.runSem == nil {
		return func() {}, nil
	}
	select {
	case o.runSem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-o.runSem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Option customizes Orchestrator construction. The zero value (no options
// passed) preserves New's original 3-argument behavior, so none of the
// ~20 existing call sites (production and test) need to change.
type Option func(*newOptions)

type newOptions struct {
	// maxConcurrentRunsDefault is the config-provided default for the
	// agent-run concurrency cap (cfg.Orchestrator.MaxConcurrentRuns). Zero
	// means "not supplied", in which case resolveRunSemCap falls back to
	// defaultRunSemCap.
	maxConcurrentRunsDefault int
}

// WithMaxConcurrentRuns threads the configured default for the agent-run
// concurrency cap into New. It is still overridden by
// CREWSHIP_MAX_CONCURRENT_RUNS when that env var is set to a valid positive
// integer — see resolveRunSemCap for the full env > config > default
// precedence.
func WithMaxConcurrentRuns(n int) Option {
	return func(o *newOptions) {
		o.maxConcurrentRunsDefault = n
	}
}

func New(
	container provider.ContainerProvider,
	state provider.StateProvider,
	logger *slog.Logger,
	opts ...Option,
) *Orchestrator {
	var o newOptions
	for _, opt := range opts {
		opt(&o)
	}
	runSemCap := resolveRunSemCap(o.maxConcurrentRunsDefault)
	if runSemCap > runSemCapWarnThreshold && logger != nil {
		logger.Warn("orchestrator max concurrent runs is far above the default; "+
			"each run drives a full container fan-out against a single Docker "+
			"daemon, so a very high cap can saturate the host or trigger a "+
			"provider rate-limit storm (2026-06 audit finding P1) — verify this "+
			"was intentional",
			"max_concurrent_runs", runSemCap,
			"default", defaultRunSemCap,
			"warn_threshold", runSemCapWarnThreshold)
	}
	snapshotCtx, snapshotCancel := context.WithCancel(context.Background())
	orch := &Orchestrator{
		snapshotCtx:          snapshotCtx,
		deferredInventories:  make(map[*deferredInventory]string),
		snapshotCancel:       snapshotCancel,
		managedLaunchCrews:   managedLaunchPilots(),
		container:            container,
		state:                state,
		scrubber:             scrubber.New(),
		logger:               logger,
		cooldown:             NewCooldownManager(),
		accepting:            true,
		crews:                make(map[string]*crewState),
		tmuxCache:            make(map[string]bool),
		snapshotHashCache:    make(map[string]string),
		snapshotPending:      make(map[string]string),
		snapshotInFlight:     make(map[string]*sync.Mutex),
		postToolCallSem:      make(chan struct{}, postToolCallSemCap),
		skillInvocationSem:   make(chan struct{}, skillInvocationSemCap),
		runSem:               make(chan struct{}, runSemCap),
		runSemCap:            runSemCap,
		protectedStopWait:    preflightExecTimeout,
		detachedPollInterval: defaultDetachedPollInterval,
		detached:             map[string]*detachedHold{},
	}
	if managed, ok := container.(interface {
		SetOptionalRuntimeUseStopper(func(context.Context, string))
	}); ok {
		managed.SetOptionalRuntimeUseStopper(orch.YieldCrewInventories)
	}
	return orch
}

// Defaults for the detached-exec monitoring loop in RunAgent. The run's own
// time limit bounds the wait past a stream that ended while the exec lives on;
// this budget applies only where no limit does.
const (
	defaultDetachedWaitBudget   = 30 * time.Minute
	defaultDetachedPollInterval = 2 * time.Second
)

// SetDetachedExecMonitoring configures the detached-exec monitoring loop.
// A zero budget waits for the run's own time limit, a zero poll restores the
// default. Exposed for tests; production keeps the
// defaults.
func (o *Orchestrator) SetDetachedExecMonitoring(budget, poll time.Duration) {
	if poll <= 0 {
		poll = defaultDetachedPollInterval
	}
	o.detachedWaitBudget = budget
	o.detachedPollInterval = poll
}

// SetStatsRegisterCallback wires a callback invoked on every crew container
// create/reuse so the stats collector can start polling and broadcasting
// container.stats WS events. Called once at server bootstrap.
func (o *Orchestrator) SetStatsRegisterCallback(fn StatsRegisterFunc) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.statsRegister = fn
}

// RegisterStatsContainer hands a container off to the stats collector for
// metric polling + container.metrics journal emit. Safe to call repeatedly
// for the same container (the collector dedupes). No-op when the callback
// hasn't been wired (tests / dry-run) or workspaceID is empty.
//
// chat-driven runs that go through chatbridge call EnsureCrewRuntime
// directly (they need extra CrewConfig fields like PostStartCommands that
// GetOrCreateContainer doesn't accept) — they MUST also call this so
// Crow's Nest's Resources panel actually fills with data.
func (o *Orchestrator) RegisterStatsContainer(containerID, crewID, workspaceID string) {
	if containerID == "" || workspaceID == "" {
		return
	}
	o.mu.RLock()
	reg := o.statsRegister
	o.mu.RUnlock()
	if reg != nil {
		reg(containerID, crewID, workspaceID)
	}
}

// SetWorkspaceMemoryProvider wires the cross-crew memory tier into
// buildMemoryContext. Until this is called, agents only see their own
// memory + their crew's shared memory + pins. Passing nil disables
// the tier (test convenience). Concurrency-safe; can be re-wired
// after construction.
func (o *Orchestrator) SetWorkspaceMemoryProvider(p WorkspaceMemoryProvider) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.workspaceMemory = p
}

// ConversationSummarizer compacts a block of older conversation turns into
// a short prose summary. It is deliberately the same single-method shape as
// the consolidator's summarizer slot so the existing aux-LLM adapter wired
// in server.New satisfies it by structural match — the orchestrator never
// imports internal/consolidate (that would form a dependency cycle).
type ConversationSummarizer interface {
	Summarize(ctx context.Context, prompt string) (string, error)
}

// SetConversationSummarizer wires the aux-LLM slot used to compact the
// overflow slice of a long conversation. Passing nil (the default until an
// aux model is configured) keeps buildConversationContext on its plain
// newest-first truncation path. Concurrency-safe; can be re-wired after
// construction.
func (o *Orchestrator) SetConversationSummarizer(s ConversationSummarizer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.convSummarizer = s
}

// getConvSummarizer returns the wired conversation summarizer or nil. Unlike
// getHooks/getEpisodicRecall there is no no-op fallback object: a nil result
// is the explicit signal for the truncation fallback path.
func (o *Orchestrator) getConvSummarizer() ConversationSummarizer {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.convSummarizer
}

// nowUTC resolves the current time in UTC, using the injectable o.now clock
// when set (tests pin it) and falling back to time.Now().UTC() otherwise. It
// always normalizes to UTC so date formatting is stable regardless of the
// injected zone — mirroring consolidate.Consolidator.now().
func (o *Orchestrator) nowUTC() time.Time {
	if o.now != nil {
		return o.now().UTC()
	}
	return time.Now().UTC()
}

// SetSidecarEnabled enables the sidecar proxy for credential injection.
// When enabled, credentials are NOT passed via env vars. Instead, a sidecar
// proxy is started inside the container that intercepts HTTP requests and
// injects the appropriate API keys.
func (o *Orchestrator) SetSidecarEnabled(enabled bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sidecarEnabled = enabled
}

// SetKeeperEnabled enables or disables the Keeper AI assistant for agent runs.
func (o *Orchestrator) SetKeeperEnabled(enabled bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.keeperEnabled = enabled
}

// KeeperEnabled reports whether the Keeper AI assistant is enabled.
func (o *Orchestrator) KeeperEnabled() bool {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.keeperEnabled
}

// SetLocalModelBaseURL sets the OpenAI-compatible local model endpoint
// (Ollama, LM Studio, llama.cpp) handed to agent CLIs that select an
// "ollama/…" model (#944). The URL must be reachable from inside crew
// containers (e.g. http://host.docker.internal:11434/v1). Empty disables
// the local-model path.
func (o *Orchestrator) SetLocalModelBaseURL(baseURL string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.localModelBaseURL = baseURL
}

// SetCredentialDeliveryFlags applies the credentials-v2 rollout flags
// (config.CredentialsConfig.DeliveryV2 / MCPGatewayV1) to every later run.
func (o *Orchestrator) SetCredentialDeliveryFlags(deliveryV2, mcpGatewayV1 bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.credDeliveryV2 = deliveryV2
	o.mcpGatewayV1 = mcpGatewayV1
}

// warnLocalModelEnvFallbackOnce logs a one-time deprecation notice when a run
// falls back to the server-global CREWSHIP_LOCAL_MODEL_BASE_URL because no
// ENDPOINT_URL credential (#955) resolved an endpoint. Operators should move
// the URL into a credential (`crewship credential create --type ENDPOINT_URL
// --provider OLLAMA --value <url>`) so it's scoped per workspace/agent.
func (o *Orchestrator) warnLocalModelEnvFallbackOnce() {
	o.localModelEnvFallbackWarned.Do(func() {
		o.logger.Warn("local-model endpoint sourced from deprecated CREWSHIP_LOCAL_MODEL_BASE_URL env; " +
			"migrate to an ENDPOINT_URL credential (crewship credential create --type ENDPOINT_URL --provider OLLAMA --value <url>)")
	})
}

// warnCredentialIsolationFailOpenOnce logs a one-time warning when a run hands
// the shared sidecar a proxy-servable provider credential with no internal
// token configured. sidecarConfigFingerprint then returns "" and
// authorizeLLMRoute cannot bind requests to a specific credential set, so a
// concurrent agent sharing the same crew container could reach whichever
// credential the proxy currently serves.
//
// This is an invariant tripwire, not an operational state: config.Load always
// leaves Auth.InternalToken populated (operator value, else derived from
// ENCRYPTION_KEY, else a per-boot random), so a server started through it
// cannot reach here. Firing means something built an Orchestrator on a path
// that bypassed Load — which is a bug to find, not a knob for an operator to
// turn — so the message says so rather than sending them hunting a setting
// they never had a way to omit.
func (o *Orchestrator) warnCredentialIsolationFailOpenOnce(agentID string) {
	o.credentialIsolationFailOpenWarned.Do(func() {
		o.logger.Warn("sidecar credential isolation is fail-open: no internal token, so no config fingerprint "+
			"binds a request to a credential set and a concurrent agent in the same crew container could reach "+
			"another agent's provider credential. config.Load always populates auth.internal_token "+
			"(CREWSHIP_INTERNAL_TOKEN), so reaching this means the server was built bypassing it — report it "+
			"rather than reconfiguring", "agent_id", agentID)
	})
}

// SetIPCConfig sets the crewshipd internal API base URL and token.
// The sidecar uses this to forward assignment requests from lead agents back to crewshipd.
// baseURL should be reachable from inside the Docker container (e.g. http://host.docker.internal:8080).
func (o *Orchestrator) SetIPCConfig(baseURL, token string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ipcBaseURL = baseURL
	o.ipcToken = token
}

// SetManagedIPC installs the public root before any dispatch is accepted.
func (o *Orchestrator) SetManagedIPC(root []byte, token string) {
	o.SetManagedIPCAt(root, token, managedipc.Origin)
}

// SetManagedIPCAt is SetManagedIPC for a managed endpoint on origin
// (managedipc.Endpoint.Origin), which sidecars dial and verify.
func (o *Orchestrator) SetManagedIPCAt(root []byte, token, origin string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ipcRoot = append([]byte(nil), root...)
	o.ipcBaseURL = origin
	o.ipcToken = token
}

// bootedForOtherIPC reports a sidecar that says it was booted for another
// managed IPC origin or root — after the server's crew-bridge address changed
// (#5420). The claim is unverified and only ever leads to a replacement, which
// must then authenticate the current endpoint; it never admits reuse.
func (o *Orchestrator) bootedForOtherIPC(health *sidecarHealth) bool {
	if health == nil {
		return false
	}
	boot := health.IPCBootFingerprint
	if boot == "" && health.IPCFingerprint != "" {
		// A managed sidecar from before ipc_boot_fingerprint: its origin is
		// unknown, so it is never replaced on this evidence alone.
		return false
	}
	// boot == "" with no ipc_fingerprint is a sidecar booted without managed
	// IPC (a Compose crew from before the upgrade). A non-empty boot names the
	// managed origin it was booted for, which no longer matches when this
	// server runs without managed IPC (FingerprintFor returns "") or on
	// another origin.
	return boot != managedipc.FingerprintFor(o.ipcBaseURL, o.ipcRoot)
}

func (o *Orchestrator) matchesIPC(health *sidecarHealth) bool {
	return health != nil && health.IPCFingerprint == managedipc.FingerprintFor(o.ipcBaseURL, o.ipcRoot)
}

// ContainerProvider returns the underlying container provider.
// Used by the Keeper execute handler to run commands inside agent containers.
func (o *Orchestrator) ContainerProvider() provider.ContainerProvider {
	return o.container
}

// GetOrCreateContainer returns the container ID for a crew, creating it if it doesn't exist.
// Used by assignment goroutines to ensure the crew container is running before exec-ing the sub-agent.
//
// workspaceID is passed through to the stats-register callback so the dashboard's
// container resources tile can scope its WS stream correctly. Pass empty string
// if called from a context where workspace is unknown (the register callback
// short-circuits on empty workspace).

// SetUserModelReader supplies authoritative user/workspace memory. A configured
// reader returning empty deliberately suppresses obsolete container-local copies.
func (o *Orchestrator) SetUserModelReader(reader func(context.Context, string, string) (string, error)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.userModelReader = reader
}

// SetAgentLiveness installs the check asked immediately before every agent
// process is created. Each entry point validates the agent when it accepts
// work, but preparation (provisioning, container start) can take minutes; an
// agent deleted in that window must not start. A non-nil error refuses the
// exec and nothing is created.
func (o *Orchestrator) SetAgentLiveness(check func(context.Context, string) error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.agentLive = check
}

func (o *Orchestrator) agentLiveness() func(context.Context, string) error {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.agentLive
}

// SetPersonalizationAllowed makes consent authoritative at prompt assembly,
// even if a previous cleanup could not remove an on-disk profile.
func (o *Orchestrator) SetPersonalizationAllowed(check func(context.Context, string, string) (bool, error)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.personalizationAllowed = check
}

// SetFeedbackPreferenceReader supplies structured, source-checked explicit preferences.
func (o *Orchestrator) SetFeedbackPreferenceReader(reader func(context.Context, string, string, string) (string, error)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.feedbackPreferenceReader = reader
}

// SetGridCraftEnabled is called only during server construction, before runs.
func (o *Orchestrator) SetGridCraftEnabled(enabled bool) { o.gridCraftEnabled = enabled }

// SetCraftSheetEnabled is called only during server construction, before runs:
// it makes the sidecar list the native Sheet tools of a chat run.
func (o *Orchestrator) SetCraftSheetEnabled(enabled bool) { o.craftSheetEnabled = enabled }

// SetGridCraftMCPPilot installs the startup-only pilot selector.
func (o *Orchestrator) SetGridCraftMCPPilot(pilot func(context.Context, string, string) bool) {
	o.gridCraftMCPPilot = pilot
}

func (o *Orchestrator) GridCraftMCPReadEnabled(ctx context.Context, agentID, crewID, adapter string) bool {
	return o != nil && o.gridCraftMCPPilot != nil && adapter == (claudeCodeAdapter{}).Name() && o.gridCraftMCPPilot(ctx, agentID, crewID)
}

// SetAgentInboxEnabled is wired during host construction. Sidecar discovery
// receives a snapshot when constructing the run's IPC configuration.
func (o *Orchestrator) SetAgentInboxEnabled(enabled func(string) bool) {
	o.agentInboxEnabled = enabled
}
