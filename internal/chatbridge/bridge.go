package chatbridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/admission"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/askforms"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/crewstart"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/telemetry"
	"github.com/crewship-ai/crewship/internal/ws"
)

// noOutputChatMessage is the user-facing copy for a run that finished
// cleanly but produced zero output (issue #545 — safety refusal
// swallowed by the adapter, prompt-budget pressure, or the agent CLI
// exiting 0 with no stdout). Kept short and actionable, matching the
// generic-error copy style used elsewhere in the chat stream.
const noOutputChatMessage = "The agent returned no output — try again"

// NoOutputChatMessage is the same copy for a turn that restart recovery closes.
const NoOutputChatMessage = noOutputChatMessage

// ledgerWriteTimeout bounds the terminal bookkeeping writes that must outlive
// the turn's own context — the paymaster ledger write, and the CANCELLED
// branch's run-status/transcript writes. Both run after the agent has stopped,
// on a context that may already be cancelled, so they get a fresh deadline
// rather than an inherited (possibly dead) one.
const ledgerWriteTimeout = 5 * time.Second

// AgentStatusPendingReview is the agents.status sentinel set by the
// hire endpoint when the per-crew autonomy policy returns
// DecisionInboxApprove (guided autonomy). The chatbridge refuses to
// start an agent in this state until the approve-hire endpoint flips
// it back to IDLE. Lives in chatbridge instead of api to avoid a
// circular import (api → chatbridge → api).
const AgentStatusPendingReview = "PENDING_REVIEW"

// HumanChatResolver is required for human messages, including provisioned
// message resumption. It must authorize the current sender before loading the
// agent context. The legacy ChatResolver is not a fallback for this boundary.
type HumanChatResolver interface {
	ResolveHumanChat(context.Context, string, string) (*ChatInfo, error)
}

// ChatResolver provides the data layer for the chat bridge, resolving chat
// sessions to agent configurations and managing run lifecycle records.
type ChatResolver interface {
	CreateChat(ctx context.Context, req CreateChatRequest) error
	ResolveChat(ctx context.Context, chatID string) (*ChatInfo, error)
	// ResolveAgent resolves an agent ID to its configuration. workspaceID
	// is an OPTIONAL tenant scope: when non-empty the resolver constrains
	// the lookup to that workspace and a cross-tenant agent id yields a
	// 404 (treated as "not found"). Callers that have already
	// workspace-validated the agent id (e.g. the pipeline runner, which
	// resolves the id via a workspace-joined query) pass it so the
	// server-side scope engages; callers without a known workspace pass "".
	ResolveAgent(ctx context.Context, agentID, workspaceID string) (*ChatInfo, error)
	// NOTE: GetWebhookSecret was removed from this interface (#999). The
	// webhook trigger handler now reads agents.webhook_secret straight from
	// its local DB (crew-scoped) — the signing secret must never transit an
	// IPC/HTTP hop in plaintext, and no other consumer existed.
	CreateRun(ctx context.Context, runID, agentID, chatID, workspaceID, triggerType string, metadata map[string]interface{}) error
	UpdateRun(ctx context.Context, runID, status string, exitCode *int, errorMsg *string, metadata map[string]interface{}) error
	IncrementMessageCount(ctx context.Context, chatID string, delta int) error
	UpdateChatTitle(ctx context.Context, chatID, title string) error
	// RecordCost forwards a completed run's CLI-reported token usage to the
	// paymaster cost ledger (#1205). Best-effort by contract: callers log
	// and continue on error rather than fail the run over a billing write.
	RecordCost(ctx context.Context, usage RunCostUsage) error
}

// ChatInfo holds the resolved configuration for a chat session, including
// agent identity, crew context, credentials, and resource settings.
type ChatInfo struct {
	HumanAuthority *chataudience.Receipt
	AgentID        string
	AgentSlug      string
	// AskForms comes from the authorized agent configuration, never message metadata.
	AskForms  string
	AgentRole string
	// AgentStatus is the agents.status column at resolve time. Used by
	// the bridge to refuse to start an agent that's PENDING_REVIEW
	// (guided-autonomy hire waiting on operator approval). Empty when
	// the resolver doesn't surface status (legacy paths default to
	// permissive — only PENDING_REVIEW is treated as blocking).
	AgentStatus string
	CrewID      string
	CrewSlug    string
	ContainerID string
	CLIAdapter  string
	LLMModel    string
	// LLMProvider is the agent's configured provider (ANTHROPIC, OPENAI,
	// GOOGLE, OLLAMA, …). Carried so the OPENCODE adapter can qualify a bare
	// model into "provider/model" form (#1007); ignored by other adapters.
	LLMProvider string
	// LocalModelBaseURL is the OpenAI-compatible local-model endpoint the
	// server resolved from the vault (ENDPOINT_URL credential, #955). Empty
	// → orchestrator applies the deprecated env fallback.
	LocalModelBaseURL string
	// LocalModelAPIKey / LocalModelHeaders carry optional endpoint auth (#961).
	LocalModelAPIKey  string
	LocalModelHeaders map[string]string
	// LocalModelCredential is the delivery metadata of the key's source
	// credential (no value); see orchestrator.AgentRunRequest.
	LocalModelCredential *orchestrator.Credential
	SystemPrompt         string
	ToolProfile          string
	Credentials          []orchestrator.Credential
	// ExpiredLogins: provider logins left out of Credentials because their
	// access token expired and could not be renewed (resolve expired_logins).
	ExpiredLogins  []orchestrator.ExpiredLogin
	TimeoutSecs    int
	WorkspaceID    string
	MemoryEnabled  bool
	MemoryRevision int64
	CrewMembers    []orchestrator.CrewMember
	// ConnectedCrews is what a LEAD may dispatch across. Empty for every
	// other role: only a lead orchestrates.
	ConnectedCrews        []orchestrator.ConnectedCrew
	NetworkMode           string
	AllowedDomains        []string
	AllowPrivateEndpoints bool
	// PrivilegedAllowed is the workspace flag the runtime checks before it
	// starts a privileged crew container.
	PrivilegedAllowed  bool
	MemoryMB           int
	CPUs               float64
	TTLHours           int
	RuntimeImage       string
	CachedImage        string
	DevcontainerConfig string
	MiseConfig         string
	ServicesJSON       string
	// ServiceEnvLookup resolves an env_ref in services_json to its value,
	// from the crew-service env the server decided (service_env on the
	// resolve response), never from the agent's run credentials. Nil is a
	// safe default — env_refs that can't be resolved are simply not
	// injected.
	ServiceEnvLookup func(envVar string) string
	ContainerEnv     map[string]string
	// CachedRequirements are aggregated feature requirements (privileged,
	// capAdd, mounts, securityOpt) persisted at provision time and applied
	// to the HostConfig. Nil means no extra requirements.
	CachedRequirements *devcontainer.AggregatedRequirements
	// RootPostStart is the normalized root-level postStartCommand parsed from
	// the crew's devcontainer_config. Appended to feature-level post-start
	// hooks (from CachedRequirements.PostStartCommands) so that user intent
	// wins over feature defaults.
	RootPostStart      []string
	MCPServers         []orchestrator.MCPServerConfig
	CrewMCPConfigJSON  string
	AgentMCPConfigJSON string
	MCPConfigNotices   []string
	PreferredLanguage  string
	InstalledSkills    []orchestrator.SkillBundle

	// PR-E F6 — opener identity for per-user peer card injection.
	// Sourced from chats.created_by by the resolver. Empty for
	// non-chat invocations (routine dispatch). RoleTitle is the
	// human-facing title used as the DefaultPersona seed when both
	// PERSONA layers are empty.
	OpenedByUserID string
	RoleTitle      string

	// Visibility is "group" for a multi-user group chat (agent runs only when
	// @mentioned) or "private"/empty for a normal 1:1 chat. Sourced from
	// chats.visibility by the resolver.
	Visibility string

	// ApprovalMode is the harbormaster HITL gate mode ("none"|"async"|
	// "sync") derived from the crew's autonomy_level policy by the resolver
	// (#810). Empty is treated as "none". Threaded through the builder so
	// EVERY dispatch path (chat, pipeline, cron, webhook, mission, peer)
	// stamps it onto the run — before this it was never set and the gate
	// short-circuited Approved on every path.
	ApprovalMode string
}

// ProvisioningEnqueueResult mirrors api.EnqueueResult shape locally so the
// chatbridge interface doesn't import the api package — api depends on
// chatbridge (ChatHandler), which would create a cycle.
type ProvisioningEnqueueResult struct {
	Started        bool
	AlreadyRunning bool
	Status         string
}

// PendingChatMessage is a chat send that HandleChatMessage deferred because
// its crew's devcontainer needed a build (the needsProvision branch below).
// It is handed to AttachPendingMessage so the provisioning job itself can
// resume (or fail) it once the build reaches a terminal state — the server
// owns the resume, instead of leaving a client to notice the build finished
// and resend on its own (which is the race this type exists to close: the
// completion frame on the workspace realtime channel is easy to miss, but
// nothing can miss a callback made from inside the job's own goroutine).
type PendingChatMessage struct {
	UserID  string
	ChatID  string
	Content string
	// Opts mirrors the variadic ws.ChatMessageOption HandleChatMessage
	// received on the original send, so the resumed run honours the same
	// MaxTurns / Metadata the deferred message carried.
	Opts ws.ChatMessageOption
	// Notice is what its sender was told about the build. A page that opens
	// the chat later is told the same.
	Notice ws.EnvironmentWait
}

// ProvisioningEnqueuer kicks off an asynchronous provisioning job for a crew
// whose devcontainer image hasn't been built yet. Wired in by the server so
// the bridge can auto-trigger a build when a user's first message lands on
// an unprovisioned crew, instead of erroring with "run `crewship crew
// provision …` first" — the GUI has no terminal context for that hint.
type ProvisioningEnqueuer interface {
	EnqueueForCrew(ctx context.Context, crewID, workspaceID string) (ProvisioningEnqueueResult, error)
	// AttachPendingMessage attaches a deferred send to crewID's tracked
	// provisioning job so the job resumes or fails it exactly once when it
	// reaches a terminal state — see PendingChatMessage and
	// api.ProvisioningHandler.AttachPendingMessage for the at-most-once
	// mechanics (keyed by ChatID, drained atomically with the status
	// transition). Returns false only when no job is tracked for crewID at
	// all, which is not treated as fatal by the caller: the
	// crew_provisioning event already told the user to resend manually.
	AttachPendingMessage(crewID string, msg PendingChatMessage) bool
}

// imagePresenceChecker is the optional capability the bridge uses to detect
// when a crew's recorded cached image has been pruned from the local Docker
// daemon. The docker provider implements it (ImagePresentLocally); providers
// that don't are treated as "image present" so we never spuriously
// re-provision. Local interface (not provider.ContainerProvider) to keep the
// capability opt-in and avoid forcing every provider to implement it.
type imagePresenceChecker interface {
	ImagePresentLocally(ctx context.Context, ref string) (bool, error)
}

// imageCacheInvalidator is the optional capability of a ProvisioningEnqueuer
// that memoises the daemon's image list (api.ProvisioningHandler over
// devcontainer.Provisioner). A crew container that fails to start on "no
// such image" is the daemon contradicting that list — the tag was removed
// under it — and the next provision must relist and rebuild instead of
// reporting a cache hit against nothing (#2431). Optional so the stubs and
// any enqueuer without a cache need not grow the method.
type imageCacheInvalidator interface {
	InvalidateImageCache()
}

// startFailedOnMissingImage reports whether a crew container start failed
// because the daemon has no image to start from: the provider's own
// "needs reprovisioning" classification, or the daemon's "No such image" /
// "no such object" text where the provider passed the raw cause through.
func startFailedOnMissingImage(code string, err error) bool {
	if code == "image_missing" {
		return true
	}
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "no such image") || strings.Contains(lower, "no such object")
}

// Bridge connects the WebSocket chat interface to the orchestrator, resolving
// sessions, managing containers, persisting conversations, and streaming events.
type Bridge struct {
	keptPromiseMu  sync.Mutex // one writer of a keptPromiseEndedPrefix note at a time
	notRunRecorded sync.Map   // chatID/triggerID of saved messages whose not-run reason is already in the transcript
	orch           *orchestrator.Orchestrator
	container      provider.ContainerProvider
	convStore      *conversation.Store
	logWriter      *logcollector.Writer
	resolver       ChatResolver
	provisioning   ProvisioningEnqueuer // optional; nil means auto-provision is disabled
	cfg            BridgeConfig
	logger         *slog.Logger

	// containerCache maps crewID → containerID so subsequent messages
	// skip the "Starting container..." status events (container is warm).
	containerMu    sync.RWMutex
	containerCache map[string]string

	// activeRunsMu guards activeRuns, the per-chat in-flight run counter
	// that powers mid-turn steering. It mirrors containerMu's role:
	// a small, dedicated lock for one map, not a single coarse Bridge
	// mutex. A count (not a bool) tolerates overlapping runs on the same
	// chat (e.g. a retried turn) without one finishing run clearing the
	// flag while another is still live.
	activeRunsMu sync.Mutex
	activeRuns   map[string]int
	// queueClaims: chats whose run slot claimWhileIdle holds for a claim,
	// not for a run, or a failed turn that pauses the queue (releaseTurn).
	// owedDrains: chats where a message was queued meanwhile; the claim
	// drains again once it frees the slot, since no run ends there to drain
	// it, and the failed turn pauses again. Both guarded by activeRunsMu.
	queueClaims map[string]bool
	owedDrains  map[string]bool
	// claimedItems counts, by chat, the items claimed by this process that have
	// neither started nor gone back. The chat's slot is free between the claim
	// and the start, and a later message must not take their turn there. A
	// "starting" row does not say that: one left behind would hold the chat.
	// Guarded by activeRunsMu.
	claimedItems map[string]int
	// sentNow: the items of a chat promoted with "Send now" while its run
	// slot was held. The run's last pause leaves them queued (releaseTurn).
	// Forgotten when the slot is freed. Guarded by activeRunsMu.
	sentNow map[string][]string
	// sendNowMu keeps a promotion with its entry in sentNow, and the last
	// pause of a failed turn, one after the other.
	sendNowMu sync.Mutex
	// claimHook, when set (tests only), runs while claimWhileIdle still
	// holds the chat's run slot, after its claim.
	claimHook func(chatID string)
	// turnReleasedHook, when set (tests only), runs once a turn returned and
	// freed the chat's run slot, before anything that follows a turn.
	turnReleasedHook func(chatID string)

	// agentRunLock is the cross-surface, per-AGENT exclusivity lock: at most
	// one live RunAgent exec per agent, regardless of whether it was started
	// by a chat send (this file) or an assignment/@mention dispatch
	// (api.AssignmentHandler, wired to the SAME instance via SetAgentRunLock
	// so both doors share one claim). See AgentRunLock's doc for why chat id
	// alone (activeRuns above) doesn't cover the assignment case. Never
	// nil — always constructed in New().
	agentRunLock *AgentRunLock

	// assignmentPumper drains an agent's crew queue after THIS door
	// (HandleChatMessage) releases agentRunLock — see the doc on
	// SetAssignmentPumper. Nil until wired at boot (cmd_start.go); a nil
	// pumper is fail-open, same convention as api.AssignmentHandler's own
	// nil agentRunLock handling — a queued assignment then waits for an
	// unrelated crew completion or the stuck-QUEUED sweeper instead of
	// draining the instant this chat turn frees the agent.
	assignmentPumper AssignmentPumper

	// steerBroadcaster announces steering_queued events on the chat's
	// session channel. Optional: nil means the WS announcement is
	// skipped (the durable persist is the contract; the event is a UI
	// nicety). Wired post-construction via SetSteerBroadcaster because
	// the ws.Hub is built in the server boot sequence, same as the
	// ProvisioningEnqueuer.
	steerBroadcaster SteerBroadcaster

	// replyNotifier projects persisted assistant replies into the
	// unified inbox for users who aren't watching the session live.
	// Optional (nil = disabled); wired via SetReplyNotifier. See
	// notify.go.
	replyNotifier                 ReplyNotifier
	pageContextResolver           PageChatContextResolver
	documentIterationRecorder     DocumentIterationRecorder
	artifactProjectIntentRecorder ArtifactProjectIntentRecorder
	artifactRefRecorder           ArtifactRefRecorder

	// Chat v5 (chat_queue.go): the per-chat message queue (B4), credential
	// waits (B9) and the attachment lookup for native file arguments (B8).
	// All optional; nil keeps the behaviour from before they existed.
	queue            *chatqueue.Store
	queueHost        QueueRunHost
	attachmentLookup *chatqueue.AttachmentLookup
	// sendWaits: a channel per pending send reservation of this process,
	// closed once the send is accepted or released, so a concurrent copy
	// of the same send waits for its outcome (send_dedupe.go).
	sendWaitMu           sync.Mutex
	directSendRecoveryMu sync.Mutex
	sendWaits            map[string]chan struct{}
	// mailbox hands a free agent to the chats waiting for it, one item at
	// a time (agent_mailbox.go). The waiting itself is durable in queue.
	mailbox    agentMailbox
	keyRetryMu sync.Mutex
	// continuationFailures counts failed starts of one network continuation
	// (queue item ID); guarded by keyRetryMu.
	continuationFailures map[string]int
	keyRetries           map[string]int
	stagedUploads        StagedUploadDeliverer
	credentialWake       chan struct{}
	placeTried           sync.Map     // message id -> struct{} for placeRetryDelay after it was last started
	placeSweeps          atomic.Int64 // pokePlaceWaits calls not answered yet
	placeHeld            sync.Map     // message id -> since when its chat's previous turn is parked (time.Time), or heldNoted

	// ledger: the work ledger's admission check for chat turns and the
	// chats waiting for its capacity (ledger_admission.go).
	ledger ledgerGate
}

// SetPageChatContextResolver enables server-verified Page references in chat.
// Without it a requested Page context is refused rather than trusted.
func (b *Bridge) SetPageChatContextResolver(resolver PageChatContextResolver) {
	b.pageContextResolver = resolver
}

// SetProvisioningEnqueuer wires the auto-provision trigger after Bridge
// construction. Done as a setter (not a constructor argument) because the
// api.ProvisioningHandler is built later in the server boot sequence and
// needs the Bridge already initialised for its WS handler hookup.
func (b *Bridge) SetProvisioningEnqueuer(p ProvisioningEnqueuer) {
	b.provisioning = p
}

// BridgeConfig holds resource defaults and optional chat capabilities.
// Document creation is disabled unless explicitly enabled by the host.
type BridgeConfig struct {
	RuntimePreparationState provider.StateProvider
	DocumentCreationEnabled bool
	ArtifactProjectsEnabled bool
	DefaultMemoryMB         int
	DefaultCPUs             float64
}

// New creates a Bridge that connects WebSocket chat to the orchestrator.
func New(
	orch *orchestrator.Orchestrator,
	container provider.ContainerProvider,
	convStore *conversation.Store,
	logWriter *logcollector.Writer,
	resolver ChatResolver,
	cfg BridgeConfig,
	logger *slog.Logger,
) *Bridge {
	// Fallback only — primary path is crews.container_memory_mb threaded
	// through resolver. Kept generous because the old 512 MiB caused
	// Docker OOM-kills on real agent workloads (claude/gemini CLI +
	// MCP servers easily exceed 512 MiB once warmed up).
	// Use <=0 so a hand-rolled "-1 means unset" pattern (or any other
	// non-positive misconfig) lands on the safe default instead of
	// reaching Docker, which rejects negative resource limits.
	if cfg.DefaultMemoryMB <= 0 {
		cfg.DefaultMemoryMB = 8192
	}
	if cfg.DefaultCPUs <= 0 {
		cfg.DefaultCPUs = 2.0
	}
	b := &Bridge{
		orch:           orch,
		container:      container,
		convStore:      convStore,
		logWriter:      logWriter,
		resolver:       resolver,
		cfg:            cfg,
		logger:         logger,
		containerCache: make(map[string]string),
		activeRuns:     make(map[string]int),
		queueClaims:    make(map[string]bool),
		claimedItems:   make(map[string]int),
		owedDrains:     make(map[string]bool),
		sentNow:        make(map[string][]string),
		agentRunLock:   NewAgentRunLock(),
		credentialWake: make(chan struct{}, 1),
	}
	b.agentRunLock.SetOnRelease(b.wakeAgentMailbox)
	b.agentRunLock.SetMailboxWaiting(b.mailbox.isPending)
	return b
}

// AgentRunLock returns the Bridge's cross-surface per-agent exclusivity
// lock, so it can be shared with api.AssignmentHandler (see
// AssignmentHandler.SetAgentRunLock) — one lock, claimed by whichever door
// starts a live agent exec first, chat or assignment.
func (b *Bridge) AgentRunLock() *AgentRunLock {
	return b.agentRunLock
}

// ErrAgentBusyElsewhere wraps ws.ErrAgentBusy for the specific case where
// HandleChatMessage lost the CROSS-SURFACE AgentRunLock claim (below)
// rather than the per-chat tryMarkRunStart claim above it. errors.Is(err,
// ws.ErrAgentBusy) stays true either way, so a caller that only cares "was
// this rejected as busy" (ws/client.go's handleSendMessage, which renders
// the same sender-only busy notice regardless of which check failed) needs
// no change. A caller that DOES need to tell the two apart —
// crew_provisioning_jobs.go's deferred-message resume, which used to
// assume "another run for the SAME chat will settle the UI" and drop the
// message on ANY ErrAgentBusy — checks this sentinel first: for a
// cross-surface bounce, nothing is running for the deferred message's own
// chat, and dropping it loses the message outright (#2269 follow-up,
// defect 8).
var ErrAgentBusyElsewhere = errors.New("agent has a live run in progress on another chat or assignment")

// AssignmentPumper drains an agent's crew queue after that agent's
// AgentRunLock claim frees — implemented by api.AssignmentHandler
// (PumpForAgent). Declared here, not imported, to avoid an internal/api ->
// internal/chatbridge -> internal/api import cycle (the same reason
// AgentRunLock itself lives in this package rather than internal/api).
type AssignmentPumper interface {
	PumpForAgent(ctx context.Context, agentID string)
}

// SetAssignmentPumper wires the completion-path queue pump so a chat send's
// AgentRunLock release can drain any assignment that was queued behind it —
// see assignmentPumper's field doc for why this door needed its own pump
// trigger (#2269 follow-up, defect 5: HandleChatMessage's deferred
// agentRunLock.End previously triggered no pump at all). Called once at
// boot (cmd_start.go), alongside the existing SetAgentRunLock wiring that
// shares the lock itself between this Bridge and AssignmentHandler.
func (b *Bridge) SetAssignmentPumper(p AssignmentPumper) {
	b.assignmentPumper = p
}

func truncateID(id string, n int) string {
	if len(id) <= n {
		return id
	}
	return id[:n]
}

// devcontainerNeedsProvision reports whether the given devcontainer/mise
// configuration requires a provisioning pass before the crew can start.
// Configs that only set container metadata (e.g. containerEnv) are no-ops at
// provision time and the crew can launch directly from runtime_image.
func devcontainerNeedsProvision(cfgJSON, miseJSON string) bool {
	if strings.TrimSpace(miseJSON) != "" {
		return true
	}
	if strings.TrimSpace(cfgJSON) == "" {
		return false
	}
	cfg, err := devcontainer.ParseBytes([]byte(cfgJSON))
	if err != nil {
		// Unparseable config can't be provisioned either — don't block
		// the crew on something we can't act on.
		return false
	}
	return cfg.NeedsProvision()
}

// adapterNeedsImage reports whether an adapter execs a CLI the build must
// install — i.e. whether the crew needs a provisioned image for it even
// when its devcontainer config declares nothing.
func adapterNeedsImage(adapter string) bool {
	_, known := devcontainer.AdapterCLIFor(adapter)
	return known
}

func generateMsgID() string {
	b := make([]byte, 8)
	now := time.Now().UnixNano()
	if _, err := rand.Read(b); err != nil {
		// Fallback format preserved: "msg_<unix-nano>" (no random suffix).
		var buf [32]byte
		out := append(buf[:0], "msg_"...)
		out = strconv.AppendInt(out, now, 10)
		return string(out)
	}
	// "msg_" + up-to-19-digit int64 + "_" + 16 hex chars ≤ 40 bytes.
	// Direct byte-append avoids the fmt.Sprintf + hex.EncodeToString
	// intermediate string allocations of the previous implementation.
	var buf [48]byte
	out := append(buf[:0], "msg_"...)
	out = strconv.AppendInt(out, now, 10)
	out = append(out, '_')
	out = hex.AppendEncode(out, b)
	return string(out)
}

// terminalRunMeta builds the metadata attached to a run's final UpdateRun.
//
// It exists so every terminal path carries session provenance, not just the
// happy one. "Which CLI binary answered, on which credential, and did it drop
// an MCP server at startup?" is a question asked about the run that went
// WRONG — recording it only on COMPLETED answers it exactly when nobody is
// asking. A cancelled or failed run has the same init event; the only thing it
// lacks is a result envelope.
//
// extra carries a path's own diagnosis (e.g. reason=no_output) and is applied
// last, so a caller can always override.
func terminalRunMeta(startedAt time.Time, acc *orchestrator.Accumulator, extra map[string]interface{}) map[string]interface{} {
	meta := map[string]interface{}{
		"duration_ms": time.Since(startedAt).Milliseconds(),
	}
	// Everything the accumulator captured, in one call — provenance AND result
	// usage. Merging only the provenance half here is what left a FAILED chat
	// run without permission_denials while a COMPLETED one had them, and the
	// no-output failure is exactly the run that gets read for "why did it do
	// nothing" (#1949).
	orchestrator.MergeRunAccumulator(meta, acc, "")
	for k, v := range extra {
		meta[k] = v
	}
	return meta
}

// HandleChatMessage processes an incoming chat message by resolving the session,
// ensuring the container is running, persisting the message, and streaming the
// agent's response back to the client.
func (b *Bridge) HandleChatMessage(ctx context.Context, userID, chatID, content string, streamFn func(ws.ChatEvent), opts ...ws.ChatMessageOption) error {
	return b.handleTurn(ctx, userID, chatID, content, streamFn, &chatTurn{}, opts...)
}

// handleTurn is HandleChatMessage for a caller that reads what the turn owned.
func (b *Bridge) handleTurn(ctx context.Context, userID, chatID, content string, streamFn func(ws.ChatEvent), turn *chatTurn, opts ...ws.ChatMessageOption) error {
	err := b.handleChatMessage(ctx, userID, chatID, content, streamFn, turn, opts...)
	if b.turnReleasedHook != nil {
		b.turnReleasedHook(chatID)
	}
	// The run slot is free again here: the deferred releases inside ran.
	// A turn that owned the slot decides what the chat's queue does next. A
	// failed one paused it before it freed the slot (releaseTurn).
	if turn.claimed {
		if turn.mailboxAgent == "" {
			// The turn ran, or ended before it took the ledger slot for a
			// reason other than capacity: its chat no longer waits for a
			// place, so background work stops yielding to it now.
			b.ledgerTurnStarted(turn.agentID, chatID)
		}
		b.afterQueuedTurn(chatID, turn.agentID, err)
	} else if ws.StopRequested(ctx) {
		b.pauseBehindStop(chatID)
	}
	if turn.mailboxAgent != "" {
		// The agent may have been released while this send still held the
		// chat's slot, when the mailbox wake could not start it.
		b.WakeAgentMailbox(turn.mailboxAgent)
	} else if turn.slotAgent != "" && b.mailbox.isPending(turn.slotAgent) {
		// A mailbox wake that met this chat's slot held stopped there
		// rather than pass the chat over (claimMailboxItem): wake it again
		// now that the slot is free.
		b.WakeAgentMailbox(turn.slotAgent)
	}
	return err
}

func (b *Bridge) handleChatMessage(ctx context.Context, userID, chatID, content string, streamFn func(ws.ChatEvent), turn *chatTurn, opts ...ws.ChatMessageOption) (turnErr error) {
	b.logger.Debug("HandleChatMessage", "chat_id", chatID, "content_len", len(content))
	// Until the message is saved, a stop may not cut it off: see stopped_start.go.
	caller := ctx
	ctx, saved := untilSaved(ctx)
	defer saved()

	// Per-message run overrides (currently just MaxTurns from the `--max-turns`
	// CLI flag). Only the first option is honoured; callers that pass none keep
	// the adapter defaults.
	var msgOpt ws.ChatMessageOption
	if len(opts) > 0 {
		msgOpt = opts[0]
	}

	b.storeEarlyStop(ctx, chatID, msgOpt, "")

	if msgOpt.ReceivedAt.IsZero() {
		msgOpt.ReceivedAt = time.Now()
	}

	// Resolve chat BEFORE persisting user message so we can fail-fast on
	// config errors (e.g. unprovisioned devcontainer) without polluting
	// conversation history.
	b.logger.Debug("resolving chat", "chat_id", chatID)
	resolver, ok := b.resolver.(HumanChatResolver)
	if !ok || userID == "" {
		return fmt.Errorf("resolve chat: authenticated human resolver required")
	}
	if msgOpt.HumanResume && msgOpt.HumanAuthority == nil {
		return fmt.Errorf("resolve chat: queued human authority required")
	}
	if msgOpt.HumanAuthority == nil && msgOpt.OriginalCredential != (auth.OriginalCredential{}) {
		if !msgOpt.OriginalCredential.Valid() || msgOpt.OriginalCredential.UserID != userID {
			return fmt.Errorf("resolve chat: original human credential required")
		}
		ctx = auth.WithOriginalCredential(ctx, msgOpt.OriginalCredential)
	}
	ctx = chataudience.WithReceipt(ctx, msgOpt.HumanAuthority)
	info, err := resolver.ResolveHumanChat(ctx, userID, chatID)
	if err != nil {
		b.logger.Debug("ResolveChat failed", "error", err)
		streamFn(ws.ChatEvent{Type: "error", Content: chatResolveFailureMessage(err)})
		if msgOpt.HumanAuthority != nil && authorityRefusal(err) {
			return fmt.Errorf("resolve chat: %w: %v", ErrHumanAuthorityRefused, err)
		}
		return fmt.Errorf("resolve chat: %w", err)
	}
	if msgOpt.HumanAuthority != nil && (info.HumanAuthority == nil || *msgOpt.HumanAuthority != *info.HumanAuthority) {
		return fmt.Errorf("resolve chat: queued human authority changed: %w", ErrHumanAuthorityRefused)
	}
	msgOpt.HumanAuthority = info.HumanAuthority
	// Safe retry (send_dedupe.go): a send that repeats an accepted
	// client_message_id answers the original outcome and never runs or
	// saves the message again. The socket and the server send reserve the
	// id before they call here; any other caller's send is reserved now.
	if !dedupeEligible(msgOpt) || b.queue == nil {
		msgOpt.SendReservation = ""
	} else if msgOpt.SendReservation == "" {
		reservation, duplicate, err := b.ReserveSend(ctx, userID, chatID, msgOpt.ClientMessageID)
		if duplicate != nil {
			return duplicate
		}
		if err != nil {
			return err
		}
		msgOpt.SendReservation = reservation
		defer b.ReleaseSend(reservation)
	}
	// "Answer again" / edit of the last message (chat v5, B1): validated now,
	// committed below once this send holds the chat's run slot.
	var rerun *rerunPlan
	if msgOpt.Rerun != nil {
		if msgOpt.HumanResume || len(msgOpt.Metadata) > 0 {
			return fmt.Errorf("rerun: unexpected send options")
		}
		rerun, err = b.planRerun(ctx, info, userID, chatID, msgOpt.Rerun)
		if err != nil {
			return err
		}
		if rerun.kind == ws.RerunAnswerAgain {
			content = rerun.question
		} else {
			// An edit replaces the person's words; the files the message was
			// sent with stay with it unless the edit names files itself.
			content = keepAttachmentBlock(content, rerun.question)
		}
		// A message sent with the Chat v5 attachment opt-in (it recorded its
		// files, V15) is replayed with them natively, whatever the rerun
		// request said.
		if messageRecordedAttachments(rerun.user.Metadata) {
			msgOpt.NativeAttachments = true
		}
		if rerun.page != nil {
			// Resolved again below with a new send's access checks; a question
			// stays a question about the same version.
			msgOpt.Metadata = map[string]any{"page_context": rerun.page.metadata()}
		}
		// The document the message was sent beside stays its document,
		// verified again like a new send's.
		if meta, ok := rerun.user.Metadata.(map[string]any); ok {
			if claim, ok := savedOpenDocumentClaim(meta[OpenDocumentMetadataKey]); ok {
				if msgOpt.Metadata == nil {
					msgOpt.Metadata = map[string]any{}
				}
				msgOpt.Metadata[OpenDocumentMetadataKey] = claim
			}
		}
	}
	// "Send again" of a message saved as not run (agent busy elsewhere): the saved turn runs, with
	// only its Sheet references from the client, which are checked again below.
	resendOf, resend, staleRefs, err := b.resendNotRun(ctx, info, userID, chatID, msgOpt.Metadata)
	if errors.Is(err, ErrArtifactConsentStale) {
		streamFn(savedSheetConsentRefusal(resendOf.ID, staleRefs))
		return err
	}
	if err != nil {
		streamFn(ws.ChatEvent{Type: "error", Content: "This message can no longer be sent again.", Metadata: map[string]any{"reason": "resend_unavailable"}})
		return err
	}
	if resend {
		content = resendOf.Content
		kept := map[string]any{}
		if refs, ok := msgOpt.Metadata[ArtifactRefsMetadataKey]; ok {
			kept[ArtifactRefsMetadataKey] = refs
		}
		msgOpt.Metadata = kept
		msgOpt.OriginalTriggerMessageID, msgOpt.UserMessagePersisted = resendOf.ID, true
	}
	askEnvelope, err := validateAskSubmission(info, chatID, content, msgOpt.Metadata)
	if err != nil {
		return err
	}
	b.logger.Debug("chat resolved", "agent_id", info.AgentID, "crew_id", info.CrewID)
	pageRequested, hasPage, pageErr := requestedPage(msgOpt.Metadata)
	if pageErr != nil {
		streamFn(ws.ChatEvent{Type: "error", Content: "Page context is invalid"})
		return pageErr
	}
	// Structured artifact references (#5317). With no recorder or the
	// workspace flag off the key is ignored, exactly as before the flag.
	var artifactRefs []string
	var hasArtifactRefs bool
	var refsErr error
	if _, present := msgOpt.Metadata[ArtifactRefsMetadataKey]; present && b.artifactRefRecorder != nil {
		enabled, err := b.artifactRefRecorder.ArtifactRefsEnabled(ctx, info.WorkspaceID)
		if err != nil {
			streamFn(ws.ChatEvent{Type: "error", Content: "failed to resolve chat"})
			return fmt.Errorf("artifact references flag: %w", err)
		}
		if enabled {
			artifactRefs, hasArtifactRefs, refsErr = requestedArtifactRefs(msgOpt.Metadata)
		} else if sheets, ok := b.artifactRefRecorder.(ArtifactSheetRefRecorder); ok {
			// Flag off: only well-formed references that are all Sheets the
			// instance switch opens; anything else is ignored as before.
			if refs, has, parseErr := requestedArtifactRefs(msgOpt.Metadata); parseErr == nil && has {
				open, err := sheets.ArtifactSheetRefsEnabled(ctx, info.WorkspaceID, refs)
				if err != nil {
					streamFn(ws.ChatEvent{Type: "error", Content: "failed to resolve chat"})
					return fmt.Errorf("artifact references flag: %w", err)
				}
				if open {
					artifactRefs, hasArtifactRefs = refs, true
				}
			}
		}
	}
	// An attached workbook alone never binds a Sheet: a Sheet goes
	// only by the person's explicit artifact_refs.
	// A page_context turn, or an origin run (its admission carries no
	// trigger message), would never bind them: refuse instead of dropping.
	if refsErr == nil && hasArtifactRefs && (hasPage || runauthority.OriginIDFromContext(ctx) != "") {
		refsErr = ErrArtifactRefUnavailable
	}
	artifactRefVersions := requestedArtifactRefVersions(msgOpt.Metadata)
	// A versioned edit request must never silently become a read-only turn
	// if the administrator closes access between viewing and sending.
	if !hasArtifactRefs && len(artifactRefVersions) > 0 && refsErr == nil {
		streamFn(ws.ChatEvent{Type: "error", Content: "Agent edits are unavailable for this document. Check workspace settings or turn off Allow agent edits to send a read-only message."})
		return ErrArtifactRefUnavailable
	}
	// A file name alone can only identify a document for reading.
	namedDocument := b.namedCraftDocument(ctx, info, content, msgOpt.Metadata, hasArtifactRefs || refsErr != nil || hasPage || resend)
	if refsErr == nil && hasArtifactRefs {
		refsErr = b.artifactRefRecorder.CheckArtifactRefVersions(ctx, info.HumanAuthority, artifactRefs, artifactRefVersions)
	}
	if errors.Is(refsErr, ErrArtifactConsentStale) {
		if staleRefs != nil {
			streamFn(savedSheetConsentRefusal(resendOf.ID, staleRefs))
		} else {
			streamFn(ws.ChatEvent{Type: "error", Content: ArtifactConsentStaleText, Metadata: map[string]any{"reason": ws.SheetConsentStaleReason}})
		}
		return ErrArtifactConsentStale
	}
	if staleRefs != nil && !hasArtifactRefs {
		refsErr = ErrArtifactRefUnavailable
	}
	if refsErr != nil {
		text := "An attached artifact is not available"
		if errors.Is(refsErr, ErrArtifactAgentsOff) {
			text = ArtifactAgentsOffText
		}
		streamFn(ws.ChatEvent{Type: "error", Content: text})
		return ErrArtifactRefUnavailable
	}
	triggerMessageID := generateMsgID()
	if msgOpt.QueuedItemID != "" {
		triggerMessageID = queuedMessageID(msgOpt.QueuedItemID)
	}
	if msgOpt.NetworkContinuation {
		triggerMessageID = conversation.NetworkContinuationMessageID(msgOpt.QueuedItemID)
	}
	if (msgOpt.HumanResume || resend) && msgOpt.OriginalTriggerMessageID != "" {
		triggerMessageID = msgOpt.OriginalTriggerMessageID
	}
	// Answer again runs the person's saved message again: same id, no new turn.
	answerAgain := rerun != nil && rerun.kind == ws.RerunAnswerAgain
	if answerAgain {
		triggerMessageID = rerun.user.ID
	}
	documentCreation, err := documentCreationForSend(b.cfg.DocumentCreationEnabled, msgOpt, info, userID, chatID, content, hasPage, triggerMessageID)
	if err != nil {
		streamFn(ws.ChatEvent{Type: "error", Content: err.Error()})
		return err
	}
	msgOpt.OriginalTriggerMessageID = triggerMessageID
	msgOpt.DocumentCreationIntent = documentCreation
	documentIteration, err := documentIterationForSend(b.cfg.DocumentCreationEnabled, msgOpt, info, userID, chatID, hasPage, documentCreation)
	if err != nil {
		return err
	}
	if documentIteration != nil && b.documentIterationRecorder == nil {
		return errors.New("Document iteration is unavailable")
	}
	msgOpt.DocumentIterationIntent = documentIteration
	if hasArtifactRefs && (documentCreation != nil || documentIteration != nil) {
		// Document runs have their own admission and would not bind the
		// references; refuse rather than drop them silently.
		streamFn(ws.ChatEvent{Type: "error", Content: "An attached artifact is not available"})
		return ErrArtifactRefUnavailable
	}
	artifactProject, err := artifactProjectForSend(b.cfg.ArtifactProjectsEnabled, msgOpt, info, userID, chatID, hasPage, documentCreation != nil || documentIteration != nil)
	if err != nil {
		return err
	}
	if artifactProjectConflicts(artifactProject, hasArtifactRefs, content) {
		streamFn(ws.ChatEvent{Type: "error", Content: ErrConflictingIntent.Error(), Metadata: map[string]any{"reason": "conflicting_intent"}})
		return ErrConflictingIntent
	}
	if artifactProject != nil && b.artifactProjectIntentRecorder == nil {
		return errors.New("artifact project admission unavailable")
	}
	msgOpt.ArtifactProjectIntent = artifactProject
	// Refused before persistence: each of these other purposes expects a run.
	instructionOnly, err := nativeCraftInstruction(msgOpt.Metadata)
	if err == nil && instructionOnly && (hasPage || askEnvelope != nil || documentCreation != nil || documentIteration != nil || artifactProject != nil) {
		err = errNativeCraftInstruction
	}
	if err == nil && instructionOnly && hasArtifactRefs {
		// An instruction starts no run, so references would bind to nothing.
		streamFn(ws.ChatEvent{Type: "error", Content: "An attached artifact is not available"})
		return ErrArtifactRefUnavailable
	}
	if err != nil {
		streamFn(ws.ChatEvent{Type: "error", Content: "Native Craft instruction is invalid"})
		return err
	}
	// Chat v5 "Remember from this chat": a private chat's own request, never
	// mixed with another purpose for the run. Answer again keeps it.
	var rerunMetadata any
	if answerAgain {
		rerunMetadata = rerun.user.Metadata
	}
	memoryReview, err := memoryReviewForSend(msgOpt.Metadata, rerunMetadata, info.Visibility == "private",
		hasPage || askEnvelope != nil || documentCreation != nil || documentIteration != nil || artifactProject != nil || hasArtifactRefs || instructionOnly)
	if err != nil {
		streamFn(ws.ChatEvent{Type: "error", Content: "Remember from this chat works in your own private chat with an agent, on its own.", Metadata: map[string]any{"reason": "memory_review_unavailable"}})
		return err
	}
	// Replay the original human submission after provisioning; server Page
	// context is rebuilt only after current form and access checks run again.
	originalContent := content
	var pageContext *PageChatContext
	if hasPage {
		if b.pageContextResolver == nil {
			streamFn(ws.ChatEvent{Type: "error", Content: "Page context is unavailable"})
			return ErrPageChatAccess
		}
		page, err := b.resolvePageContext(ctx, info, userID, pageRequested)
		if err != nil {
			streamFn(ws.ChatEvent{Type: "error", Content: pageRefusalText(err, pageRequested.version)})
			return fmt.Errorf("resolve Page chat context: %w", err)
		}
		pageContext = &page
		block := pageContextBlock(page)
		if len(content)+len(block) > 64*1024 {
			streamFn(ws.ChatEvent{Type: "error", Content: "Message with Page context is too long"})
			return fmt.Errorf("Page chat message exceeds 64 KiB limit")
		}
		content += block
	}
	// P1b: the document the person has open beside the chat, verified and
	// pinned to this message and its run. Read-only context: it never grants
	// a write, and an invalid claim is dropped, never failing the send.
	openDocument := b.openDocumentFor(ctx, info, userID, chatID, msgOpt.Metadata)

	// PR-D F5: refuse to start an agent whose hire is still awaiting
	// operator approval (guided autonomy lands the row with
	// status='PENDING_REVIEW'). The agent_config resolver surfaces the
	// status; if it's the pending-review sentinel we short-circuit
	// before any container provisioning side-effect runs. The operator
	// must POST /api/v1/agents/{id}/approve-hire to flip the row to
	// IDLE, after which the next message proceeds normally.
	// (checked below, once the message can be kept as not run)

	// What the client attached TO this message rather than inside it. Today
	// that is the ask-form submission envelope: which form was answered, at
	// what version, with what values, and which upload answered which field.
	//
	// The envelope is rebuilt by the authoritative current-form check above.
	// Malformed explicit submissions have already been refused; messages with
	// no ask_submission key retain their ordinary-message behavior.
	var userMsgMetadata any
	if askEnvelope != nil {
		userMsgMetadata = map[string]any{askforms.EnvelopeMetadataKey: *askEnvelope}
	}
	if pageContext != nil {
		if userMsgMetadata == nil {
			userMsgMetadata = map[string]any{}
		}
		userMsgMetadata.(map[string]any)["page_context"] = pageContext
	}

	if openDocument != nil {
		if userMsgMetadata == nil {
			userMsgMetadata = map[string]any{}
		}
		userMsgMetadata.(map[string]any)[OpenDocumentMetadataKey] = *openDocument
	}

	if documentCreation != nil {
		if userMsgMetadata == nil {
			userMsgMetadata = map[string]any{}
		}
		userMsgMetadata.(map[string]any)[documents.CreationMetadataKey] = documentCreation
	}

	if documentIteration != nil {
		if userMsgMetadata == nil {
			userMsgMetadata = map[string]any{}
		}
		userMsgMetadata.(map[string]any)["document_iteration_intent"] = *documentIteration
	}
	if memoryReview != nil {
		if userMsgMetadata == nil {
			userMsgMetadata = map[string]any{}
		}
		userMsgMetadata.(map[string]any)[MemoryReviewMetadataKey] = *memoryReview
	}
	// An edit records which message it replaces, on the saved copy and on the
	// live echo, so every open view can swap the versions.
	editOf := ""
	if rerun != nil && rerun.kind == ws.RerunEditLast {
		editOf = rerun.user.ID
		if userMsgMetadata == nil {
			userMsgMetadata = map[string]any{}
		}
		userMsgMetadata.(map[string]any)["edit_of"] = editOf
	}
	// V15: the files this message carries, so a reload shows them again.
	// Only with the Chat v5 opt-in; a classic send is saved as before.
	if msgOpt.NativeAttachments {
		if refs := b.messageAttachments(ctx, info, chatID, originalContent); len(refs) > 0 {
			if userMsgMetadata == nil {
				userMsgMetadata = map[string]any{}
			}
			userMsgMetadata.(map[string]any)["attachments"] = refs
		}
	}
	// Reject a retained submission before container provisioning. A successful
	// check grants nothing; the append rechecks live authority under its writer
	// transaction, including races with another connection or revocation.
	if documentCreation != nil {
		candidate := conversation.Message{ID: triggerMessageID, AgentID: info.AgentID, Role: conversation.RoleUser, Content: content, Metadata: userMsgMetadata, AuthorUserID: userID}
		if err := b.convStore.CheckDocumentCreationSubmission(ctx, chatID, candidate, *documentCreation, info.HumanAuthority); err != nil {
			var accepted *conversation.DocumentCreationAlreadyAccepted
			if errors.As(err, &accepted) || errors.Is(err, conversation.ErrDocumentCreationSubmissionConflict) {
				return err
			}
			if errors.Is(err, conversation.ErrDocumentCreationConsentUnconfirmed) {
				streamFn(ws.ChatEvent{Type: "error", Content: err.Error()})
			} else {
				streamFn(ws.ChatEvent{Type: "error", Content: "document creation request unavailable"})
			}
			return err
		}
	}
	// The human turn is recorded and emitted regardless of whether the agent
	// will respond. The sender also receives the event, which acknowledges
	// persistence; its UI suppresses the duplicate optimistic turn.
	pageQuestion := pageContext
	if resend && !hasPage {
		// "Send again" runs the saved turn: what it asked about stays read only.
		if meta, ok := resendOf.Metadata.(map[string]any); ok {
			if page, ok := savedPageContext(meta["page_context"]); ok {
				pageQuestion = &page
			}
		}
	}
	if pageQuestion != nil && pageQuestion.Mode != PageModeAsk {
		pageQuestion = nil
	}
	recordPageQuestion := func() error {
		asks, ok := b.pageContextResolver.(PageAskResolver)
		if !ok || info.HumanAuthority == nil {
			return ErrPageChatAccess
		}
		if err := asks.RecordPageAsk(ctx, info.HumanAuthority, triggerMessageID, pageQuestion.PageID, pageQuestion.Version); err != nil {
			return fmt.Errorf("record Page question: %w", err)
		}
		return nil
	}
	persistUserMsgOnce := func() error {
		message := conversation.Message{
			ID:                     triggerMessageID,
			AgentID:                info.AgentID,
			Role:                   conversation.RoleUser,
			Content:                content,
			Metadata:               userMsgMetadata,
			AuthorUserID:           userID,
			Timestamp:              time.Now().UTC(),
			NativeCraftInstruction: instructionOnly,
		}
		if documentCreation != nil {
			return b.convStore.AppendDocumentCreation(ctx, chatID, message, *documentCreation, info.HumanAuthority)
		}
		if msgOpt.NetworkContinuation {
			if err := b.convStore.AppendNetworkContinuation(ctx, chatID, msgOpt.QueuedItemID, message, msgOpt.HumanAuthority); err != nil {
				return err
			}
		} else {
			err := b.convStore.Append(ctx, chatID, message)
			if err == nil {
				err = b.convStore.SyncSession(ctx, chatID)
			}
			if err != nil {
				// A partial write or failed fsync leaves the durable outcome unknown.
				if msgOpt.QueuedItemID != "" {
					return errors.Join(errQueuedAppendUnsettled, err)
				}
				return err
			}
		}
		if hasArtifactRefs {
			if err := b.artifactRefRecorder.RecordArtifactRefVersions(ctx, info.HumanAuthority, triggerMessageID, artifactRefs, artifactRefVersions); err != nil {
				if errors.Is(err, ErrArtifactConsentStale) {
					return ErrArtifactConsentStale
				}
				return ErrArtifactRefUnavailable
			}
		}
		if pageQuestion != nil {
			// The question's own document is the only one its run is about.
			return recordPageQuestion()
		}
		b.recordCraftMessageDocument(ctx, info, triggerMessageID, openDocument, openDocumentClaim(msgOpt.Metadata), namedDocument)
		if artifactProject != nil {
			return b.artifactProjectIntentRecorder.RecordArtifactProjectIntent(ctx, info.HumanAuthority, triggerMessageID, *artifactProject)
		}
		if documentIteration != nil {
			return b.documentIterationRecorder.RecordDocumentIteration(ctx, info.HumanAuthority, triggerMessageID, *documentIteration)
		}
		return nil
	}
	// A queued message (B4) leaves the queue the moment it is a transcript
	// message, whatever happens to its run afterwards.
	sendAccepted := false
	persistUserMsg := func() error {
		if msgOpt.QueuedItemID != "" && !msgOpt.NetworkContinuation && b.queue == nil {
			return errors.New("cannot persist a queued chat message without its queue store")
		}
		accepting := msgOpt.SendReservation != "" && !sendAccepted
		if accepting {
			if err := b.queue.PrepareDirectSend(ctx, msgOpt.SendReservation, triggerMessageID); err != nil {
				return fmt.Errorf("prepare send acceptance: %w", err)
			}
		}
		err := persistUserMsgOnce()
		if accepting && (err == nil || errors.Is(err, ErrArtifactConsentStale)) {
			if acceptErr := b.acceptDirectSend(ctx, msgOpt.SendReservation, triggerMessageID); acceptErr != nil {
				return fmt.Errorf("record send acceptance: %w", acceptErr)
			}
			sendAccepted = true
			b.settleSendWait(msgOpt.SendReservation)
		}
		if err == nil && msgOpt.NetworkContinuation {
			// AppendNetworkContinuation consumed its claim in the transcript transaction.
			b.broadcastQueue(chatID)
		} else if err == nil && msgOpt.QueuedItemID != "" {
			if err := b.dequeueSaved(chatID, msgOpt.QueuedItemID, triggerMessageID); err != nil {
				return err
			}
		}
		if err == nil {
			// The chat card delivered an ask_person answer itself, directly
			// or through the queue; the server's follow-up for it must not
			// send it again. The server's own queued follow-up is already
			// past pending, so this does not touch it.
			b.askAnswerSent(chatID, originalContent)
		}
		return err
	}
	broadcastUserMsgAs := func(keptNotRun bool) {
		metadata := map[string]any{"author_user_id": userID, "message_id": triggerMessageID}
		if msgOpt.QueuedItemID != "" {
			// Lets every client replace the queued chip with this message.
			metadata["queue_item_id"] = msgOpt.QueuedItemID
		}
		if msgOpt.ClientMessageID != "" {
			// Tells the sender's tab its own message from one the same person
			// sent in another tab, which has to show there.
			metadata["client_message_id"] = msgOpt.ClientMessageID
		}
		if instructionOnly {
			metadata[NativeCraftInstructionMetadataKey] = true
		}
		if askEnvelope != nil {
			metadata["ask_submission_id"] = askEnvelope.SubmissionID
		}
		if documentIteration != nil {
			metadata["document_iteration_intent"] = *documentIteration
		}
		if artifactProject != nil {
			// The recorder accepted this typed purpose before the saved echo.
			metadata[artifacts.ProjectIntentMetadataKey] = *artifactProject
		}
		if editOf != "" {
			metadata["edit_of"] = editOf
		}
		if memoryReview != nil {
			metadata[MemoryReviewMetadataKey] = *memoryReview
		}
		if pageContext != nil {
			// This event is emitted only after Append succeeds. Echo the
			// server-derived Page identity so the sender can consume its
			// one-shot Page chip without treating a rejected send as saved.
			metadata["page_context"] = *pageContext
		}
		streamFn(ws.ChatEvent{
			Type:       "user_message",
			Content:    content,
			Metadata:   metadata,
			KeptNotRun: keptNotRun,
		})
	}
	broadcastUserMsg := func() { broadcastUserMsgAs(false) }

	reportSavedSheetConsent := func() error {
		// The original message is already synced. Finish its recovery note
		// independently of a disconnect or Stop, within a bounded context.
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		event := savedSheetConsentRefusal(triggerMessageID, msgOpt.Metadata[ArtifactRefsMetadataKey])
		if err := b.recordNotRun(saveCtx, chatID, triggerMessageID, event.Content, event.Metadata); err != nil {
			b.logger.Error("failed to confirm saved Sheet consent notice", "chat_id", chatID, "message_id", triggerMessageID, "error", err)
			event.Content = "Your message is saved and the agent did not run. Sending it again could not be made available."
			event.Metadata = map[string]any{"reason": "consent_retry_unavailable", "message_id": triggerMessageID}
		}
		if err := b.resolver.IncrementMessageCount(saveCtx, chatID, 1); err != nil {
			b.logger.Warn("increment message count (stale Sheet consent)", "chat_id", chatID, "error", err)
		}
		broadcastUserMsg()
		streamFn(event)
		return ErrArtifactConsentStale
	}

	// keepNotRun keeps the person's message of a private chat whose run is refused:
	// saved, marked not run with its reason, and named in the answer, so a reload
	// shows it and "Send again" replays it. Group chats, a deferred resume, and sends whose purpose
	// is checked again on run (Ask, Page, document and project intents) keep the refusal that
	// saves nothing; their client puts the message back into the composer. The answer's metadata
	// (nil when not kept) goes on the refusal's error event.
	keepable := msgOpt.AcceptDocument == nil && info.Visibility != "group" && (!msgOpt.HumanResume || resend) && !instructionOnly && rerun == nil &&
		askEnvelope == nil && pageContext == nil && documentCreation == nil && documentIteration == nil && artifactProject == nil && memoryReview == nil
	userTurnSaved := msgOpt.UserMessagePersisted
	// keepNotRunWith is keepNotRun whose note carries noteMeta (B9 marks a
	// message that waits for a model credential); nil keeps the plain note.
	var keepNotRunWith func(refusal error, code, reason string, noteMeta map[string]any) (error, map[string]any)
	keepNotRun := func(refusal error, code, reason string) (error, map[string]any) {
		return keepNotRunWith(refusal, code, reason, nil)
	}
	keepNotRunWith = func(refusal error, code, reason string, noteMeta map[string]any) (error, map[string]any) {
		if !keepable {
			return refusal, nil
		}
		if !userTurnSaved {
			if err := persistUserMsg(); err != nil {
				if errors.Is(err, ErrArtifactConsentStale) {
					return reportSavedSheetConsent(), nil
				}
				if errors.Is(err, chatqueue.ErrNetworkContinuationUnavailable) {
					return err, nil
				}
				b.logger.Error("failed to save the refused user message", "error", err, "chat_id", chatID, "code", code)
				return refusal, nil
			}
			broadcastUserMsgAs(true)
			if err := b.resolver.IncrementMessageCount(context.WithoutCancel(ctx), chatID, 1); err != nil {
				b.logger.Warn("increment message count (not run)", "chat_id", chatID, "error", err)
			}
			userTurnSaved = true
			// A kept message names an untitled session too: the list must
			// not say "Untitled session" while it waits (credential, busy).
			b.autoTitle(ctx, chatID, content)
		}
		noted := false
		if resend && code != notRunCredentialCode && !errors.Is(refusal, ws.ErrAgentBusy) {
			// A busy refusal is tried again; any other one is the end of a
			// message that was promised an answer.
			var err error
			if noted, err = b.endKeptPromise(ctx, chatID, triggerMessageID, reason); err != nil {
				b.logger.Error("failed to end a kept message", "error", err, "chat_id", chatID)
			}
		}
		if noted || resend && errors.Is(refusal, ws.ErrAgentBusy) {
			// Its first note is there already, written by this process or an earlier one.
		} else if noteMeta == nil {
			if err := b.recordNotRun(ctx, chatID, triggerMessageID, reason, nil); err != nil {
				b.logger.Error("failed to record not-run turn", "error", err, "chat_id", chatID)
			}
		} else if err := b.recordNotRun(ctx, chatID, triggerMessageID, reason, noteMeta); err != nil {
			// A second refusal of the same saved message (an automatic
			// resend that found the credential still missing) already has
			// its note.
			b.logger.Debug("not-run note with metadata not written", "chat_id", chatID, "error", err)
		}
		return &ws.MessageNotRun{MessageID: triggerMessageID, Code: code, Err: refusal, Reason: reason},
			map[string]any{"message_id": triggerMessageID, "status": "not_run", "not_run_reason": code}
	}
	withNotRun := func(meta map[string]any, kept map[string]any) map[string]any {
		if meta == nil {
			meta = map[string]any{}
		}
		// The event's own keys stay (crew_provisioning keeps status "failed"); not_run_reason
		// marks the kept message.
		for k, v := range kept {
			if _, taken := meta[k]; !taken {
				meta[k] = v
			}
		}
		return meta
	}

	// PR-D F5 (see above): a hire still awaiting approval does not run; in a private chat the
	// message is kept as not run.
	if info.AgentStatus == AgentStatusPendingReview {
		msg := "Agent hire is awaiting operator approval — once approved on the inbox, send your message again."
		refusal, kept := keepNotRun(fmt.Errorf("agent %s pending review: hire not approved", info.AgentID), "pending_review", notRunPendingReviewReason)
		if errors.Is(refusal, ErrArtifactConsentStale) {
			return refusal
		}
		streamFn(ws.ChatEvent{
			Type:     "error",
			Content:  msg,
			Metadata: withNotRun(map[string]any{"reason": "pending_review", "agent_id": info.AgentID}, kept),
		})
		return refusal
	}

	// Group-chat turn-taking gate — evaluated BEFORE any container/provisioning
	// side-effect, so a line that doesn't @mention the agent never kicks off an
	// image build or container start. In a group chat the agent stays silent
	// unless @mentioned; the human line is still persisted + broadcast + counted
	// so the shared transcript records it, and a clean "done" settles the
	// sender's UI. Private (1:1) chats always respond, except a native Craft
	// instruction, which only records the message its explicit task binds to.
	if instructionOnly || !ShouldAgentRespond(info.Visibility, content, info.AgentSlug) {
		if err := persistUserMsg(); err != nil {
			if errors.Is(err, ErrArtifactConsentStale) {
				return reportSavedSheetConsent()
			}
			b.logger.Error("failed to persist user message", "error", err)
			streamFn(ws.ChatEvent{Type: "error", Content: "failed to save message"})
			return fmt.Errorf("persist user message: %w", err)
		}
		broadcastUserMsg()
		if err := b.resolver.IncrementMessageCount(ctx, chatID, 1); err != nil {
			b.logger.Warn("increment message count (group, no mention)", "error", err)
		}
		// no_reply marks a done that INTENTIONALLY carries no assistant
		// turn (the agent wasn't @mentioned), so the frontend's
		// "done arrived but nothing replied → show the no-output error"
		// fallback doesn't misfire on the sender.
		streamFn(ws.ChatEvent{Type: "done", Content: "", Metadata: map[string]any{"no_reply": true}})
		return nil
	}

	if staleRefs != nil {
		// The original user turn is already durable. Attach the freshly
		// authorized revision to its original ID before queuing or running it.
		if err := b.artifactRefRecorder.RecordArtifactRefVersions(ctx, info.HumanAuthority, triggerMessageID, artifactRefs, artifactRefVersions); err != nil {
			if errors.Is(err, ErrArtifactConsentStale) {
				streamFn(savedSheetConsentRefusal(triggerMessageID, staleRefs))
				return err
			}
			streamFn(ws.ChatEvent{Type: "error", Content: "An attached artifact is not available"})
			return err
		}
	}

	// From here on the message is saved, and it may start an image build or
	// wait for a credential and run then. A stopped one does none of that.
	stopBeforeStart := func() error {
		if rerun != nil {
			return errors.Join(ws.ErrRunCancelled, context.Canceled) // the older version stays
		}
		// The server wrote a network continuation itself: nobody's words are lost.
		if !userTurnSaved && !resend && !msgOpt.UserMessagePersisted && !msgOpt.NetworkContinuation {
			if err := persistUserMsg(); err != nil {
				if errors.Is(err, ErrArtifactConsentStale) {
					return reportSavedSheetConsent()
				}
				b.logger.Error("failed to persist a stopped user message", "error", err, "chat_id", chatID)
				streamFn(ws.ChatEvent{Type: "error", Content: "failed to save message"})
				return fmt.Errorf("persist user message: %w", err)
			}
			userTurnSaved = true
			broadcastUserMsg()
			if err := b.resolver.IncrementMessageCount(ctx, chatID, 1); err != nil {
				b.logger.Warn("increment message count (stopped)", "chat_id", chatID, "error", err)
			}
			b.autoTitle(ctx, chatID, content)
		}
		return b.recordStoppedStart(ctx, chatID, info.AgentID, streamFn, nil, context.Canceled)
	}
	if ws.StopRequested(ctx) {
		return stopBeforeStart()
	}

	// B9: an agent whose model credential is missing cannot answer. Keep the
	// message, mark it as waiting, and run it once a credential appears
	// (chat_queue.go) instead of starting a run that fails at its first
	// model call. A send that cannot be kept (Answer again, a page or
	// document request) starts nothing either: no run means no run
	// approval is asked for a run that cannot start (K3); the approval is
	// asked when the run really starts, on the sender's receipt then.
	if b.queue != nil && msgOpt.DeferOnMissingCredential {
		report := orchestrator.ModelCredentialReadiness(info.CLIAdapter, info.LLMProvider, info.LLMModel, info.Credentials)
		// An expired login that paid for this adapter blocks the run even when
		// another credential (an API key) could pay: no silent switch of payer.
		if report.State == orchestrator.ModelCredentialMissing ||
			orchestrator.ExpiredLoginBlocksRun(info.CLIAdapter, info.LLMProvider, info.LLMModel, info.Credentials, info.ExpiredLogins) {
			if !keepable {
				return refuseMissingCredential(info, report.Provider, streamFn)
			}
			return b.keepWaitingForCredential(ctx, info, userID, chatID, triggerMessageID, report.Provider, streamFn, keepNotRunWith, msgOpt, stopBeforeStart)
		}
	}

	containerKey := info.CrewID

	// If the crew has a devcontainer config that actually needs provisioning
	// (features / postCreateCommand / mise) but no cached image has been
	// built, auto-trigger the build instead of erroring out — the GUI has
	// no terminal in front of the user to run `crewship crew provision …`,
	// and the toolbar progress popover (plus the chat-side build card the
	// frontend renders off this event) lets the user watch the build land.
	// Configs that are no-ops at provision time (e.g. only containerEnv)
	// launch directly from runtime_image.
	//
	// Re-provision in TWO cases: (a) no cached image has ever been built
	// (CachedImage == ""), or (b) a cached image was recorded but is now
	// missing from the local Docker daemon (pruned). Case (b) is the durable
	// fix for the dead crewship-cache:* tag: that tag exists in no registry,
	// so without rebuilding it the run path would ImagePull it and fail with
	// "pull access denied", leaving the crew permanently broken.
	// A crew needs a built image when its config customises one, or when this
	// agent's adapter execs a CLI the build has to install (claude, codex, …).
	// The adapter-driven need applies only where a provisioner exists: with
	// none (no Docker client), the runtime image is whatever the operator
	// gave us, exactly as before.
	needsProvision := (info.DevcontainerConfig != "" && devcontainerNeedsProvision(info.DevcontainerConfig, info.MiseConfig)) ||
		(b.provisioning != nil && adapterNeedsImage(info.CLIAdapter))
	cachedImageMissing, cachedImagePresent := false, false
	if needsProvision && info.CachedImage != "" {
		if checker, ok := b.container.(imagePresenceChecker); ok {
			present, err := checker.ImagePresentLocally(ctx, info.CachedImage)
			if err != nil {
				// Couldn't determine presence (transport error / wedged
				// daemon). Assume present and let the normal run path proceed
				// rather than triggering a spurious rebuild on every message.
				b.logger.Warn("could not check cached image presence; assuming present",
					"crew_slug", info.CrewSlug, "image", info.CachedImage, "error", err)
			} else if !present {
				cachedImageMissing = true
			} else {
				cachedImagePresent = true
			}
		}
	}
	// An image that exists but was never verified for this agent's adapter
	// CLI is rebuilt the same way a missing one is: the agent was added (by
	// any path) after the last build, or the build predates verification.
	adapterCovered := devcontainer.SelectedImageCovers(info.CachedRequirements, info.CLIAdapter, info.DevcontainerConfig, info.MiseConfig, info.RuntimeImage)
	adapterUncovered := b.provisioning != nil && needsProvision && info.CachedImage != "" && !cachedImageMissing && !adapterCovered
	launch := chatLaunch{logger: b.logger, receivedAt: msgOpt.ReceivedAt, crewID: info.CrewID, messageID: triggerMessageID}
	if !msgOpt.ImageCheckRecorded {
		state := "unknown"
		switch {
		case !needsProvision:
			state = "not_required"
		case info.CachedImage == "":
			state = "unassigned"
		case cachedImageMissing:
			state = "missing"
		case adapterUncovered:
			state = "adapter_uncovered"
		case cachedImagePresent && adapterCovered:
			state = "ready"
		}
		launch.mark("image_check", "image_state", state)
		msgOpt.ImageCheckRecorded = true
	}
	if needsProvision && (info.CachedImage == "" || cachedImageMissing || adapterUncovered) {
		if rerun != nil {
			// A rerun is never queued behind a build: the older version
			// must stay in place until the new one can actually start.
			return rerunRefusal(ws.RerunEnvironmentNotReady, "The agent's environment is not ready yet. Send a message to start it, then try again.", rerun.revision)
		}
		if cachedImageMissing {
			b.logger.Info("cached image missing locally; re-provisioning",
				"crew_slug", info.CrewSlug, "crew_id", info.CrewID, "cached_image", info.CachedImage)
		} else if adapterUncovered {
			b.logger.Info("cached image not verified for the agent's adapter CLI; rebuilding",
				"crew_slug", info.CrewSlug, "crew_id", info.CrewID, "cached_image", info.CachedImage, "adapter", info.CLIAdapter)
		} else {
			b.logger.Info("agent start auto-triggering devcontainer build",
				"crew_slug", info.CrewSlug, "crew_id", info.CrewID)
		}
		var (
			status     string
			enqErr     error
			queueState = "unknown"
		)
		if ws.StopRequested(ctx) {
			return stopBeforeStart()
		}
		if b.provisioning != nil {
			res, e := b.provisioning.EnqueueForCrew(ctx, info.CrewID, info.WorkspaceID)
			enqErr = e
			if enqErr != nil {
				b.logger.Warn("auto-provision enqueue failed",
					"crew_slug", info.CrewSlug, "error", enqErr)
				status = "failed"
				queueState = "failed"
			} else if res.Status == "pending" {
				status = "pending"
				queueState = "waiting"
			} else if res.AlreadyRunning {
				status = "running"
				queueState = "already_running"
			} else if res.Started {
				status = "pending"
				queueState = "started"
			}
			launch.mark("provision_queue", "queue_state", queueState)
		} else {
			// No provisioner wired (e.g. server started without Docker).
			// Fall back to the original "run the CLI" hint so the user has
			// something to act on.
			msg := fmt.Sprintf("Crew %q has devcontainer configuration but no provisioned image. Run `crewship crew provision %s`.", info.CrewSlug, info.CrewSlug)
			refusal, kept := keepNotRun(fmt.Errorf("%s", msg), "runtime_unavailable", notRunRuntimeReason)
			if errors.Is(refusal, ErrArtifactConsentStale) {
				return refusal
			}
			streamFn(ws.ChatEvent{Type: "error", Content: msg, Metadata: withNotRun(nil, kept)})
			return refusal
		}

		// Emit a structured event the chat surface renders as a build card.
		// On enqueue failure the event MUST carry status="failed" + error so
		// the UI can render a real error state instead of an indefinite
		// spinner — the WS hub will never emit provision.* events for a job
		// that never started.
		evtMeta := map[string]any{
			"crew_id":   info.CrewID,
			"crew_slug": info.CrewSlug,
			"status":    status,
		}
		// The build is queued and this send will run once it finishes, so the
		// human turn is saved and acknowledged NOW (#5559): the sender's
		// composer already shows it as sent, and a reload, another viewer or a
		// server restart during a long first build must find it in the
		// transcript. Sends whose purpose is re-validated on resume (Ask
		// submission, Page context, document and artifact-project intents)
		// keep their save-on-run contract: their resume may still refuse them.
		// A resume that is deferred again was saved by its first attempt.
		if enqErr == nil && !msgOpt.UserMessagePersisted && askEnvelope == nil && pageContext == nil &&
			documentCreation == nil && documentIteration == nil && artifactProject == nil {
			if err := persistUserMsg(); err != nil {
				if errors.Is(err, ErrArtifactConsentStale) {
					return reportSavedSheetConsent()
				}
				b.logger.Error("failed to persist deferred user message", "error", err, "chat_id", chatID)
				streamFn(ws.ChatEvent{Type: "error", Content: "failed to save message"})
				return fmt.Errorf("persist user message: %w", err)
			}
			broadcastUserMsg()
			if err := b.resolver.IncrementMessageCount(ctx, chatID, 1); err != nil {
				b.logger.Warn("increment message count (deferred send)", "chat_id", chatID, "error", err)
			}
			msgOpt.UserMessagePersisted = true
		}

		// Stop may have arrived while queuing the build or saving the turn.
		// Avoid promising an automatic send in that case.
		if enqErr == nil && ws.StopRequested(ctx) {
			return stopBeforeStart()
		}

		var evtContent string
		var enqRefusal error
		if enqErr != nil {
			var kept map[string]any
			missing := errors.Is(enqErr, ErrEnvironmentMissing)
			note := notRunProvisionReason
			if errors.Is(enqErr, ErrBuildQueueFull) {
				note = "Your message was saved but did not run. The workspace build queue is full. Send your message again later."
			}
			var noteMeta map[string]any
			if missing {
				// The note names the image that was gone, so a chat opened
				// later offers the rebuild only while the crew still selects it.
				note = notRunEnvironmentMissing
				noteMeta = map[string]any{"reason": environmentMissingReason, "crew_id": info.CrewID, "crew_slug": info.CrewSlug, "missing_image": info.CachedImage}
			}
			enqRefusal, kept = keepNotRunWith(fmt.Errorf("auto-provision enqueue failed for crew %q: %w", info.CrewSlug, enqErr), "provision_failed", note, noteMeta)
			if errors.Is(enqRefusal, ErrArtifactConsentStale) {
				return enqRefusal
			}
			evtMeta = withNotRun(evtMeta, kept)
			evtMeta["error"] = enqErr.Error()
			evtContent = fmt.Sprintf("Could not start build for %s: %s", info.CrewSlug, enqErr.Error())
			if missing {
				evtMeta["reason"] = environmentMissingReason
				evtMeta["missing_image"] = info.CachedImage
				evtContent = "This crew's environment is missing from the server. A workspace owner, admin or manager can rebuild it. Then send your message again."
				if kept != nil {
					evtContent = notRunEnvironmentMissing
				}
			}
		} else if queueState == "waiting" {
			evtContent = "Your workspace is waiting for a build slot. Your message will run automatically when the workspace is ready."
		} else {
			// Actionable, not alarming: this is the first time (or the first
			// time since its cached image was pruned) that %s needs a build
			// before it can run at all — say what's happening, rather than
			// leaving the user to guess from a bare "building…" line why
			// nothing happened. Does NOT ask the user to resend: the message
			// is attached to the job below and the server runs it
			// automatically once the build finishes (or reports a real error
			// if it doesn't) — see AttachPendingMessage.
			evtContent = fmt.Sprintf("%s's environment is being built — this is a one-time setup step. Your message will run automatically once the build finishes.", info.CrewSlug)
		}
		streamFn(ws.ChatEvent{
			Type:     ws.CrewProvisioningEventType,
			Content:  evtContent,
			Metadata: evtMeta,
		})

		// Tell the caller the message did NOT actually run. When enqueue
		// failed, propagate the underlying error so callers/log handlers
		// can distinguish "build kicked off, retry later" from "build
		// never started, you need to act on this". `errors.Is` against
		// api.ErrRateLimited / ErrProvisionerUnavailable still works
		// because the API wraps with %w.
		if enqErr != nil {
			return enqRefusal
		}

		// Attach the deferred message to the job so the SERVER resumes it —
		// exactly once — when the build finishes, instead of relying on a
		// client to notice completion (the workspace realtime broadcast a
		// client might miss entirely, see docs/prd/conversational-onboarding.md)
		// or on the user to remember to resend. AttachPendingMessage's
		// at-most-once contract (keyed by chat/sender/authority, drained with the
		// job's terminal-state transition) means a second deferred send on the
		// same chat — e.g. an impatient manual resend while the build is still
		// running — coalesces onto this one rather than queuing a duplicate
		// run. A false return (no job tracked for this crew at all) is not
		// fatal: the crew_provisioning event above already told the user what
		// is happening, and it's only reachable if the job vanished between
		// the enqueue call above and here.
		if b.provisioning != nil {
			// Streaming the event can itself race with Stop. After handoff
			// the job may already be running the message, so never confirm
			// cancellation on the far side of this call.
			if ws.StopRequested(ctx) {
				return stopBeforeStart()
			}
			if !b.provisioning.AttachPendingMessage(info.CrewID, PendingChatMessage{
				UserID:  userID,
				ChatID:  chatID,
				Content: originalContent,
				Opts:    msgOpt,
				Notice:  ws.EnvironmentWait{CrewID: info.CrewID, CrewSlug: info.CrewSlug, Status: status, Content: evtContent},
			}) {
				b.logger.Warn("could not attach deferred message to provisioning job",
					"crew_id", info.CrewID, "chat_id", chatID)
				const queueRefused = "Your message was saved but could not be queued behind the environment build. Send it again once the build finishes."
				if msgOpt.UserMessagePersisted {
					b.RecordNotRun(ctx, chatID, triggerMessageID, queueRefused)
				}
				streamFn(ws.ChatEvent{Type: "error", Content: queueRefused, Metadata: map[string]any{"reason": "queue_unavailable"}})
			}
		}

		// NOT a failure — the build just started (or was already running) and
		// the crew_provisioning event above already told the user what's
		// happening; the message itself is now attached to the job (above)
		// and will run automatically. This return exists only to stop this
		// function from falling through to persist/broadcast the message and
		// run the agent a second time; wrapping ws.ErrCrewProvisioning (rather
		// than a bare fmt.Errorf) lets the ws layer recognize this specific
		// control-flow case and route it away from the generic error path —
		// see ErrCrewProvisioning's doc comment for the governing rule.
		return fmt.Errorf("crew %q provisioning kicked off: %w", info.CrewSlug, ws.ErrCrewProvisioning)
	}

	// Cross-sender exclusivity: at most one live agent run per chat, no
	// matter which user's message triggered it. Two different users
	// messaging the same group chat concurrently must never race two
	// RunAgent execs into the same agent container/tmux session —
	// interleaved stdout and corrupted tmux state. tryMarkRunStart shares
	// the SAME per-chat counter Steer already uses (single source of
	// truth): it atomically claims the run slot only if the chat is
	// currently idle. The claim covers the REST of this call (persist +
	// container setup + RunAgent), released via defer on every exit path
	// (success, error, cancel).
	//
	// The claim MUST come before the user message is persisted/broadcast: a
	// bounced send has to leave no trace. Persisting it would write a turn
	// the agent never processes, and the busy notice invites a resend that
	// would then duplicate the message in the transcript. Likewise the
	// rejection must not emit ANY frame through streamFn — in production
	// streamFn fans out on the shared session channel, so an agent_busy or
	// terminal done here would reach every subscriber and make the WINNING
	// user's client finalize its live streaming turn mid-generation. We
	// return ws.ErrAgentBusy instead and the ws layer (handleSendMessage)
	// replies to the rejected sender alone.
	//
	// The ws layer's cancelKey guard (handleSendMessage) already rejects a
	// SAME user double-sending concurrently, so by the time we get here the
	// only remaining race is a DIFFERENT user hitting the same chat.
	if !b.tryMarkRunStart(chatID) {
		if ws.StopRequested(ctx) {
			return stopBeforeStart() // or it would wait, and start later
		}
		if rerun != nil {
			return rerunRefusal(ws.RerunRunActive, "A reply is still running in this chat.", rerun.revision)
		}
		b.logger.Info("rejecting send: agent already running for chat", "chat_id", chatID, "user_id", userID)
		// B4: a server run of a queued message goes back to the queue; a
		// queue_if_busy send that lost the race to another sender is queued.
		if msgOpt.QueuedItemID != "" {
			return fmt.Errorf("chat %s: %w", chatID, ws.ErrAgentBusy)
		}
		if msgOpt.QueueIfBusy && queueable(msgOpt, resend) {
			if queued, err := b.enqueueMessage(ctx, userID, chatID, info.AgentID, originalContent, msgOpt, false); err == nil {
				return queued
			} else if duplicate := (*ws.MessageAlreadyAccepted)(nil); errors.As(err, &duplicate) {
				return duplicate
			} else {
				b.logger.Info("queue_if_busy could not queue", "chat_id", chatID, "error", err)
			}
		}
		refusal, _ := keepNotRun(fmt.Errorf("chat %s: %w", chatID, ws.ErrAgentBusy), "agent_busy_chat", busyMessageReason(notRunBusyChatReason, hasArtifactRefs))
		return refusal
	}
	defer func() { b.releaseTurn(chatID, turn, turnErr) }()
	turn.slotAgent = info.AgentID

	// Cross-surface exclusivity: at most one live RunAgent exec per AGENT,
	// not just per chat. The check above stops two sends racing in THIS
	// chat, but the same agent can also be started by an assignment or an
	// @mention dispatch (api.AssignmentHandler.runAssignment) under an
	// entirely different chat/mission id — see AgentRunLock's doc comment.
	// Claimed after the per-chat check (so a same-chat double-send still
	// bounces off the cheaper, existing map first) and released immediately
	// on loss so this call leaves no claim behind; the per-chat claim above
	// is released too (via the defer already registered) so a bounce here
	// leaves the SAME no-trace guarantee bridge.go documents for the
	// per-chat case.
	// A webhook, schedule or other ledger run can hold the agent without
	// the lock: ask the ledger first, so a turn it cannot admit waits like
	// one that met a busy agent instead of being saved and refused at
	// CreateRun (ledger_admission.go).
	// FIFO across the agent's chats (F6): a queued item that the mailbox
	// did not pick yields to an older waiting chat like it would to a busy
	// agent, and waits in the mailbox for its turn.
	mailboxOwed := !msgOpt.NetworkContinuation && b.olderChatWaits(ctx, info.AgentID, chatID, msgOpt.QueuedItemID)
	// A direct send yields to older messages of its own chat that wait for
	// the agent or a run place, and joins the queue behind them: a place can
	// come free before the mailbox wakes, and the send would run first.
	if msgOpt.QueuedItemID == "" && msgOpt.QueueIfBusy && queueable(msgOpt, resend) {
		mailboxOwed = mailboxOwed || b.ownQueueWaits(ctx, info.AgentID, chatID) || b.placeWaitHolds(ctx, chatID)
	}
	// So does a message that was saved while the crew's environment was being
	// built: an older one of this chat already waits for a place.
	waitsBehind := userTurnSaved && !resend && msgOpt.QueuedItemID == "" && canWaitForPlace(info, msgOpt) && b.placeWaitHolds(ctx, chatID)
	mailboxOwed = mailboxOwed || waitsBehind
	admitted, full := !mailboxOwed, ledgerOpen
	// A release while chats wait in the agent's mailbox is reserved for
	// the mailbox (AgentRunLock.SetMailboxWaiting): only the item it picked
	// takes it, so a direct send cannot overtake the chat that has waited
	// longest (F6).
	mailboxPick := msgOpt.QueuedItemID != "" && b.mailbox.isPicked(msgOpt.QueuedItemID)
	// The check and the claim are one step: the place found free stays this
	// turn's while it saves the message and starts the container, and a send
	// that comes meanwhile waits instead of being refused at CreateRun.
	started := func() bool {
		b.ledger.admit.Lock()
		defer b.ledger.admit.Unlock()
		if admitted && usesHostChatAdmission(ctx, info) {
			canWait := msgOpt.QueuedItemID != "" || msgOpt.NetworkContinuation || (msgOpt.QueueIfBusy && b.queue != nil)
			switch verdict := b.ledgerAdmissionLocked(ctx, info.AgentID, chatID, canWait); verdict {
			case ledgerOpen:
			case ledgerSessionBusy:
				// The chat's own previous turn still holds its session
				// (finishing, or waiting for reconciliation): not a capacity
				// wait the ledger would wake. A queued item waits in the
				// mailbox; a direct send goes on, and BeginHostChat refuses it
				// with the explicit session message below (create durable run).
				admitted = msgOpt.QueuedItemID == "" && !msgOpt.NetworkContinuation
			case ledgerServerFull, ledgerCrewFull:
				admitted, full = false, verdict
			default:
				admitted = false
			}
		}
		if !admitted || !b.agentRunLock.TryStartChat(info.AgentID, mailboxPick) {
			return false
		}
		if usesHostChatAdmission(ctx, info) {
			b.holdPlaceLocked(info.AgentID)
		}
		return true
	}()
	if !started {
		if ws.StopRequested(ctx) {
			return stopBeforeStart()
		}
		if rerun != nil {
			return rerunRefusal(ws.RerunAgentBusy, "The agent is busy with another run. Try again once it is free.", rerun.revision)
		}
		b.logger.Info("rejecting send: agent already running (cross-surface)",
			"chat_id", chatID, "agent_id", info.AgentID, "user_id", userID)
		if msgOpt.NetworkContinuation {
			// Nobody resends a continuation by hand: leave it unsaved and
			// queued, and the network wake sweep starts it once the agent
			// is free.
			return fmt.Errorf("agent %s: %w: %w", info.AgentID, ErrAgentBusyElsewhere, ws.ErrAgentBusy)
		}
		// A queued message that lost the agent goes back to its queue
		// unsaved and waits for the agent's next release.
		if msgOpt.QueuedItemID != "" {
			b.waitInMailbox(info.AgentID, chatID)
			return fmt.Errorf("agent %s: %w: %w", info.AgentID, ErrAgentBusyElsewhere, ws.ErrAgentBusy)
		}
		// Serial mailbox (T-F01): a send whose agent works elsewhere is
		// accepted into this chat's durable queue and runs, in its own chat,
		// once the agent is free — but only when its client opted in
		// (queue_if_busy) and so understands message_queued. Every other
		// sender (CLI `crewship run`, older UIs, REST) keeps the agent_busy /
		// not_run refusal it relies on (#2416). A full or missing queue keeps
		// the refusal below too.
		if msgOpt.QueueIfBusy && b.queue != nil && !userTurnSaved && queueable(msgOpt, resend) && !instructionOnly &&
			askEnvelope == nil && pageContext == nil && documentCreation == nil && documentIteration == nil && artifactProject == nil && memoryReview == nil {
			queued, err := b.enqueueMessage(ctx, userID, chatID, info.AgentID, originalContent, msgOpt, true)
			if err == nil {
				turn.mailboxAgent = info.AgentID
				return queued
			}
			var duplicate *ws.MessageAlreadyAccepted
			if errors.As(err, &duplicate) {
				return duplicate
			}
			b.logger.Info("busy agent: send could not be queued", "chat_id", chatID, "error", err)
		}
		// The agent is free but the server or its crew has no run place
		// (F11): say so, since waiting for the agent would not help. The
		// refusal still matches ErrAgentBusy for callers that only retry.
		if waitsBehind {
			if waits, err := b.keepWaitingForPlace(ctx, info, userID, chatID, triggerMessageID, ledgerOpen, streamFn, msgOpt, resend, stopBeforeStart, nil); waits {
				return err
			}
		}
		if full != ledgerOpen {
			if userTurnSaved || resend {
				if waits, err := b.keepWaitingForPlace(ctx, info, userID, chatID, triggerMessageID, full, streamFn, msgOpt, resend, stopBeforeStart, nil); waits {
					return err
				}
			}
			cause, reason := capacityRefusal(full)
			refusal, _ := keepNotRun(fmt.Errorf("agent %s: %w: %w: %w", info.AgentID, cause, ErrAgentBusyElsewhere, ws.ErrAgentBusy), ws.ServerCapacityCode, reason)
			return refusal
		}
		// A work item parked for reconciliation does not free the agent on
		// its own: name it instead of asking the person to wait.
		busyReason := busyMessageReason(notRunAgentBusyReason, hasArtifactRefs)
		hold := b.reconciliationHold(ctx, info.AgentID, chatID, false)
		if hold != nil && !hasArtifactRefs {
			busyReason = heldNotice(hold, userID, false, true)
		}
		refusal, _ := keepNotRun(fmt.Errorf("agent %s: %w: %w", info.AgentID, ErrAgentBusyElsewhere, ws.ErrAgentBusy), "agent_busy", busyReason)
		return withReconciliationHold(refusal, hold, userID, false)
	}
	// The pump runs AFTER End releases the lock (not before — a pump while
	// still holding the claim would just see this agent as busy and requeue
	// right back), and on a FRESH context: this deferred call outlives the
	// request ctx HandleChatMessage runs under, same reasoning as
	// pumpAndDispatch's own context.Background() (internal/api). Nil
	// pumper (not wired, or a test) is a no-op — see assignmentPumper's
	// field doc.
	defer func() {
		// The chat's queue is settled while this turn still holds the
		// agent, so the release below hands the agent to the oldest waiting
		// message of any of its chats, this chat's next one included.
		b.settleQueueBeforeRelease(chatID, info.AgentID, turnErr)
		b.releasePlace(info.AgentID)
		b.agentRunLock.End(info.AgentID)
		if b.assignmentPumper != nil {
			b.assignmentPumper.PumpForAgent(context.Background(), info.AgentID)
		}
	}()
	// This turn owns the chat's run slot: its outcome decides whether the
	// chat's queue continues (B4, afterQueuedTurn).
	turn.claimed = true
	turn.agentID = info.AgentID
	if turn.itemStarted != nil {
		turn.itemStarted()
	}
	// A turn that won its agent ends the chat's mailbox wait before it is
	// saved: the rest of the queue now waits for this chat's run, and a
	// restart after the save pauses it like any queue behind an interrupted
	// run instead of running a saved item again (chatqueue.ClearAgentWait).
	// A queued item always clears; a direct send only when the agent has
	// chats in its mailbox, which may include this one.
	if b.queue != nil && (msgOpt.QueuedItemID != "" || b.mailbox.isPending(info.AgentID)) {
		clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
		err := b.queue.ClearAgentWait(clearCtx, chatID)
		cancel()
		if err != nil && msgOpt.QueuedItemID != "" {
			return fmt.Errorf("end the chat's mailbox wait: %w", err)
		}
		if err != nil {
			b.logger.Warn("cannot end the chat's mailbox wait", "chat_id", chatID, "error", err)
		}
	}

	// A rerun owns the run slot now: check it again against the transcript.
	// The older version is marked only once the new turn is saved (below),
	// so a failed save never hides the last turn.
	if rerun != nil {
		if err := b.recheckRerun(ctx, info, userID, chatID, msgOpt.Rerun, rerun); err != nil {
			return err
		}
	}

	// Agent IS responding (private chat, or @mentioned in a group) and this
	// send owns the run slot. Persist + broadcast the human turn now that
	// provisioning has cleared — unless the deferral above already saved and
	// acknowledged this exact turn before the build ran (#5559).
	alreadySaved := ((msgOpt.HumanResume || resend) && msgOpt.UserMessagePersisted && msgOpt.OriginalTriggerMessageID == triggerMessageID) || answerAgain
	// A turn saved at deferral was already counted then (below); the run's
	// own bookkeeping adds only what it writes itself (#5571).
	countTurn := func(c context.Context, delta int) error {
		if alreadySaved {
			delta--
		}
		if delta <= 0 {
			return nil
		}
		return b.resolver.IncrementMessageCount(c, chatID, delta)
	}
	if msgOpt.NetworkContinuation && ws.StopRequested(ctx) {
		return stopBeforeStart()
	}
	var persistErr error
	if !alreadySaved {
		persistErr = persistUserMsg()
		userTurnSaved = persistErr == nil
	} else if pageQuestion != nil {
		// A repeated run of a saved question is bound to it again.
		persistErr = recordPageQuestion()
	} else if answerAgain && openDocument != nil {
		b.recordCraftMessageDocument(ctx, info, triggerMessageID, openDocument, nil, nil)
	}
	if err := persistErr; err != nil {
		if errors.Is(err, ErrArtifactConsentStale) {
			return reportSavedSheetConsent()
		}
		var accepted *conversation.DocumentCreationAlreadyAccepted
		if errors.As(err, &accepted) || errors.Is(err, conversation.ErrDocumentCreationSubmissionConflict) {
			return err
		}
		if errors.Is(err, conversation.ErrDocumentCreationConsentUnconfirmed) {
			streamFn(ws.ChatEvent{Type: "error", Content: conversation.ErrDocumentCreationConsentUnconfirmed.Error()})
			return err
		}
		if errors.Is(err, artifacts.ErrCrewNotAllowed) {
			b.logger.Warn("artifact project refused by crew policy", "chat_id", chatID)
			streamFn(ws.ChatEvent{Type: "error", Content: artifacts.CrewNotAllowedMessage, Metadata: map[string]any{"code": artifacts.CodeCrewNotAllowed}})
			return fmt.Errorf("persist user message: %w", err)
		}
		if pageQuestion != nil && (errors.Is(err, ErrPageChatAccess) || errors.Is(err, ErrPageAskVersion)) {
			streamFn(ws.ChatEvent{Type: "error", Content: pageRefusalText(err, pageQuestion.Version)})
			return fmt.Errorf("persist user message: %w", err)
		}
		b.logger.Error("failed to persist user message", "error", err)
		streamFn(ws.ChatEvent{Type: "error", Content: "failed to save message"})
		return fmt.Errorf("persist user message: %w", err)
	}
	// The new turn is saved: mark the older version and tell the caller the
	// rerun is admitted.
	if rerun != nil {
		if err := b.commitRerun(ctx, userID, chatID, msgOpt.Rerun, rerun, triggerMessageID); err != nil {
			b.logger.Error("rerun saved but its older version not recorded", "chat_id", chatID, "error", err)
			streamFn(ws.ChatEvent{Type: "error", Content: "failed to save message"})
			return err
		}
		// Every open view of this chat learns which messages became older
		// versions before the new version streams.
		if len(rerun.supersede) > 0 {
			streamFn(ws.ChatEvent{Type: TurnSupersededEventType, Metadata: map[string]any{
				"message_ids":        rerun.supersede,
				"reason":             rerun.kind,
				"by_run_id":          rerun.runID,
				"trigger_message_id": triggerMessageID,
			}})
		}
	}
	if !alreadySaved {
		broadcastUserMsg()
	} else if resend && msgOpt.AcceptDocument != nil {
		// This turn was saved on its first attempt. Only the original sender
		// needs to know that the new attempt passed admission.
		if msgOpt.SendReservation != "" {
			if err := b.acceptDirectSend(ctx, msgOpt.SendReservation, triggerMessageID); err != nil {
				return fmt.Errorf("record resend acceptance: %w", err)
			}
			b.settleSendWait(msgOpt.SendReservation)
		}
		msgOpt.AcceptDocument()
	}

	b.autoTitle(ctx, chatID, content)
	ctx = savedContext{caller, ctx}
	if ws.StopRequested(ctx) {
		return b.recordStoppedStart(ctx, chatID, info.AgentID, streamFn, countTurn, context.Canceled)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		// The server is going down. The message is saved and nobody will run it.
		refusal, kept := keepNotRun(fmt.Errorf("the server stopped before the agent started: %w", context.Cause(ctx)), "runtime_unavailable", notRunRestartReason)
		if kept == nil && rerun == nil {
			b.RecordNotRun(ctx, chatID, triggerMessageID, notRunRestartReason)
		}
		streamFn(ws.ChatEvent{Type: "error", Content: notRunRestartReason, Metadata: withNotRun(nil, kept)})
		return refusal
	}

	// Look up cached container ID for this crew (avoids status noise on repeat messages)
	b.containerMu.RLock()
	containerID := b.containerCache[containerKey]
	b.containerMu.RUnlock()
	b.logger.Debug("container cache lookup", "crew_id", containerKey, "cached_id", containerID)

	// Verify cached container still exists and is running.
	// A stopped container (e.g. after network policy change) must be recreated.
	if containerID != "" && b.container != nil {
		status, err := b.container.ContainerStatus(ctx, containerID)
		if err != nil || (status != nil && status.State != "running" && status.State != "idle") {
			reason := "gone"
			if status != nil {
				reason = status.State
			}
			b.logger.Warn("cached container not usable, will recreate",
				"container_id", truncateID(containerID, 12), "state", reason)
			containerID = ""
			b.containerMu.Lock()
			delete(b.containerCache, containerKey)
			b.containerMu.Unlock()
		}
	}

	coldStart := containerID == ""

	memoryMB := info.MemoryMB
	if memoryMB <= 0 {
		memoryMB = b.cfg.DefaultMemoryMB
	}
	cpuVal := info.CPUs
	if cpuVal <= 0 {
		cpuVal = b.cfg.DefaultCPUs
	}

	runID := generateMsgID()
	if rerun != nil {
		// The supersede record already names this run as the new version.
		runID = rerun.runID
	}
	var runtimeUse *provider.RuntimeUse
	defer func() { runtimeUse.Release() }()
	if b.container != nil {
		if coldStart {
			b.logger.Info("creating container", "crew_slug", info.CrewSlug)
			streamFn(ws.ChatEvent{Type: "status", Content: "Starting container..."})
		}
		// One assembly, shared with the scheduler, the webhook handler and the
		// pipeline's agent step (crew_config.go). Sidecar services declared in
		// the crew's services_json are part of it, with env_refs resolved; the
		// provider starts them on the agent's network before the crew is
		// reported ready, so the agent's first DB call hits a live endpoint.
		cc, cfgErr := info.CrewRuntimeConfig(b.cfg.DefaultMemoryMB, b.cfg.DefaultCPUs)
		if cfgErr != nil {
			// services_json was validated on write, but a future schema bump or
			// DB tamper could still produce a body we can't decode. Surface as a
			// status, not a hard failure — the agent can still run, just without
			// its sidecars.
			b.logger.Warn("decode services_json", "crew_slug", info.CrewSlug, "error", cfgErr)
			streamFn(ws.ChatEvent{Type: "status", Content: "Sidecar services skipped (config invalid)"})
		}

		// Ask the provider what it will drop for this crew and say so, before
		// the crew starts believing otherwise (#1648). This generalises the
		// SidecarProvider check below, which did the same thing for exactly
		// one field. The REFUSED half needs no handling here: the provider
		// enforces it itself and it arrives as the error from
		// EnsureCrewRuntime, so a caller that forgets this block still cannot
		// start a crew whose containment control is unenforceable.
		support := provider.InspectCrewConfigSupport(b.container, cc)
		var reportedServices bool
		for _, msg := range support.DegradedMessages() {
			streamFn(ws.ChatEvent{Type: "status", Content: "Not honoured by this container provider — " + msg})
		}
		if len(support.Degraded) > 0 {
			b.logger.Warn("container provider drops crew config fields",
				"crew_slug", info.CrewSlug, "fields", support.Fields())
			for _, f := range support.Degraded {
				if f.Field == "Services" {
					reportedServices = true
				}
			}
		}

		// Attached AFTER the capability report on purpose. Every other field
		// that report covers is something the crew asked for and will not get;
		// this one is server plumbing the crew never named, so listing it as
		// "not honoured by this container provider" would put a line about our
		// own diagnostics in front of the user on every cold start. Both
		// providers deliver the one event the sink consumes.
		//
		// Its job: a start held for host capacity says so on the stream the
		// person waiting is already watching, instead of leaving
		// "Starting container..." on screen for up to thirty minutes (#1675).
		streamStatus := capacityHoldSink(streamFn)
		var recordUpgrade func(devcontainer.ProvisionEvent)
		if source, ok := b.provisioning.(interface {
			RuntimeProvisionSink(context.Context, string, string) func(devcontainer.ProvisionEvent)
		}); ok {
			recordUpgrade = source.RuntimeProvisionSink(ctx, info.CrewID, info.WorkspaceID)
		}
		var upgrading bool
		var receiptErr error
		prepareCtx, cancelPreparation := context.WithCancel(ctx)
		defer cancelPreparation()
		state := b.cfg.RuntimePreparationState
		upgradeEvent := func(ev devcontainer.ProvisionEvent) {
			ev.Detail = triggerMessageID
			if recordUpgrade != nil {
				recordUpgrade(ev)
			}
		}
		cc.ProvisionSink = func(ev devcontainer.ProvisionEvent) {
			if ev.Step == devcontainer.ProvStepRuntimeDrain || ev.Step == devcontainer.ProvStepRuntimeUpgrade {
				if !upgrading && state != nil {
					receiptErr = (runtimePreparation{Chat: chatID, Agent: info.AgentID, Run: runID}).persist(ctx, state, triggerMessageID)
					if receiptErr != nil {
						cancelPreparation()
					}
				}
				upgrading = true
				upgradeEvent(ev)
			}
			streamStatus(ev)
		}

		// The runtime container and the crew's sidecars come up as one step:
		// the sidecars start after the runtime (the crew bridge network has to
		// exist first) and before the crew is reported ready.
		use, _, err := b.crewStarter().StartUse(prepareCtx, cc, func(n crewstart.Notice) {
			// Only when the provider's own capability report didn't already
			// name Services — telling the user the same thing twice reads as
			// two separate faults.
			if n.Kind == crewstart.NoticeSidecarsUnsupported && reportedServices {
				return
			}
			streamFn(ws.ChatEvent{Type: "status", Content: n.Message})
		})
		runtimeUse = use
		cID := use.ContainerID()
		// The receipt and run overlap until the caller returns. After a crash,
		// recovery checks the durable run before publishing an interruption.
		if upgrading && state != nil && receiptErr == nil {
			defer func() {
				if clearErr := state.Delete(context.WithoutCancel(ctx), preparationBucket, triggerMessageID); clearErr != nil {
					b.logger.Error("clear runtime preparation", "reference", triggerMessageID, "error", clearErr)
				}
			}()
		}
		if receiptErr != nil {
			err = fmt.Errorf("record runtime preparation: %w", receiptErr)
		}
		if err != nil && ws.StopRequested(ctx) {
			if upgrading {
				upgradeEvent(devcontainer.ProvisionEvent{Phase: devcontainer.ProvisionPhase, Step: devcontainer.ProvStepRuntimeUpgrade, Status: devcontainer.ProvStatusFailed})
			}
			b.logger.Info("message stopped before its agent started", "chat_id", chatID, "agent_id", info.AgentID)
			return b.recordStoppedStart(ctx, chatID, info.AgentID, streamFn, countTurn, fmt.Errorf("ensure team runtime: %w", err))
		}
		if err != nil {
			if !upgrading && errors.Is(err, crewstart.ErrSidecarStart) {
				refusal, kept := keepNotRun(fmt.Errorf("ensure crew services: %w", err), "runtime_unavailable", notRunRuntimeReason)
				if errors.Is(refusal, ErrArtifactConsentStale) {
					return refusal
				}
				streamFn(ws.ChatEvent{Type: "error", Content: "failed to start sidecar services: " + err.Error(), Metadata: withNotRun(nil, kept)})
				return refusal
			}
			// Classify the cause into a closed set so the user gets an
			// actionable message + machine-readable code instead of the opaque
			// "failed to start agent container". The raw error still flows to
			// logs / the run record via the wrapped return below.
			code, msg := classifyCrewRuntimeError(err)
			podmanBindUnavailable := errors.Is(err, dockerutil.ErrPodmanBindViewUnavailable)
			if podmanBindUnavailable {
				msg += " Reference " + triggerMessageID + "."
			}
			if upgrading || errors.Is(err, provider.ErrRuntimeImageUpdatePending) {
				upgradeEvent(devcontainer.ProvisionEvent{Phase: devcontainer.ProvisionPhase, Step: devcontainer.ProvStepRuntimeUpgrade, Status: devcontainer.ProvStatusFailed})
				code = "runtime_update_pending"
				if !podmanBindUnavailable {
					msg = "The environment update could not finish safely. Contact support with reference " + triggerMessageID + "."
				}
				if errors.Is(err, provider.ErrRuntimeStorageUnverified) {
					code = "runtime_storage_unverified"
					msg = "The agent could not be started. The environment update stopped to preserve your crew's files. Ask your workspace administrator to verify the data mounts. Reference " + triggerMessageID + "."
				}
			}
			// The journal the message points to gets the cause, and the
			// person a short reason (doctor 2.0: links to the truth).
			startCause := runtimeStartCause(err)
			msg = withRuntimeStartCause(msg, startCause)
			b.recordRuntimeStartFailure(ctx, info, chatID, triggerMessageID, code, startCause, err)
			b.logger.Warn("ensure crew runtime failed", "phase", "runtime_admission", "reference", triggerMessageID, "workspace_id", info.WorkspaceID, "crew_id", info.CrewID, "agent_id", info.AgentID, "crew_slug", info.CrewSlug, "code", code, "error", err)
			// The daemon has no such image: whatever the provisioner
			// memoised about the local image set is wrong, and the next
			// provision must not answer cache_hit from it (#2431).
			if startFailedOnMissingImage(code, err) {
				if inv, ok := b.provisioning.(imageCacheInvalidator); ok {
					inv.InvalidateImageCache()
				}
			}
			notRunReason := notRunRuntimeReason
			if podmanBindUnavailable {
				// Keep the same safe guidance and reference after history reload.
				notRunReason = msg
			}
			refusal, kept := keepNotRun(fmt.Errorf("ensure team runtime: %w", err), "runtime_unavailable", notRunReason)
			if errors.Is(refusal, ErrArtifactConsentStale) {
				return refusal
			}
			streamFn(ws.ChatEvent{Type: "error", Content: msg, Metadata: withNotRun(map[string]any{"code": code}, kept)})
			return refusal
		}
		if upgrading {
			upgradeEvent(devcontainer.ProvisionEvent{Phase: devcontainer.ProvisionPhase, Step: devcontainer.ProvStepRuntimeUpgrade, Status: devcontainer.ProvStatusCompleted})
		}
		containerID = cID
		b.containerMu.Lock()
		b.containerCache[containerKey] = containerID
		b.containerMu.Unlock()
		// Hand the container to the stats collector so Crow's Nest's Resources
		// panel actually fills (without this, chat-driven runs — the main
		// path — would never produce container.metrics journal entries).
		b.orch.RegisterStatsContainer(containerID, info.CrewID, info.WorkspaceID)
		streamFn(ws.ChatEvent{Type: "status", Content: "Container ready"})
		b.logger.Info("team container ensured", "crew_id", info.CrewID, "container_id", truncateID(containerID, 12))
	} else if containerID == "" {
		refusal, kept := keepNotRun(fmt.Errorf("no container provider and no container ID"), "runtime_unavailable", notRunRuntimeReason)
		if errors.Is(refusal, ErrArtifactConsentStale) {
			return refusal
		}
		streamFn(ws.ChatEvent{Type: "error", Content: "container provider not configured", Metadata: withNotRun(nil, kept)})
		return refusal
	}
	b.deliverStagedUploads(ctx, info.CrewID, containerID)

	var toolSummaries []string
	// partAcc assembles the ordered, structured parts (text / thinking / tool
	// calls / tool results) of the assistant turn for faithful re-rendering on
	// reload. It works on the normalized AgentEvent stream, so it is identical
	// across CLI adapters. fullResponse/toolSummaries stay as the flattened
	// text + compact summary used for search and prompt-context recall.
	partAcc := conversation.NewPartAccumulator()

	// The files this turn names, resolved against the chat's stored uploads:
	// the agent text needs it to tell blob attachments by id, and B8 to pass
	// them natively. A file the run may not read (chatqueue.RunFileAudience,
	// the server doors' rule) is named only as unavailable and never read.
	turnStored := b.withholdUnreadable(ctx, info, userID, chatID, b.storedTurnAttachments(ctx, info, chatID, originalContent))
	req := info.ToAgentRunRequest(AgentRunOverrides{
		ChatID:      chatID,
		ContainerID: containerID,
		UserMessage: agentTurnContentWith(content, originalContent, info.AgentSlug, turnStored),
		LLMModel:    info.LLMModel,
		TimeoutSecs: info.TimeoutSecs,
		MemoryMB:    memoryMB,
		CPUs:        cpuVal,
		MaxTurns:    msgOpt.MaxTurns,
	})
	// P1a: a private chat's turn is told how many files the chat has and the
	// command that lists them — a count, never names or content.
	req.ChatFileCount = b.privateChatFileCount(ctx, info, userID, chatID)
	// P1b: one line naming the document open beside the chat when this
	// message was sent. Built from the pinned copy, so opening another
	// document during the run does not change it.
	req.OpenDocumentLine = openDocumentLine(openDocument)
	// B8: the files this turn names, verified against the chat's stored
	// uploads, for adapters that take them as native arguments.
	if msgOpt.NativeAttachments {
		req.Attachments = b.turnAttachments(info, turnStored)
	}
	req.StreamReasoning = msgOpt.StreamReasoning
	// This path's caller (ws.Client.handleSendMessage) already records the
	// whole turn on `session:{chatID}` — container-start status events, the
	// agent's output via streamFn, and the terminal error/done pair AFTER
	// RunAgent returns. Letting the orchestrator open a second recording
	// underneath it (#1823) would publish every agent event twice and close
	// the stream with a `done` while the turn is still finishing. The
	// orchestrator-level publication exists for the paths that have no such
	// caller: scheduler, webhook, routine step, agent-start IPC.
	req.SuppressSessionStream = true
	req = withoutMemoryForArtifacts(req, hasArtifactRefs)
	req.InteractiveChat = true
	req.RequireCompleteChatOutput = true
	// Chat v5 B5: tell the chat what the composed context holds and keep the
	// latest summary for an explicit request. The figures also go on the saved
	// answer so a reload shows them.
	var contextMeta map[string]any
	req.OnContextReport = func(report orchestrator.ContextReport) {
		contextMeta = contextReportMetadata(report)
		streamFn(ws.ChatEvent{Type: ContextReportEventType, Metadata: contextMeta})
		summary := ""
		if report.SummaryPersistable {
			summary = report.Summary
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := b.convStore.RecordContextSummary(saveCtx, chatID, runID, report.SummarizedMessages, summary); err != nil {
			b.logger.Warn("record context summary failed", "chat_id", chatID, "run_id", runID, "error", err)
		}
	}

	// Only show "Starting agent..." on cold start (first message, container freshly created).
	// On subsequent messages the container is warm — no progress noise.
	if coldStart {
		streamFn(ws.ChatEvent{Type: "status", Content: "Starting agent..."})
	}

	logBuf := logcollector.NewOutputBuffer(b.logWriter, info.CrewID, info.AgentSlug)
	defer logBuf.Close()

	// The shared buffering handler owns the uniform per-event work:
	// accumulating assistant text, capturing the final "result" metadata,
	// and appending a LogEntry to logBuf. The wrapper below layers on the
	// chat-only extras (live streaming, structured part assembly, tool
	// summaries) and runs them BEFORE the base handler to preserve the
	// previous ordering.
	base, acc := orchestrator.NewBufferingHandler(orchestrator.BufferingHandlerOpts{
		LogBuf:            logBuf,
		AgentSlug:         info.AgentSlug,
		AccumulateText:    true,
		CaptureResultMeta: true,
		OnLogError: func(err error) {
			b.logger.Debug("log write error", "error", err)
		},
	})

	originalStream := streamFn
	streamFn = func(event ws.ChatEvent) {
		metadata := map[string]any{"run_id": runID, "trigger_message_id": triggerMessageID}
		if existing, ok := event.Metadata.(map[string]any); ok {
			for key, value := range existing {
				metadata[key] = value
			}
		}
		metadata["run_id"] = runID
		metadata["trigger_message_id"] = triggerMessageID
		event.Metadata = metadata
		originalStream(event)
	}
	turnCounts := &turnStepCounter{}
	contextCompacted := false
	var lastTextAt time.Time
	firstTextSent := false
	handler := func(event orchestrator.AgentEvent) {
		// B5/V14: what the runtime reports the model read replaces nothing in
		// the estimate; it rides beside it on the context report.
		// The runtime compacted the conversation: the next measured figure
		// may be smaller and is real (the event itself flows on).
		if orchestrator.IsContextCompactionEvent(event) {
			contextCompacted = true
		}
		if tokens, scope, ok := orchestrator.ContextUsageFromEvent(event); ok {
			if contextMeta != nil {
				if next, changed := withMeasuredContext(contextMeta, tokens, scope, contextCompacted); changed {
					contextMeta = next
					contextCompacted = false
					streamFn(ws.ChatEvent{Type: ContextReportEventType, Metadata: contextMeta})
				}
			}
			return
		}
		// Stamp the RESOLVED model onto the terminal result event.
		//
		// The result event carries `model_usage`, a map keyed by every model
		// the turn touched — which includes the small housekeeping model
		// Claude Code uses for its own bookkeeping, not just the one the agent
		// reasons with. It carries no scalar model of its own, so the client
		// was left picking a key out of that map, and encoding/json emits map
		// keys in sorted order: "claude-haiku-4-5-…" sorts before
		// "claude-opus-5", so the footer reliably showed the housekeeping
		// model and an operator asking "which model is this agent on?" got the
		// wrong answer from the one place in the UI that claims to say.
		//
		// The accumulator already holds the authoritative value from the
		// system/init event, which always precedes result, and
		// MergeRunAccumulator already writes that same value to the durable
		// run row — so this makes the live badge agree with the record instead
		// of disagreeing with it.
		turnCounts.observe(event)
		if event.Type == "text" {
			lastTextAt = time.Now()
		}
		if event.Type == "result" {
			if meta, ok := event.Metadata.(map[string]interface{}); ok {
				if resolved := acc.ResolvedModel(); resolved != "" {
					meta["model"] = resolved
				}
				// Chat v5 V6: the end-of-reply line "time · steps · retries
				// · cost". The same map is kept in run_results, so a reload
				// shows the counts too.
				turnCounts.stamp(meta)
			}
		}
		streamFn(ws.ChatEvent{
			Type:     event.Type,
			Content:  event.Content,
			Metadata: event.Metadata,
		})
		if !firstTextSent && event.Type == "text" && strings.TrimSpace(event.Content) != "" {
			firstTextSent = true
			launch.mark("first_text", "run_id", runID)
		}
		// Assemble the structured parts for faithful re-rendering. The
		// accumulator itself decides which event types are content parts
		// (text/thinking/tool_call/tool_result/image) and ignores transport
		// events (status/system/result/error).
		partAcc.Add(event.Type, event.Content, event.Metadata)
		// Track tool calls for conversation context (compact summary, not full output).
		if event.Type == "tool_call" {
			toolSummaries = append(toolSummaries, fmt.Sprintf("[tool: %s]", event.Content))
		}
		if event.Type == "tool_result" {
			truncated := event.Content
			if len(truncated) > 200 {
				truncated = truncated[:200] + "..."
			}
			toolSummaries = append(toolSummaries, fmt.Sprintf("[result: %s]", truncated))
		}
		base(event)
	}

	// E0: the orchestrator derives this run's tmux session and its /tmp args /
	// env / FIFO / exit files from RunID. Set from the id this path already
	// mints for CreateRun and journal.WithRunID, so a chat turn and a
	// concurrent routine/webhook run of the same agent no longer share them.
	if hasArtifactRefs {
		admitted := len(artifactRefs) == 1 && b.orch.GridCraftMCPReadEnabled(ctx, req.AgentID, req.CrewID, req.CLIAdapter)
		apps, toolless := b.craftAttachedApps(ctx, info, artifactRefs)
		req.UserMessage, req.GridCraftMCPRead = AttachedCraftRun(req.UserMessage, artifactRefs, apps, toolless, admitted)
	} else if artifactProject != nil {
		req.UserMessage = artifactProjectRunPrompt(content, artifactProject)
	} else if memoryReview != nil {
		req.UserMessage = b.memoryReviewPrompt(ctx, chatID, triggerMessageID, content, memoryReview)
	} else {
		req.UserMessage = attachmentTurnPrompt(req.UserMessage, content, msgOpt, turnStored)
	}
	req.RunID = runID
	runMeta := map[string]interface{}{
		"cli_adapter": info.CLIAdapter,
		"crew_id":     info.CrewID,
		"crew_slug":   info.CrewSlug,
		"agent_slug":  info.AgentSlug,
		"tags":        []string{"chat", info.CLIAdapter},
	}
	if req.GridCraftMCPRead {
		runMeta["gridcraft_mcp_read"] = true
	}
	if documentCreation != nil {
		runMeta["document_creation_intent"] = documentCreation
	}
	if documentIteration != nil {
		runMeta["document_iteration_intent"] = documentIteration
	}
	if artifactProject != nil {
		runMeta["artifact_project_intent"] = artifactProject
	}
	if memoryReview != nil {
		runMeta[MemoryReviewMetadataKey] = memoryReview
	}
	ctx = runauthority.WithTriggerMessage(ctx, triggerMessageID)
	ctx = chataudience.WithReceipt(ctx, info.HumanAuthority)
	if usesHostChatAdmission(ctx, info) {
		ctx = WithHostChatWorkAdmission(ctx)
	}
	if msgOpt.HumanResume && msgOpt.NetworkContinuation && msgOpt.UserMessagePersisted {
		if !alreadySaved || msgOpt.QueuedItemID == "" || triggerMessageID != conversation.NetworkContinuationMessageID(msgOpt.QueuedItemID) {
			return chatqueue.ErrNetworkContinuationUnavailable
		}
		ctx = context.WithValue(ctx, networkContinuationAdmissionKey{}, msgOpt.QueuedItemID)
	}
	if ws.StopRequested(ctx) {
		return b.recordStoppedStart(ctx, chatID, info.AgentID, streamFn, countTurn, context.Canceled)
	}
	if err := b.resolver.CreateRun(ctx, runID, info.AgentID, chatID, info.WorkspaceID, "USER", runMeta); err != nil {
		b.logger.Error("failed to create durable run record", "error", err)
		if errors.Is(err, chatqueue.ErrNetworkContinuationUnavailable) {
			const reason = "The saved network continuation is no longer available."
			b.RecordNotRun(ctx, chatID, triggerMessageID, reason)
			streamFn(ws.ChatEvent{Type: "error", Content: reason, Metadata: map[string]any{"code": chatqueue.NetworkContinuationUnavailableCode}})
			return fmt.Errorf("create durable run: %w", err)
		}
		if errors.Is(err, ErrChatCapacityUnavailable) {
			// The ledger gave the slot to other work after the admission
			// check above, while the turn was being saved. The saved
			// message is kept as not run ("Send again"), never left
			// without an answer, and the chat waits in the mailbox so the
			// rest of its queue starts once the slot frees.
			// A fresh probe tells a full server or crew (server_capacity)
			// from an agent busy with other work.
			verdict := ledgerOpen
			if usesHostChatAdmission(ctx, info) {
				verdict = b.ledgerAdmission(ctx, info.AgentID, chatID, true)
			}
			if verdict == ledgerSessionBusy {
				// The chat's own previous turn is still finishing or awaits
				// reconciliation. Nothing frees the place on its own, so the
				// chat does not wait in the mailbox: the message is kept as
				// not run, the chat's queue pauses, and the person is told
				// why instead of being shown a busy agent.
				// A turn parked for reconciliation does not finish shortly:
				// name it and the commands that end it.
				sessionReason, sessionNotice := notRunSessionBusyReason, chatSessionBusyNotice
				eventMeta := map[string]any{"code": ChatCapacityUnavailableCode}
				if hold := b.reconciliationHold(ctx, info.AgentID, chatID, true); hold != nil {
					sessionReason, sessionNotice = heldNotice(hold, userID, true, true), heldNotice(hold, userID, true, false)
					eventMeta["work_id"] = hold.WorkID
				}
				refusal, kept := keepNotRun(fmt.Errorf("create durable run: %w: %v", ErrChatSessionBusy, err), notRunSessionBusyCode, sessionReason)
				if errors.Is(refusal, ErrArtifactConsentStale) {
					return refusal
				}
				streamFn(ws.ChatEvent{Type: "error", Content: sessionNotice, Metadata: withNotRun(eventMeta, kept)})
				return refusal
			}
			b.waitInMailbox(info.AgentID, chatID)
			turn.mailboxAgent = info.AgentID
			if verdict == ledgerServerFull || verdict == ledgerCrewFull {
				if userTurnSaved || resend {
					if waits, err := b.keepWaitingForPlace(ctx, info, userID, chatID, triggerMessageID, verdict, streamFn, msgOpt, resend, stopBeforeStart, err); waits {
						return err
					}
				}
				cause, reason := capacityRefusal(verdict)
				refusal, kept := keepNotRun(fmt.Errorf("create durable run: %w: %w: %w", err, cause, ws.ErrAgentBusy), ws.ServerCapacityCode, reason)
				if errors.Is(refusal, ErrArtifactConsentStale) {
					return refusal
				}
				notice, eventMeta := "The server has no free place to run agents right now, so this message did not run. Send it again in a moment.", map[string]any{"code": ws.ServerCapacityCode}
				if verdict == ledgerCrewFull {
					notice, eventMeta[ws.CapacityScopeKey] = reason, ws.CapacityScopeCrew
				}
				streamFn(ws.ChatEvent{Type: "error", Content: notice, Metadata: withNotRun(eventMeta, kept)})
				return refusal
			}
			busyReason := busyMessageReason(notRunAgentBusyReason, hasArtifactRefs)
			busyNotice := "The agent is busy with other work, so this message did not run. Send it again once the agent is free."
			eventMeta := map[string]any{"code": ChatCapacityUnavailableCode}
			hold := b.reconciliationHold(ctx, info.AgentID, chatID, false)
			if hold != nil {
				if !hasArtifactRefs {
					busyReason = heldNotice(hold, userID, false, true)
				}
				busyNotice = heldNotice(hold, userID, false, false)
				eventMeta["work_id"] = hold.WorkID
			}
			refusal, kept := keepNotRun(fmt.Errorf("create durable run: %w: %w", err, ws.ErrAgentBusy), "agent_busy", busyReason)
			if errors.Is(refusal, ErrArtifactConsentStale) {
				return refusal
			}
			streamFn(ws.ChatEvent{Type: "error", Content: busyNotice, Metadata: withNotRun(eventMeta, kept)})
			return withReconciliationHold(refusal, hold, userID, false)
		}
		streamFn(ws.ChatEvent{Type: "error", Content: "failed to start a durable run"})
		return fmt.Errorf("create durable run: %w", err)
	}
	b.releasePlace(info.AgentID)
	b.ledgerTurnStarted(info.AgentID, chatID)
	if host, ok := b.queueHost.(interface{ AnnounceRun(chatID, runID string) }); ok {
		host.AnnounceRun(chatID, runID)
	}
	// Put the run on the context so every journal entry emitted beneath it
	// inherits trace_id = runID. The orchestrator's JournalEntry has no
	// TraceID field of its own — it reads the id from here — so without this
	// every entry it writes during a chat run (exec.command,
	// chat.agent_response, run.session_init, sidecar.stale) landed unlinked,
	// and `crewship journal --run-id <id>` answered nothing for a chat run
	// while working fine for an assignment (assignments_run.go does the same
	// stamping). run.started/run.completed were the only linked rows because
	// the API layer sets TraceID itself.
	ctx = journal.WithRunID(ctx, runID)

	startedAt := time.Now()
	// The run slot was already claimed (tryMarkRunStart, above) before
	// container setup began — this keeps the chat marked "in flight" for
	// the whole call so a steering message arriving mid-turn (POST
	// /chats/{id}/steer) is detected and QUEUED instead of racing a second
	// Exec into the same container. Released via the defer registered there.
	req.RuntimeUse = runtimeUse
	var capturedCompletedAt string
	var observedTerminalAfterStop bool
	req.ObservedTerminalAfterStop = func() { observedTerminalAfterStop = true }
	req.CapturedExit = func(at string) { capturedCompletedAt = at }
	var observedEnd string
	req.ObservedEnd = func(at string) { observedEnd = at }
	// OnExecStarted runs only after a successful provider exec. This measures
	// transport startup, not the CLI inside a possible shell wrapper.
	req.OnExecStarted = func(string) { launch.mark("exec_started", "run_id", runID) }
	runCtx, chatWork := b.bindHostChatWork(ctx, &req, runID)
	defer chatWork.Close()
	auditEnabled, auditErr := b.convStore.BeginRunAuditWithPrivacy(runCtx, chatID, runID, req.StrictContentPrivacyEnabled())
	auditIncomplete := false
	if auditEnabled {
		req.RecordChatAudit = func(ctx context.Context, status string, wire []byte) error {
			err := b.convStore.FinishRunAudit(ctx, chatID, runID, status, wire)
			auditIncomplete = status == conversation.RunAuditIncomplete || err != nil
			return err
		}
	}
	// The package inventory waits until this turn is settled: the reply must
	// not be lost, or held back, while the container lists its packages.
	settled := make(chan struct{})
	defer close(settled)
	req.InventoryAfter = settled
	var runErr error
	if auditErr != nil {
		b.logger.Warn("cannot start durable chat audit", "run_id", runID, "error", auditErr)
		runErr = orchestrator.ErrRunOutputIncomplete
	} else {
		spans := b.orch.ChatSpanRecorder(runCtx, req)
		runErr = b.orch.RunAgent(runCtx, req, func(event orchestrator.AgentEvent) {
			spans.Observe(event)
			handler(event)
		})
		spans.Finish()
	}
	runReturnedAt := time.Now()
	chatWork.Stop()
	// Settlement keeps the turn's own context. Only a work-item stop that was
	// delivered before the run returned, and that the run reported, makes
	// the stopped run context the one settlement branches on (#4799).
	if runErr != nil && (chatWork.StopDelivered() || errors.Is(runErr, orchestrator.ErrExecutionStopConfirmed)) {
		ctx = runCtx
	}
	// A stop that came after the last output must not lose the finished reply.
	if observedTerminalAfterStop || runErr == nil && ctx.Err() != nil {
		terminalCtx, terminalCancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
		defer terminalCancel()
		ctx = terminalCtx
	}

	updateRun := func(ctx context.Context, id, status string, exitCode *int, message *string, metadata map[string]interface{}) error {
		ctx = chatWork.completionContext(ctx, runErr)
		return UpdateEndedRun(ctx, b.resolver, id, status, exitCode, message, metadata, capturedCompletedAt, observedEnd)
	}

	// Bill the ledger before branching on runErr, the way the scheduler does.
	// A run that spent money and then failed spent the money: #1950 taught
	// every terminal branch to record the cost on the run record, but billing
	// stayed on the COMPLETED branch, so `crewship run get` showed the spend
	// while the paymaster ledger showed nothing — budget enforcement
	// under-counting on exactly the runs that burn tokens without producing an
	// answer (#1954). Best-effort by contract: never fails the turn.
	//
	// The model is session-init ground truth when the CLI reported one,
	// otherwise the requested one; ResultUsageForLedger returns ok=false when
	// there is no usage to bill, so a run that never reached the API bills
	// nothing.
	//
	// The write is DETACHED from ctx. ctx is the per-turn run context, and Stop
	// cancels it (ws.Client.handleCancelMessage); IPCResolver.RecordCost builds
	// its POST with http.NewRequestWithContext, so on a cancelled context the
	// request dies before it leaves the process and the spend survives only as
	// the WARN below — the very under-counting this hoist removed, moved from
	// failed runs to cancelled ones. WithoutCancel keeps the values on ctx (the
	// run id stamped above, trace/auth) and drops only the cancellation; the
	// timeout bounds the now-unparented call. Same shape the CANCELLED branch
	// below uses for its own writes, and the same one crew_sidecar_teardown.go
	// uses for post-request cleanup.
	if usage, ok := ResultUsageForLedger(info.WorkspaceID, info.CrewID, info.AgentID,
		orchestrator.EffectiveModel(acc, info.LLMModel), acc.MeteredResultMeta()); ok {
		costCtx, costCancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
		if err := b.resolver.RecordCost(costCtx, usage); err != nil {
			b.logger.Warn("failed to record run cost usage", "run_id", runID, "error", err)
		}
		costCancel()
	}
	logErr := logBuf.Finish()
	if logErr != nil {
		b.logger.Warn("failed to finish agent audit log", "run_id", runID, "error", logErr)
		if runErr == nil {
			runErr = orchestrator.ErrRunOutputIncomplete
		}
	}
	if runErr != nil {
		var outputErr *orchestrator.RunOutputError
		_ = errors.As(runErr, &outputErr)
		if errors.Is(runErr, orchestrator.ErrHostCaptureUnconfirmed) || errors.Is(runErr, orchestrator.ErrDetachedStillRunning) || (errors.Is(runErr, orchestrator.ErrDetachedExecStopped) && ctx.Err() != context.Canceled) {
			// Preserve partial replies when the observer or execution detaches. An
			// unconfirmed outcome remains nonterminal; a confirmed stop falls
			// through to normal failure/cancellation bookkeeping below.
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
			defer cleanCancel()
			if outputErr != nil && outputErr.DeadlineSource == orchestrator.RunDeadlineAgent && errors.Is(runErr, orchestrator.ErrDetachedStillRunning) && !ws.StopRequested(ctx) {
				// Whatever becomes of the process, the limit ended this reply.
				// The later end of the run finds it explained and adds nothing.
				_, message, fields := chatOutputFailure(outputErr)
				b.persistInBandFailureTurn(journal.WithRunID(cleanCtx, runID), chatID, info, acc.Text(), partAcc.Parts(), partAcc.Results(), message, alreadySaved)
				fields["run_id"] = runID
				streamFn(ws.ChatEvent{Type: "error", Content: message, Metadata: fields})
			} else if acc.Text() != "" || len(partAcc.Parts()) > 0 {
				repliedAt := time.Now().UTC()
				_ = b.convStore.Append(cleanCtx, chatID, conversation.Message{
					RunID:      runID,
					ID:         generateMsgID(),
					AgentID:    info.AgentID,
					Role:       conversation.RoleAssistant,
					Content:    acc.Text(),
					Parts:      partAcc.Parts(),
					RunResults: partAcc.Results(),
					Timestamp:  repliedAt,
				})
				_ = countTurn(cleanCtx, 2)
				b.notifyReply(cleanCtx, chatID, userID, info, acc.Text(), repliedAt)
			} else {
				_ = countTurn(cleanCtx, 1)
			}
			if errors.Is(runErr, orchestrator.ErrHostCaptureUnconfirmed) || errors.Is(runErr, orchestrator.ErrDetachedStillRunning) {
				reason := "detached_still_running"
				if errors.Is(runErr, orchestrator.ErrHostCaptureUnconfirmed) {
					reason = "host_capture_unconfirmed"
				}
				if chatWork != nil {
					message := "host observer ended without confirmed process exit"
					meta := terminalRunMeta(startedAt, acc, nil)
					if outputErr != nil {
						meta["observer_reason"] = outputErr.Reason
					}
					// This parks custody for protected retained-output recovery; the
					// API refuses terminal projection until actual exit is recovered.
					_ = updateRun(cleanCtx, runID, "FAILED", nil, &message, meta)
				}
				b.logger.Warn("chat observer ended without a confirmed execution outcome; leaving the run nonterminal",
					"chat_id", chatID, "run_id", runID, "error", runErr)
				// End only this observer stream. Protected retained output owns
				// later settlement even if the observer context was cancelled.
				streamFn(ws.ChatEvent{Type: "done", Metadata: map[string]any{"reason": reason}})
				if ws.StopRequested(ctx) {
					// The stream is over; who asked for the stop still needs its outcome.
					if errors.Is(runErr, orchestrator.ErrStopUnsupported) {
						return ws.ErrStopUnsupported
					}
					if errors.Is(runErr, orchestrator.ErrStopRefused) {
						return ws.ErrStopRefused
					}
					return ws.ErrStopUnconfirmed
				}
				return nil
			}
		}
		// If context was cancelled (user pressed stop), don't emit error -- the hub
		// sends a clean "done" event. Emitting error here would cause an error flash.
		if ctx.Err() == context.Canceled || errors.Is(runErr, orchestrator.ErrAgentStopped) {
			b.logger.Info("run cancelled", "run_id", runID, "chat_id", chatID, "duration_ms", time.Since(startedAt).Milliseconds())
			cancelMsg := "cancelled"
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), ledgerWriteTimeout)
			defer cleanCancel()
			meta := terminalRunMeta(startedAt, acc, map[string]any{"reason": orchestrator.RunOutputCanceled})
			if errors.Is(runErr, orchestrator.ErrAgentStopped) {
				meta["stop_origin"] = "agent_stop"
			}
			commandMayFinish := errors.Is(runErr, orchestrator.ErrStoppedCommandMayFinish)
			if commandMayFinish {
				meta["command_may_finish"] = true
			}
			var confirmedStatus string
			var terminalErr error
			if updater, ok := b.resolver.(RunOutcomeUpdater); ok {
				confirmedStatus, terminalErr = updater.UpdateRunOutcome(chatWork.completionContext(cleanCtx, runErr), runID, "CANCELLED", nil, &cancelMsg, meta, capturedCompletedAt)
			} else {
				// A legacy resolver can record the request but cannot attest
				// that idempotency/work projection actually chose CANCELLED.
				terminalErr = updateRun(cleanCtx, runID, "CANCELLED", nil, &cancelMsg, meta)
			}
			if err := terminalErr; err != nil {
				b.logger.Warn("failed to update run status", "run_id", runID, "status", "CANCELLED", "error", err)
			}
			// Persist whatever the run produced before it was stopped so the
			// partial reply is never silently dropped. An agent that a person
			// stopped before it had written anything leaves an empty reply:
			// without it the chat would show only the person's message after a
			// reload, and nothing about the stop. It counts as no message.
			hasReply := acc.Text() != "" || len(partAcc.Parts()) > 0
			byPerson := ws.StopRequested(runCtx) || errors.Is(runErr, orchestrator.ErrAgentStopped)
			repliedAt := time.Now().UTC()
			if hasReply || byPerson {
				partialID := generateMsgID()
				// Chat v5 B2: the person stopped this reply. The flag lets every
				// view label it "Stopped" after a reload, not only the live one.
				partialMeta := map[string]any{InterruptedMetadataKey: true}
				if contextMeta != nil {
					partialMeta["context"] = contextMeta
				}
				appendErr := b.convStore.Append(cleanCtx, chatID, conversation.Message{
					RunID:      runID,
					ID:         partialID,
					AgentID:    info.AgentID,
					Role:       conversation.RoleAssistant,
					Content:    acc.Text(),
					Parts:      partAcc.Parts(),
					RunResults: partAcc.Results(),
					Metadata:   partialMeta,
					Timestamp:  repliedAt,
				})
				if appendErr == nil {
					saved := map[string]any{"message_id": partialID, InterruptedMetadataKey: true, "replied_at": repliedAt.Format("2006-01-02T15:04:05.000Z")}
					if rev, err := b.convStore.Revision(cleanCtx, chatID); err == nil {
						saved["revision"] = rev
					}
					streamFn(ws.ChatEvent{Type: MessageSavedEventType, Metadata: saved})
				}
			}
			// A partial reply counts as "a reply landed" for the
			// never-miss-a-reply projection too; an empty one does not.
			if hasReply {
				_ = countTurn(cleanCtx, 2)
				b.notifyReply(cleanCtx, chatID, userID, info, acc.Text(), repliedAt)
			} else {
				_ = countTurn(cleanCtx, 1)
			}
			if terminalErr == nil && confirmedStatus == "CANCELLED" && errors.Is(runErr, orchestrator.ErrExecutionStopConfirmed) {
				var left error
				if commandMayFinish {
					left = ws.ErrCommandMayFinish
				}
				return fmt.Errorf("run agent: %w", errors.Join(ws.ErrRunCancelled, left, runErr))
			}
			if errors.Is(runErr, orchestrator.ErrAgentStopped) {
				return fmt.Errorf("run agent: %w", errors.Join(ws.ErrRunStopped, runErr))
			}
			return fmt.Errorf("run agent: %w", runErr)
		}

		if outputErr != nil && !outputErr.FinishedAt.IsZero() {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
			defer cancel()
			status, message, fields := chatOutputFailure(outputErr)
			if errors.Is(runErr, orchestrator.ErrStoppedCommandMayFinish) {
				message += leftCommandNote
				fields["command_may_finish"] = true
			}
			if auditIncomplete || logErr != nil || errors.Is(runErr, orchestrator.ErrRunOutputIncomplete) {
				fields["audit_incomplete"] = true
			}
			if capturedCompletedAt == "" {
				if _, ok := b.resolver.(CompletionTimeUpdater); ok {
					capturedCompletedAt = outputErr.FinishedAt.Format(time.RFC3339Nano)
				}
			}
			if err := updateRun(cleanCtx, runID, status, outputErr.ExitCode, &message, terminalRunMeta(startedAt, acc, fields)); err != nil {
				b.logger.Warn("failed to update run status", "run_id", runID, "reason", outputErr.Reason, "error", err)
			}
			b.persistInBandFailureTurn(cleanCtx, chatID, info, acc.Text(), partAcc.Parts(), partAcc.Results(), message, alreadySaved)
			fields["run_id"] = runID
			streamFn(ws.ChatEvent{Type: "error", Content: message, Metadata: fields})
			return fmt.Errorf("run agent: %w", runErr)
		}

		errMsg := runErr.Error()
		var failureMeta map[string]any
		if errors.Is(runErr, orchestrator.ErrRunOutputIncomplete) {
			failureMeta = map[string]any{"reason": "run_record_incomplete"}
		} else if credID := rejectedCredentialID(runErr, info); credID != "" {
			// The run record names the refused credential by id so the server
			// can note the refusal against it; the chat message does not.
			failureMeta = map[string]any{"reason": credentialRejectedCode, "credential_id": credID}
		}
		if err := updateRun(ctx, runID, "FAILED", nil, &errMsg, terminalRunMeta(startedAt, acc, failureMeta)); err != nil {
			b.logger.Warn("failed to update run status", "run_id", runID, "error", err)
		}
		code, msg, meta := classifyAdapterExecError(runErr)
		if rejected, rmeta := rejectedCredentialMessage(runErr, info); rejected != "" {
			code, msg, meta = credentialRejectedCode, rejected, rmeta
		}
		if meta != nil {
			meta["code"] = code
			b.logger.Warn("agent exec failed", "chat_id", chatID, "code", code, "error", runErr)
		}
		// Save one partial reply with the same explanation used in the live
		// error, including when both the exit and output record failed.
		if meta != nil || errors.Is(runErr, orchestrator.ErrAgentInBandFailure) || errors.Is(runErr, orchestrator.ErrRunOutputIncomplete) {
			saved := b.persistInBandFailureTurn(ctx, chatID, info, acc.Text(), partAcc.Parts(), partAcc.Results(), msg, alreadySaved)
			if auditEnabled && saved && logErr == nil && errors.Is(runErr, orchestrator.ErrAgentInBandFailure) {
				if err := b.convStore.PublishRunAudit(ctx, chatID, runID); err != nil {
					b.logger.Warn("failed to publish chat audit", "run_id", runID, "error", err)
				}
			}
		}
		streamFn(ws.ChatEvent{Type: "error", Content: msg, Metadata: meta})
		return fmt.Errorf("run agent: %w", runErr)
	}

	// Issue #545 — the run finished "successfully" but emitted ZERO output
	// (no text, no tool activity, no image). Causes: a safety refusal the
	// adapter swallowed, prompt-budget pressure pushing the response to 0
	// tokens, or the agent CLI exiting cleanly with no stdout. Silence here
	// is indistinguishable from a broken app, so surface it explicitly on
	// BOTH surfaces: an error event (then a terminal done) for live
	// viewers, and a persisted system/error turn so a later reload shows
	// the failure too. The run is recorded FAILED, not COMPLETED — a run
	// that answered nothing didn't complete anything.
	if acc.Text() == "" && len(partAcc.Parts()) == 0 {
		b.logger.Warn("agent run produced no output; surfacing error to chat (#545)",
			"chat_id", chatID, "run_id", runID, "agent_slug", info.AgentSlug)
		noOutputErr := "agent returned no output (#545)"
		if err := updateRun(ctx, runID, "FAILED", nil, &noOutputErr, terminalRunMeta(startedAt, acc, map[string]interface{}{
			"reason": "no_output",
		})); err != nil {
			b.logger.Warn("failed to update run status", "run_id", runID, "error", err)
		}
		if err := b.convStore.Append(ctx, chatID, conversation.Message{
			RunID:     runID,
			ID:        generateMsgID(),
			AgentID:   info.AgentID,
			Role:      conversation.RoleSystem,
			Content:   noOutputChatMessage,
			Parts:     []conversation.Part{{Type: "error", Content: noOutputChatMessage}},
			Timestamp: time.Now().UTC(),
		}); err != nil {
			b.logger.Error("failed to persist no-output error turn", "error", err, "chat_id", chatID)
		}
		if err := countTurn(ctx, 2); err != nil {
			b.logger.Warn("failed to update message count", "chat_id", chatID, "error", err)
		}
		streamFn(ws.ChatEvent{
			Type:     "error",
			Content:  noOutputChatMessage,
			Metadata: map[string]any{"reason": "no_output"},
		})
		streamFn(ws.ChatEvent{Type: "done", Content: ""})
		return nil
	}

	exitCode := 0
	completedMeta := map[string]interface{}{
		"duration_ms": time.Since(startedAt).Milliseconds(),
	}
	if auditIncomplete {
		completedMeta["audit_incomplete"] = true
	}
	// The ledger was billed right after the run (see above), so this only has
	// to stamp the record.
	orchestrator.MergeRunAccumulator(completedMeta, acc, info.LLMModel)

	// Build compact tool summary for conversation context (cap at 10 entries
	// — keep the comment honest with the slice bound below to avoid future
	// edits "fixing" the wrong side).
	var toolSummary string
	if len(toolSummaries) > 10 {
		toolSummary = strings.Join(toolSummaries[:10], "\n") + fmt.Sprintf("\n...and %d more", len(toolSummaries)-10)
	} else if len(toolSummaries) > 0 {
		toolSummary = strings.Join(toolSummaries, "\n")
	}

	repliedAt := time.Now().UTC()
	assistantMessageID := generateMsgID()
	// The setup agent has no write tools. Its only structured output is a
	// hidden, narrowly validated template suggestion in its final text. Put
	// that suggestion on both durable message metadata (reload/history) and
	// the terminal done event (the live chat) so the proposal card is not
	// timing-dependent. Ordinary agents can never emit this metadata: the
	// extractor is additionally pinned to the reserved setup-agent slug.
	assistantMetadata := onboardingProposalMetadata(info.AgentSlug, acc.Text())
	if contextMeta != nil {
		if assistantMetadata == nil {
			assistantMetadata = map[string]any{}
		}
		assistantMetadata["context"] = contextMeta
	}
	if err := b.convStore.Append(ctx, chatID, conversation.Message{
		RunID:       runID,
		ID:          assistantMessageID,
		AgentID:     info.AgentID,
		Role:        conversation.RoleAssistant,
		Content:     acc.Text(),
		Parts:       partAcc.Parts(),
		RunResults:  partAcc.Results(),
		ToolSummary: toolSummary,
		Metadata:    assistantMetadata,
		Timestamp:   repliedAt,
	}); err != nil {
		b.logger.Error("failed to persist assistant message", "error", err, "chat_id", chatID)
		b.persistInBandFailureTurn(ctx, chatID, info, "", nil, nil, orchestrator.ErrRunOutputIncomplete.Error(), alreadySaved)
		msg := orchestrator.ErrRunOutputIncomplete.Error()
		_ = updateRun(ctx, runID, "FAILED", nil, &msg, terminalRunMeta(startedAt, acc, map[string]any{"reason": "run_record_incomplete"}))
		streamFn(ws.ChatEvent{Type: "error", Content: msg})
		return orchestrator.ErrRunOutputIncomplete
	}
	commitErr := b.convStore.SyncSession(ctx, chatID)
	if commitErr == nil && auditEnabled && !auditIncomplete {
		commitErr = b.convStore.PublishRunAudit(ctx, chatID, runID)
	}
	if commitErr != nil {
		b.logger.Error("failed to commit chat run records", "error", commitErr, "chat_id", chatID)
		msg := orchestrator.ErrRunOutputIncomplete.Error()
		_ = updateRun(ctx, runID, "FAILED", nil, &msg, terminalRunMeta(startedAt, acc, map[string]any{"reason": "run_record_incomplete"}))
		streamFn(ws.ChatEvent{Type: "error", Content: msg})
		return orchestrator.ErrRunOutputIncomplete
	}
	if !lastTextAt.IsZero() {
		savedAt := time.Now()
		b.logger.Info("chat reply timings", "agent_id", info.AgentID, "run_id", runID,
			"run_end_ms", runReturnedAt.Sub(lastTextAt).Milliseconds(),
			"save_ms", savedAt.Sub(runReturnedAt).Milliseconds(),
			"last_text_to_saved_ms", savedAt.Sub(lastTextAt).Milliseconds())
	}
	if err := updateRun(ctx, runID, "COMPLETED", &exitCode, nil, completedMeta); err != nil {
		b.logger.Warn("failed to update run status", "run_id", runID, "error", err)
	}

	// Update message count in DB (user + assistant = 2 messages)
	if err := countTurn(ctx, 2); err != nil {
		b.logger.Warn("failed to update message count", "chat_id", chatID, "error", err)
	}

	// The reply is durably persisted — project it into the unified inbox
	// for chat users who aren't watching this session live (never miss a
	// reply). Runs after persist so a notification can never point at a
	// reply that failed to save, and carries the persist timestamp so a
	// racing mark-read (cursor >= repliedAt) suppresses it.
	b.notifyReply(ctx, chatID, userID, info, acc.Text(), repliedAt)

	// The live turn starts with a client-generated id because it renders before
	// persistence. Return the durable id at the done boundary so reactions and
	// feedback target the same message that history returns after a reload.
	// The active OTel trace id also rides on this event for feedback correlation.
	doneMeta := map[string]any{"message_id": assistantMessageID, "replied_at": repliedAt.UTC().Format("2006-01-02T15:04:05.000Z")}
	for key, value := range assistantMetadata {
		doneMeta[key] = value
	}
	// The transcript revision after this answer, for "Answer again" and
	// edit requests made from this view (chat v5, B1).
	if rev, err := b.convStore.Revision(ctx, chatID); err == nil {
		doneMeta["revision"] = rev
	}
	if traceID, _, ok := telemetry.ResolveTrace(ctx); ok {
		doneMeta["trace_id"] = traceID
	}
	doneEvt := ws.ChatEvent{Type: "done", Content: ""}
	if len(doneMeta) > 0 {
		doneEvt.Metadata = doneMeta
	}
	streamFn(doneEvt)

	return nil
}

// persistInBandFailureTurn writes the conversation turn for a run the agent
// itself reported as failed while exiting 0. Mirrors the #545 zero-output
// branch: the run stays FAILED, but the turn is persisted so a reload shows
// what happened instead of nothing.
//
// The reason is always appended as an `error` part — that is what renders the
// failure in the transcript. Whether the turn is an assistant reply or a system
// notice depends on whether the agent actually said anything: a refusal is the
// agent speaking (assistant, with its text preserved), while a silent internal
// error is a system notice whose content is the reason itself.
//
// Best-effort by design: a persist failure is logged, never returned. The caller
// is already on its way to returning the run error, and swapping that for a
// storage error would hide the real cause.
// RecordNotRun saves, as an ordinary system error turn, why a message that was
// saved while a crew built never ran, so a reload shows the reason. It writes
// at most one turn per saved message (the id is derived from the trigger id),
// however many times the failure is reported.
func (b *Bridge) RecordNotRun(ctx context.Context, chatID, triggerMessageID, reason string) {
	noted, err := b.endKeptPromise(ctx, chatID, triggerMessageID, reason)
	if err != nil {
		b.logger.Error("failed to end a kept message", "error", err, "chat_id", chatID)
	}
	if noted {
		return
	}
	if err := b.recordNotRun(ctx, chatID, triggerMessageID, reason, nil); err != nil {
		b.logger.Error("failed to record not-run turn", "error", err, "chat_id", chatID)
	}
}

func (b *Bridge) recordNotRun(ctx context.Context, chatID, triggerMessageID, reason string, metadata any) error {
	if b.convStore == nil || triggerMessageID == "" || chatID == "" {
		return errors.New("missing not-run conversation scope")
	}
	// Whatever ended the turn, its reason has to be saved.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ledgerWriteTimeout)
	defer cancel()
	key := chatID + "/" + triggerMessageID
	if _, dup := b.notRunRecorded.LoadOrStore(key, struct{}{}); dup {
		if metadata != nil {
			return errors.New("recoverable not-run turn already recorded or pending")
		}
		return nil
	}
	if err := b.convStore.Append(ctx, chatID, conversation.Message{
		ID:        "notrun-" + triggerMessageID,
		Metadata:  metadata,
		Role:      conversation.RoleSystem,
		Content:   reason,
		Parts:     []conversation.Part{{Type: "error", Content: reason}},
		Timestamp: time.Now().UTC(),
	}); err != nil {
		b.notRunRecorded.Delete(key)
		return err
	}
	// This note is the resend authorization. Never offer retry until the
	// note, not just the original message, passes the durability barrier.
	if metadata != nil {
		if err := b.convStore.SyncSession(ctx, chatID); err != nil {
			return err
		}
	}
	if err := b.resolver.IncrementMessageCount(ctx, chatID, 1); err != nil {
		b.logger.Warn("failed to update message count", "chat_id", chatID, "error", err)
	}
	return nil
}

func (b *Bridge) persistInBandFailureTurn(
	ctx context.Context,
	chatID string,
	info *ChatInfo,
	text string,
	parts, results []conversation.Part,
	reason string,
	userAlreadyCounted bool,
) bool {
	role := conversation.RoleAssistant
	content := text
	if text == "" && len(parts) == 0 {
		role = conversation.RoleSystem
		content = reason
	}
	// Copy before appending: `parts` is the accumulator's slice, and appending
	// into spare capacity would write through to the array it still owns. No
	// consequence today (the caller is done with it), but it is the kind of trap
	// that only shows up once someone reuses the accumulator afterwards.
	failParts := make([]conversation.Part, 0, len(parts)+1)
	failParts = append(failParts, parts...)
	failParts = append(failParts, conversation.Part{Type: "error", Content: reason})
	message := conversation.Message{
		RunID:      journal.RunIDFromContext(ctx),
		ID:         generateMsgID(),
		AgentID:    info.AgentID,
		Role:       role,
		Content:    content,
		Parts:      failParts,
		RunResults: results,
		Timestamp:  time.Now().UTC(),
	}
	err := b.convStore.Append(ctx, chatID, message)
	completeTurn := !errors.Is(err, conversation.ErrMessageTooLarge)
	if !completeTurn {
		message.Role = conversation.RoleSystem
		message.RunResults = nil
		message.Content = orchestrator.ErrRunOutputIncomplete.Error()
		if reason != message.Content {
			message.Content = reason + " " + message.Content // why it ended is not lost with the text
		}
		message.Parts = []conversation.Part{{Type: "error", Content: message.Content}}
		err = b.convStore.Append(ctx, chatID, message)
	}
	if err == nil {
		err = b.convStore.SyncSession(ctx, chatID)
	}
	if err != nil {
		b.logger.Error("failed to persist failure turn", "error", err, "chat_id", chatID)
		return false
	}
	// user turn + failure turn (the user turn may have been counted when saved)
	delta := 2
	if userAlreadyCounted {
		delta = 1
	}
	if err := b.resolver.IncrementMessageCount(ctx, chatID, delta); err != nil {
		b.logger.Warn("failed to update message count", "chat_id", chatID, "error", err)
	}
	return completeTurn
}

// classifyCrewRuntimeError maps a raw EnsureCrewRuntime failure to a stable code
// + a safe, actionable user message. Like userFacingAssignmentError it is a
// substring classifier (the provider wraps most causes as %w strings, not typed
// sentinels), and it never leaks the raw daemon text — that goes to logs / the
// run record via the caller's wrapped return. Codes are a closed set the UI /
// agent can branch on: provider_capability, capacity, legacy_volume_conflict,
// image_missing, resource_limit, provision_failed, internal.
func classifyCrewRuntimeError(err error) (code, message string) {
	raw := ""
	if err != nil {
		raw = err.Error()
	}
	// A start held until its deadline is a CAPACITY failure, and the gate
	// already knows which host resource ran out and by how much. Checked
	// first, and structurally, because the substring rules below are exactly
	// what destroyed this reason (#1675): the gate's own wrapper reads
	// "admission control refused a container start for crew X", so the
	// provision_failed case claimed it and reported "provisioning error" —
	// sending the operator to the journal to find something the error was
	// already holding. A second substring rule would have been the same bug
	// with a different keyword, so the gate grew a typed error instead.
	var held *admission.HoldExpiredError
	if errors.As(err, &held) {
		return "capacity", capacityHoldMessage(held)
	}
	// A capability refusal is our own text, not the daemon's, and the field it
	// names is the only thing the operator can act on — so it is passed
	// through rather than reduced to "the container could not be started".
	// Checked first, and structurally, so no substring rule below can claim it.
	var refused *provider.CrewConfigRefusedError
	if errors.As(err, &refused) {
		return "provider_capability", fmt.Sprintf(
			"This crew asks for %s, which the %s container provider cannot apply, so it was not started "+
				"rather than run with that setting reported but unenforced. Change the setting, or move the "+
				"crew to a provider that supports it.",
			refused.FieldList(), refused.Provider)
	}
	if errors.Is(err, dockerutil.ErrPodmanBindViewUnavailable) {
		return "provision_failed", "The server could not verify the agent’s storage mounts in Podman. Retry your message. If the problem persists, contact your administrator."
	}
	lower := strings.ToLower(raw)
	const hint = runtimeJournalHint
	switch {
	case strings.Contains(lower, "legacy") && strings.Contains(lower, "volume"):
		return "legacy_volume_conflict",
			"This crew has a legacy storage volume that must be migrated or removed before it can start." + hint
	case strings.Contains(lower, "image missing"),
		strings.Contains(lower, "reprovision"),
		strings.Contains(lower, "needs reprovisioning"):
		return "image_missing",
			"The crew's container image is missing locally — reprovision the crew, then retry." + hint
	case strings.Contains(lower, "resource limit"),
		strings.Contains(lower, "memory limit"),
		strings.Contains(lower, "cpu limit"),
		strings.Contains(lower, "insufficient memory"),
		strings.Contains(lower, "out of memory"):
		return "resource_limit",
			"The agent container was refused because of a resource limit (memory/CPU)." + hint
	case strings.Contains(lower, "container create"),
		strings.Contains(lower, "container start"),
		strings.Contains(lower, "start existing container"),
		strings.Contains(lower, "ensure image"),
		strings.Contains(lower, "ensure network"):
		return "provision_failed",
			"The agent container failed to start (provisioning error)." + hint
	default:
		return "internal", "The agent container could not be started." + hint
	}
}

// classifyAdapterExecError maps a RunAgent failure that comes from the agent
// CLI process itself — as opposed to classifyCrewRuntimeError's job, the
// container never starting — to a stable code + actionable message, and to
// metadata the chat client can render alongside it (the container's own
// diagnostic text, which used to reach nowhere the operator could see it).
//
// THE RULE THIS CODEBASE HAS BROKEN REPEATEDLY, restated here because it is
// this function's entire job: a check that could not RUN must never be
// reported as a check that FAILED, and a failure whose cause is known must
// not be reported generically. Exit 127 with a shell "No such file or
// directory" naming the CLI binary is not "the agent failed" — the agent
// never ran — and reporting it as "agent exited with code 127 — check the
// journal" sends the operator to grep a journal for a fact this function
// already had in hand: the crew's image does not have the adapter's binary.
// The same rule cuts the other way too — a non-zero exit with no captured
// output at all is NOT known to be a missing binary, and must not be
// upgraded to that specific a claim just because 127 usually means that in a
// shell; see the exit-127-without-confirming-text case below.
//
// Structural check before substring, same as classifyCrewRuntimeError:
// errors.As on the typed *orchestrator.AdapterExecError comes first, and
// only its fields (ExitCode, Output) are pattern-matched — never runErr's
// rendered .Error() string, which for every other error class this function
// might be handed (cancellation, in-band failure, MCP injection) has nothing
// to do with an adapter exec and would make substring matches coincidental
// at best.
func classifyAdapterExecError(err error) (code, message string, meta map[string]any) {
	var loginErr *orchestrator.ProviderLoginExpiredError
	if errors.As(err, &loginErr) {
		// The server left an expired provider login out of the run and no
		// model credential was left: say which login and how to fix it.
		meta = map[string]any{"reason": notRunCredentialCode}
		addExpiredLoginMeta(meta, &ChatInfo{ExpiredLogins: loginErr.Logins})
		return notRunCredentialCode, loginErr.Error(), meta
	}
	switch {
	case errors.Is(err, orchestrator.ErrAgentDetachedBusy):
		// Neither text asks for another try: it would be refused the same way.
		return "agent_busy", "An earlier run of this agent may still be working, so your message was not started. " +
			"The agent becomes available once that run is confirmed to have ended. Stopping its crew ends that run too.", map[string]any{"reason": "agent_busy"}
	case errors.Is(err, orchestrator.ErrEarlierRunsUnreadable):
		return "earlier_runs_unreadable", "Your message was not started. The server cannot read the records of earlier runs, " +
			"so it does not start any agent. An administrator can find the damaged record in the server log.", map[string]any{"reason": "earlier_runs_unreadable"}
	}
	var execErr *orchestrator.AdapterExecError
	if !errors.As(err, &execErr) {
		// Not an adapter-exec failure at all (a caller that reaches this
		// function is expected to have already routed cancellation/in-band
		// failures elsewhere) — fall back to the raw message rather than
		// guess. This branch is what keeps this function safe to call
		// defensively: it never fabricates a code for an error shape it
		// does not recognise.
		if err == nil {
			return "internal", "", nil
		}
		return "internal", err.Error(), nil
	}

	meta = map[string]any{
		"exit_code": execErr.ExitCode,
		"adapter":   execErr.Adapter,
	}
	if execErr.Binary != "" {
		meta["binary"] = execErr.Binary
	}
	if execErr.Output != "" {
		meta["container_output"] = execErr.Output
	}

	// Exit code 0 reaching this function would mean something upstream
	// mislabeled a successful run as a failure — the exact "could-not-check
	// reported as failed" bug this function exists to prevent elsewhere.
	// Refuse to invent a failure story for it.
	if execErr.ExitCode == 0 {
		return "internal", "The agent run was reported as failed but the process exited 0 — this should not happen; check the journal for what actually went wrong.", meta
	}

	lowerOut := strings.ToLower(execErr.Output)
	const hint = " Details are in the run journal / server logs."
	if execErr.ContainerGone {
		// The orchestrator saw the crew container stopped or gone once the
		// process had exited: the workspace went away under the run (killed,
		// stopped, or out of memory as a whole). That, not the exit code, is
		// what the person needs, along with the fact that the next message
		// starts it again.
		meta["container_gone"] = true
		if execErr.StopReason == provider.StopReasonNetworkRevoked {
			meta["stop_reason"] = execErr.StopReason
			return "container_stopped",
				"This crew's network access was narrowed while the agent was working. Narrowing applies at once, " +
					"so this reply stopped. Send a message to continue with the new network settings.", meta
		}
		return "container_stopped",
			"The agent's workspace stopped while it was working, so this reply could not finish. " +
				"Send a message to start the workspace again.", meta
	}
	switch {
	case execErr.ExitCode == 127 &&
		(strings.Contains(lowerOut, "no such file or directory") || strings.Contains(lowerOut, "command not found")):
		// The shell tried to exec the adapter's binary and it was not on
		// PATH — the crew's image was built without it (or from before the
		// adapter was added). Not a crash: the agent never started.
		bin := execErr.Binary
		if bin == "" {
			bin = execErr.Adapter
		}
		return "adapter_missing", fmt.Sprintf(
			"The %q binary is not installed in this crew's container image, so the %s adapter could not run at all — "+
				"this is a missing binary, not a crash. Reprovision the crew with an image that includes %q, "+
				"or move the crew to an adapter its image supports.",
			bin, execErr.Adapter, bin), meta
	case strings.TrimSpace(execErr.Output) != "":
		// Non-zero exit with the CLI's own output captured: the process ran
		// and told us something on its way out, so pass that on instead of
		// reducing a known cause to a generic sentence.
		return "adapter_crashed", fmt.Sprintf(
			"The agent process exited with code %d. Container output: %s",
			execErr.ExitCode, truncateForChatMeta(execErr.Output)) + hint, meta
	default:
		// Non-zero exit, nothing captured — genuinely unknown cause. Say so
		// rather than guess at "missing binary" or paraphrase the CLI's own
		// (absent) words.
		return "internal", fmt.Sprintf(
			"The agent process exited with code %d and produced no output that explains why.",
			execErr.ExitCode) + hint, meta
	}
}

// truncateForChatMeta bounds how much container output rides in the chat
// error message body itself (the untruncated text still goes into
// meta["container_output"] for anything that wants the whole thing) — a
// crash that dumped a stack trace should not turn the chat bubble into a
// wall of text.
func truncateForChatMeta(s string) string {
	const maxLen = 500
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}

// capacityHoldMessage turns an expired capacity hold into the sentence the
// person waiting gets. It carries the gate's own figures rather than a generic
// phrase: "the host does not have enough memory" tells an operator what to do,
// "provisioning error" tells them to go and read the journal for a number the
// error already had.
func capacityHoldMessage(h *admission.HoldExpiredError) string {
	var b strings.Builder
	phrase := admission.ReasonPhrase(h.Reason)
	b.WriteString(strings.ToUpper(phrase[:1]))
	b.WriteString(phrase[1:])
	if h.Detail != "" {
		b.WriteString(" — ")
		b.WriteString(h.Detail)
	}
	fmt.Fprintf(&b, ". The start waited %s for capacity and then gave up.",
		h.Waited.Round(time.Second))
	if remedy := admission.ReasonRemedy(h.Reason); remedy != "" {
		b.WriteString(" ")
		b.WriteString(remedy)
	}
	return b.String()
}

// capacityHoldSink is the ProvisionSink the bridge hands the container
// provider. It forwards exactly one thing onto the caller's chat stream: the
// admission hold.
//
// Narrow on purpose. The rest of the provisioning pipeline already has two
// surfaces (the journal and the Activity Bar, via the API's
// RuntimeProvisionSink) and replaying it into the chat would be noise. The
// hold is different: it is the only step that can last thirty minutes, and
// until now it produced no line anywhere the person waiting was looking — the
// chat showed "Starting container..." for the whole wait, which reads exactly
// like a hang (#1675).
//
// The gate rate-limits its own notices, so this cannot become a per-poll line.
func capacityHoldSink(streamFn func(ws.ChatEvent)) func(devcontainer.ProvisionEvent) {
	if streamFn == nil {
		return nil
	}
	return func(ev devcontainer.ProvisionEvent) {
		switch ev.Step {
		case devcontainer.ProvStepRuntimeDrain:
			streamFn(ws.ChatEvent{Type: "status", Content: "Waiting for existing work before updating the environment."})
			return
		case devcontainer.ProvStepRuntimeUpgrade:
			streamFn(ws.ChatEvent{Type: "status", Content: "Preparing the updated environment."})
			return
		}
		if ev.Step != devcontainer.ProvStepCapacityHold {
			return
		}
		var b strings.Builder
		b.WriteString("Waiting for host capacity — ")
		b.WriteString(admission.ReasonPhrase(ev.Reason))
		if ev.Detail != "" {
			b.WriteString(" (")
			b.WriteString(ev.Detail)
			b.WriteString(")")
		}
		if ev.DurationMs > 0 {
			fmt.Fprintf(&b, "; waiting %s so far",
				(time.Duration(ev.DurationMs) * time.Millisecond).Round(time.Second))
		}
		streamFn(ws.ChatEvent{Type: "status", Content: b.String()})
	}
}

// crewStarter is the bridge's handle on the crew-start contract
// (internal/crewstart). Chat resolves the crew's whole config itself off the
// agent-resolve response, so it needs no completer — but it goes through the
// same Start as every other path, which is what keeps "start a crew" meaning
// one thing.
func (b *Bridge) crewStarter() *crewstart.Starter {
	return crewstart.New(b.container, nil, b.logger)
}

func savedSheetConsentRefusal(messageID string, refs any) ws.ChatEvent {
	return ws.ChatEvent{
		Type:    "error",
		Content: "Your message is saved. The Sheet changed before the agent could run. Allow agent edits for the current Sheet, then send this message again.",
		Metadata: map[string]any{
			"reason": ws.SheetConsentStaleReason, "status": "not_run", "message_id": messageID,
			ArtifactRefsMetadataKey: refs,
		},
	}
}

// autoTitle names an untitled session after its first user message
// (truncated). The server keeps an existing title.
func (b *Bridge) autoTitle(ctx context.Context, chatID, content string) {
	title := content
	if len([]rune(title)) > 60 {
		title = string([]rune(title)[:57]) + "..."
	}
	if strings.TrimSpace(title) == "" {
		return
	}
	if err := b.resolver.UpdateChatTitle(ctx, chatID, title); err != nil {
		b.logger.Debug("auto-title failed (non-fatal)", "error", err)
	}
}
