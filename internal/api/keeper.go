package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/keeper/evidence"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/keepercfg"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// SecretGetter retrieves a plaintext credential value by ID.
// Implemented by the keeper secrets store; can be mocked in tests.
type SecretGetter interface {
	Get(credentialID string) (plainValue string, found bool)
}

// ConversationReader reads recent messages for a chat session.

type ConversationReader interface {
	Read(ctx context.Context, sessionID string, offset, limit int) ([]ConversationMessage, error)
	// ReadTail returns the newest maxMessages of a session, oldest-first,
	// with O(maxMessages) memory — the keeper hot path only needs the tail
	// (#1041). maxMessages <= 0 behaves like a full read.
	ReadTail(ctx context.Context, sessionID string, maxMessages int) ([]ConversationMessage, error)
}

// ConversationMessage is a minimal view of a conversation message for Keeper context.

type ConversationMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

const (
	// maxExecuteCommandLength is the max allowed length for the command field.
	maxExecuteCommandLength = 4096
	// maxExecuteOutputBytes caps the output read from a keeper execute command.
	maxExecuteOutputBytes = 512 * 1024 // 512 KB
	// executeTimeout limits the total time for a keeper execute command.
	executeTimeout = 60 * time.Second
)

// KeeperHandler handles credential access requests forwarded by the sidecar.
// All requests require X-Internal-Token authentication.
// KeeperBroadcaster broadcasts keeper events to WebSocket subscribers.

type KeeperBroadcaster interface {
	BroadcastKeeperEvent(workspaceID string, event map[string]any)
	// BroadcastInboxUpdated pushes the workspace-wide inbox invalidation
	// event after a Keeper inbox write, so escalations reach the bell badge
	// in realtime instead of on manual refresh (#1001 M0). Same event every
	// other inbox producer (chatnotify, pipeline_governance, runner_notify)
	// already emits.
	BroadcastInboxUpdated(workspaceID string, source string)
}

// KeeperHandler handles credential access requests forwarded by the sidecar.
// It evaluates gatekeeper policies and returns allow/deny decisions.

type KeeperHandler struct {
	db            *sql.DB
	logger        *slog.Logger
	internalToken string
	gatekeeper    gatekeeper.Evaluator
	secrets       SecretGetter
	container     provider.ContainerProvider
	broadcaster   KeeperBroadcaster
	conversations ConversationReader
	// journal mirrors keeper.request / keeper.decision / keeper.execute
	// events into the unified Crew Journal. nil maps to noopEmitter so
	// the keeper_requests table remains the source of truth for the
	// dedicated keeper UI even when journal isn't wired (tests, early
	// bring-up). Set via SetJournal at router setup.
	journal journal.Emitter
	// execDedup is the single chokepoint (#1329) that gives POST
	// /keeper/execute an idempotency key — see keeperExecuteDedup.
	execDedup *keeperExecuteDedup
	// judgeCfg supplies the judge profile — which capabilities the credential
	// judge may use. nil until SetJudgeConfig wires it, and nil means every
	// capability is off: an instance that has not been told otherwise behaves
	// exactly as it did before the profile existed.
	judgeCfg *keepercfg.Store
}

// promptBudget is the operator's prompt ceiling, or 0 when none is configured.
// Separate from gatherEvidence because it applies whether or not evidence is on:
// an unbounded conversation truncates the watch policy either way.
func (h *KeeperHandler) promptBudget() int {
	if h.judgeCfg == nil {
		return 0
	}
	return int(h.judgeCfg.Effective().Profile.PromptBudgetTokens.Value)
}

// escalateFrom is the operator's human-approval floor, or 0 for the tier table's
// own. Like promptBudget it applies regardless of the evidence toggle: it is a
// policy dial, not part of the evidence block.
func (h *KeeperHandler) escalateFrom() keeper.SecurityLevel {
	if h.judgeCfg == nil {
		return 0
	}
	return keeper.SecurityLevel(h.judgeCfg.Effective().Profile.EscalateFrom.Value)
}

// judgeProfileStamp is the compact description of the capability set a decision
// was taken under, or "" when no profile is wired.
//
// It is recorded ON the decision because the eval harness replays recorded
// prompts: a corpus mixing verdicts taken with the evidence block against
// verdicts taken without it measures the difference between two regimes and
// reports it as a difference between two models. Without the stamp there is no
// way to tell the two kinds of row apart after the fact.
func (h *KeeperHandler) judgeProfileStamp() string {
	if h.judgeCfg == nil {
		return ""
	}
	return h.judgeCfg.Effective().Profile.Stamp()
}

// SetJudgeConfig wires the instance judge configuration so the credential path
// can honour the operator's profile (evidence, hard gate). Skip the call to keep
// the pre-profile behaviour.
func (h *KeeperHandler) SetJudgeConfig(s *keepercfg.Store) { h.judgeCfg = s }

// gatherEvidence computes the verified facts for one request, or returns nil
// when the operator has the capability off, the wiring is absent, or the ids are
// not both known.
//
// nil is deliberately indistinguishable from "gathered nothing" at the call
// site: the gatekeeper treats a nil Facts as "not established" and never as a
// set of negative facts, so a config change and a database outage both degrade
// to the prose-only judgement rather than to a refusal.
func (h *KeeperHandler) gatherEvidence(ctx context.Context, workspaceID, agentID, credentialID string) (*evidence.Facts, bool, []string, bool) {
	if h.judgeCfg == nil || h.db == nil || agentID == "" || credentialID == "" {
		return nil, false, nil, false
	}
	prof := h.judgeCfg.Effective().Profile
	// Gathered when EITHER capability wants it, because the two answer different
	// questions. `evidence` is "how much context does my judge get" — an operator
	// shrinks it because their model has a small window. `hard_gate` is "refuse a
	// credential this agent is not bound to" — a deterministic refusal the model
	// never sees. Tying the gate to the block meant trimming the prompt silently
	// stopped the refusals while `profile get` still reported the gate as on.
	//
	// It costs one indexed query on agent_credentials, so the cheap answer is
	// also the safe one.
	if !prof.Evidence.Value && !prof.HardGate.Value {
		return nil, false, nil, false
	}
	// The workspace is passed rather than derived: the backup fact is scoped by
	// it, and an empty one omits that fact instead of answering it from every
	// tenant's catalog.
	f := evidence.Gather(ctx, h.db, evidence.Query{
		WorkspaceID: workspaceID, AgentID: agentID, CredentialID: credentialID,
	})
	for _, om := range f.Omitted {
		h.logger.Warn("keeper: evidence fact omitted",
			"fact", om.Fact, "error", om.Err, "agent_id", agentID, "credential_id", credentialID)
	}
	// The block reaches the PROMPT only when the operator asked for it. Gathering
	// for the gate is not permission to spend their context window.
	return &f, prof.HardGate.Value, prof.EvidenceFacts.Value, prof.Evidence.Value
}

// NewKeeperHandler creates a KeeperHandler with the given gatekeeper evaluator and internal token.

func NewKeeperHandler(db *sql.DB, internalToken string, gk gatekeeper.Evaluator, logger *slog.Logger) *KeeperHandler {
	return &KeeperHandler{
		db:            db,
		logger:        logger,
		internalToken: internalToken,
		gatekeeper:    gk,
		journal:       noopEmitter{},
		execDedup:     newKeeperExecuteDedup(),
	}
}

// SetJournal wires a journal emitter so keeper request and decision
// events surface in the Crew Journal alongside agent operational
// activity. Pass nil (or skip the call) to keep keeper events confined
// to the keeper_requests table.
func (h *KeeperHandler) SetJournal(j journal.Emitter) {
	if j == nil {
		h.journal = noopEmitter{}
		return
	}
	h.journal = j
}

// WithSecrets attaches a SecretGetter used by HandleExecute to retrieve plaintext values.

func (h *KeeperHandler) WithSecrets(sg SecretGetter) *KeeperHandler {
	h.secrets = sg
	return h
}

// WithContainer attaches a ContainerProvider used by HandleExecute to exec commands.

func (h *KeeperHandler) WithContainer(cp provider.ContainerProvider) *KeeperHandler {
	h.container = cp
	return h
}

// WithBroadcaster attaches a broadcaster for real-time keeper event notifications.

func (h *KeeperHandler) WithBroadcaster(b KeeperBroadcaster) *KeeperHandler {
	h.broadcaster = b
	return h
}

// WithConversations attaches a conversation reader for Keeper context enrichment.

func (h *KeeperHandler) WithConversations(cr ConversationReader) *KeeperHandler {
	h.conversations = cr
	return h
}

func (h *KeeperHandler) GetRequest(w http.ResponseWriter, r *http.Request) {
	requestID := r.PathValue("requestId")
	if requestID == "" {
		replyError(w, http.StatusBadRequest, "requestId required")
		return
	}

	type requestRow struct {
		ID                string `json:"id"`
		RequestingAgentID string `json:"requesting_agent_id"`
		RequestingCrewID  string `json:"requesting_crew_id"`
		CredentialID      string `json:"credential_id"`
		// Intent and Reason are for the run that made the request, see
		// keeperRequestWords. Any other run of the agent gets neither.
		Intent         *string `json:"intent"`
		Decision       *string `json:"decision"`
		Reason         *string `json:"reason"`
		ReasonWithheld bool    `json:"reason_withheld,omitempty"`
		RiskScore      *int    `json:"risk_score"`
		CreatedAt      string  `json:"created_at"`
		DecidedAt      *string `json:"decided_at"`
		// RequestType lets a polling agent tell an access escalation from an
		// execute one without re-submitting, and ApprovalConsumedAt is how it
		// learns an ALLOW is still spendable: NULL means the approval (if the
		// decision is ALLOW and a human resolved it) has not been presented
		// yet — the retry window #2574 added.
		RequestType        string  `json:"request_type"`
		ApprovalConsumedAt *string `json:"approval_consumed_at"`
	}

	var row requestRow
	err := h.db.QueryRowContext(r.Context(), `
		SELECT id, requesting_agent_id, requesting_crew_id, credential_id,
		       intent, decision, reason, risk_score, created_at, decided_at,
		       COALESCE(request_type, 'access'), approval_consumed_at
		FROM keeper_requests WHERE id = ?`, requestID).Scan(
		&row.ID, &row.RequestingAgentID, &row.RequestingCrewID, &row.CredentialID,
		&row.Intent, &row.Decision, &row.Reason, &row.RiskScore, &row.CreatedAt, &row.DecidedAt,
		&row.RequestType, &row.ApprovalConsumedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "request not found")
			return
		}
		h.logger.Error("keeper: get request", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Cross-tenant scoping (PR-F24): keeper_requests has no workspace_id column,
	// so scope the read via the requesting agent's workspace. A workspace-bound
	// token must not read another tenant's request row (which exposes
	// credential_id, intent, decision, risk). 404 (not 403) so it is not an
	// existence oracle. No-op for master-token callers (empty binding).
	if bound := InternalTokenWorkspaceFromContext(r.Context()); bound != "" {
		var ws string
		if err := h.db.QueryRowContext(r.Context(),
			`SELECT workspace_id FROM agents WHERE id = ?`, row.RequestingAgentID).Scan(&ws); err != nil || ws != bound {
			replyError(w, http.StatusNotFound, "request not found")
			return
		}
	}

	if crew := InternalTokenCrewFromContext(r.Context()); crew != "" && row.RequestingCrewID != crew {
		replyError(w, http.StatusNotFound, "request not found")
		return
	}

	// Agent scoping (#2574): the sidecar's poll route passes the ACTING agent
	// so a sibling sharing the crew container cannot read a peer's request
	// rows — intent, decision and risk of another agent's credential asks are
	// not crew data. 404 for the same no-oracle reason as the tenant check.
	// Absent for master-token/internal callers that are not agent-facing.
	if acting := r.URL.Query().Get("agent_id"); acting != "" && acting != row.RequestingAgentID {
		replyError(w, http.StatusNotFound, "request not found")
		return
	}

	intent, reason, err := h.keeperRequestWords(r.Context(), requestID, r.URL.Query().Get("run_id"))
	if err != nil {
		h.logger.Error("keeper: who may read the reason", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !intent {
		row.Intent = nil
	}
	if !reason && row.Reason != nil {
		row.Reason, row.ReasonWithheld = nil, true
	}

	writeJSON(w, http.StatusOK, row)
}

// reverseString and nullIfEmpty live in keeper_helpers.go.

const keeperConvHistoryLimit = 10

// judgeScrubber redacts secrets from text on its way to the judge.
//
// Built once: the pattern set is fixed and compiling seventeen regexes per
// credential request would be paid on the hot path for nothing.
var judgeScrubber = scrubber.New()

// scrubJudgeText removes secrets from agent-authored text before it reaches the
// judge, the model, or the audit row.
//
// The judge never sees a credential's VALUE — the prompt carries its name and
// tier, which is the point: it judges behaviour, not secrets. The conversation
// history was the hole. Agents put secrets in conversations without being asked
// to: they echo an environment variable, paste a token into a command, print a
// config while debugging. That text went into the prompt verbatim, travelled to
// whatever model judges, and was stored in keeper_requests.ollama_prompt — so a
// secret mentioned once was durably recorded beside the request that mentioned
// it, and left the machine if the judge was hosted.
//
// # What this does and does not catch
//
// The generic pattern set: AWS keys, bearer and API tokens, PEM blocks, JWTs,
// provider-specific token shapes. It does NOT catch a secret with no
// distinguishing shape — a password like "hunter2" matches nothing.
//
// Catching those would mean registering the workspace's actual credential
// values, which means decrypting every secret it holds on every credential
// request. That is a WORSE posture, not a better one: more plaintext, in memory,
// more often, to defend against a case the generic set already covers whenever
// the secret looks like a secret. The limit is real and is stated here rather
// than papered over.
//
// Redaction markers are left in place rather than removed. An agent that pasted
// a token into its own conversation is a fact about that agent's behaviour, and
// behaviour is exactly what the judge is being asked about.
func scrubJudgeText(s string) string {
	if s == "" {
		return ""
	}
	return judgeScrubber.Scrub(s)
}

// conversationHistory is what the judge reads: the end of the chat the asking run
// was started in. An agent talks with several people, so a run without such a
// chat gets no history, not the one of another run. When there is none, why says
// the reason.
func (h *KeeperHandler) conversationHistory(ctx context.Context, workspace, agent, run string) (history, why string) {
	if h.conversations == nil {
		return "", noChatUnreadable
	}
	if run == "" {
		return "", noChatUnclear
	}
	named, chatID, err := h.keeperRunChat(ctx, workspace, agent, run)
	if err != nil {
		h.logger.Warn("keeper: read the start of the asking run", "error", err)
		return "", noChatUnreadable
	}
	if chatID == "" {
		if named {
			return "", noChatUnclear
		}
		return "", noChatAtAll
	}

	// #1041: read only the tail. Read(ctx, chatID, 0, 0) loaded the ENTIRE
	// .jsonl (limit=0 = uncapped in the store) just to keep the last N — a
	// conversation can grow to hundreds of thousands of turns, and both
	// HandleRequest and HandleExecute pay this on every call. ReadTail streams
	// with an O(maxMessages) ring buffer and returns the newest N oldest-first,
	// exactly what the manual slice below produced.
	msgs, err := h.conversations.ReadTail(ctx, chatID, keeperConvHistoryLimit)
	if err != nil {
		h.logger.Warn("keeper: read the chat of the asking run", "error", err)
		return "", noChatUnreadable
	}

	var sb strings.Builder
	for _, m := range msgs {
		// Skip tool messages (noisy, not useful for intent verification)
		if m.Role == "tool" {
			continue
		}
		content := m.Content
		if content == "" {
			continue // nothing to judge: a reply stopped before its first word
		}
		if len(content) > 300 {
			content = content[:300] + "..."
		}
		fmt.Fprintf(&sb, "[%s]: %s\n", m.Role, content)
	}
	// Scrubbed HERE, at the one point both credential paths load history, so the
	// prompt, the model call and the stored audit row are clean by construction
	// rather than by three callers each remembering to do it.
	if history = scrubJudgeText(sb.String()); history != "" {
		return history, ""
	}
	// The chat of an agent that a webhook started is empty: the event is not
	// written into it. The chat of a routine or a schedule holds its task.
	return "", noChatAtAll
}
