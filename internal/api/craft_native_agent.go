package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
	"github.com/crewship-ai/crewship/internal/dispatch"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// These callbacks are operator-owned integrations with the qualified native
// engine. A request never supplies an executable, profile or validator.
type CraftNativeAgentApply func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) ([]byte, error)
type CraftNativeAgentInspect func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) (json.RawMessage, error)

var errCraftNativeAgentDenied = errors.New("native Craft agent mandate denied")

// errCraftNativeAgentProposalRequired refuses a direct agent write that Q16
// leaves to a proposal. It wraps the mandate denial, so every existing refusal
// check still treats it as a definite refusal, never an uncertain outcome.
var errCraftNativeAgentProposalRequired = fmt.Errorf("%w: this task may only propose a change", errCraftNativeAgentDenied)

const craftNativeAgentDomain = "craft_native_task"

// The whole-document scope is explicit, never inferred from instruction text.
// The chat supplies the actual registered agent; callers cannot nominate a run,
// principal, generation, credential, executable or previously queued work.
type craftNativeAgentTaskRequest struct {
	ChatID        string `json:"chat_id"`
	MessageID     string `json:"message_id"`
	WholeDocument bool   `json:"whole_document"`
	// Mode is the human's explicit choice for this task (Q16): "propose" or
	// "apply". Omitted means the default for where the document lives.
	Mode string `json:"mode,omitempty"`
}

// Q16 (owner decision 2026-10-19): a targeted instruction from the current
// author is the mandate. In the author's personal space the agent changes the
// document directly; anywhere shared it proposes, unless the human explicitly
// chose apply for this task.
const (
	craftNativeAgentModePropose = "propose"
	craftNativeAgentModeApply   = "apply"
)

// craftNativePersonalSpace is the same personal-space test the Docs iteration
// path applies (documents_iteration.go).
func craftNativePersonalSpace(rec *pageRecord, userID string) bool {
	return rec != nil && userID != "" && rec.PrivateAudience && rec.FolderID == "" && rec.OwnerCrewID == "" && rec.OwnerUserID == userID
}

// craftNativeAgentMode resolves the task's mode at admission. explicit reports
// that the human chose it, which is what a later direct write in a shared
// location requires.
func craftNativeAgentMode(requested string, personal bool) (mode string, explicit bool) {
	switch requested {
	case craftNativeAgentModePropose, craftNativeAgentModeApply:
		return requested, true
	}
	if personal {
		return craftNativeAgentModeApply, false
	}
	return craftNativeAgentModePropose, false
}

func parseCraftNativeAgentTask(raw []byte) (craftNativeAgentTaskRequest, error) {
	var input craftNativeAgentTaskRequest
	canonical, err := mooring.CanonicalJSON(raw)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(canonical, &fields) != nil || len(fields) < 3 || len(fields) > 4 || (len(fields) == 4 && fields["mode"] == nil) {
		return input, errCraftNativeAgentDenied
	}
	for _, name := range []string{"chat_id", "message_id", "whole_document"} {
		if fields[name] == nil {
			return input, errCraftNativeAgentDenied
		}
	}
	if json.Unmarshal(canonical, &input) != nil || string(fields["whole_document"]) != "true" || !mooring.ValidWireIdentifier(input.ChatID) || !mooring.ValidWireIdentifier(input.MessageID) {
		return input, errCraftNativeAgentDenied
	}
	if fields["mode"] != nil && input.Mode != craftNativeAgentModePropose && input.Mode != craftNativeAgentModeApply {
		return input, errCraftNativeAgentDenied
	}
	return input, nil
}

// One original, immutable human grant. SQL work/input binds this exact value to
// dispatch, but neither SQL nor a bearer can reconstruct this process's pending
// consent. The registry's private entry must also survive through confirmation.
type craftNativeAgentGrant struct {
	Scope       mooring.EditLeaseScope
	Application string
	Source      auth.OriginalCredential
	Original    chataudience.Receipt
	MessageID   string
	AgentID     string
	CrewID      string
	Proof       craftNativeProof
	Epochs      [6]string
	Boot        string
	Deadline    time.Duration
	// Task marks a task started from the document itself, not a chat run: it
	// lasts as long as its person's session instead of one access token.
	Task        bool
	Instruction string
	// Mode and ModeExplicit come from craftNativeAgentMode at admission.
	Mode         string
	ModeExplicit bool
	// ChatSheet marks the grant of an attached or read-only message document; its policy
	// recheck is artifactChatSheetPolicyAllows. A native Craft task's grant
	// leaves it false and keeps artifactAgentPolicyAllows.
	ChatSheet bool
}

type craftNativeAgentEntry struct {
	// chat is set for the entry of an ordinary chat run's attached Sheet; the
	// entry of a native Craft task leaves it nil.
	chat              *craftNativeChatRun
	tool              *craftNativeAgentToolState
	callMu            sync.Mutex
	grant             craftNativeAgentGrant
	workID            string
	inputSHA256       string
	id                string
	seal              *byte
	attempt           collaborationAgentAttemptBinding
	bearerHash        [sha256.Size]byte
	closed            bool
	ended             bool   // the agent's run returned
	reply             string // its closing answer, for the task's person only
	claimedRun        string
	claimedAttempt    int
	claimedGeneration int64
}

type craftNativeAgentManager struct {
	accessReads *accessreads.Pool

	mu         sync.Mutex
	human      *craftNativeHTTP
	documents  *craftNativeDocumentsHTTP
	enabled    bool
	seal       *byte
	entries    map[string]*craftNativeAgentEntry
	runs       map[string]*craftNativeAgentEntry
	created    map[string]*craftNativeAgentEntry // craftCreatedKey: documents the run's agent created in its chat
	config     CraftNativeHTTPConfig
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	runtime    *craftNativeAgentRuntime
	dispatcher *dispatch.Dispatcher
	// prewarmChats remembers when each conversation last started a Sheet prewarm.
	prewarmMu    sync.Mutex
	prewarmChats map[string]time.Time
	// gridCraftLists remembers the hosted engine's tool list.
	gridCraftLists gridCraftCatalogs
	editFailures   gridCraftEditFailures
}

func newCraftNativeAgentManager(h *craftNativeHTTP, d *craftNativeDocumentsHTTP, cfg CraftNativeHTTPConfig) *craftNativeAgentManager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &craftNativeAgentManager{human: h, documents: d, enabled: cfg.AgentsEnabled, seal: new(byte), entries: make(map[string]*craftNativeAgentEntry), runs: make(map[string]*craftNativeAgentEntry), created: make(map[string]*craftNativeAgentEntry), config: cfg, ctx: ctx, cancel: cancel}
	if h != nil {
		h.agents = m
		if h.pages != nil {
			m.accessReads = accessreads.New(h.pages.db, [8]accessreads.Query{
				chataudience.TrustedReceiptQuery, liveArtifactPrincipalQuery,
				createdDocumentsQuery, originalSessionQuery, privatePageReaderQuery,
				crewDocumentAccessQuery, contentHumanRoleQuery, artifactCreationPolicyQuery,
			})
		}
	}
	return m
}

// craftNativeAgentNoEnd is the deadline of a task without one.
const craftNativeAgentNoEnd = time.Duration(math.MaxInt64)

// This is deliberately a separate trusted path. craftNativeHuman and bound()
// remain human-only; an agent never receives or borrows a human admission.
type craftNativeAgentContextKey struct{}

func (m *craftNativeAgentManager) checkGrant(ctx context.Context, tx *sql.Tx, e *craftNativeAgentEntry) error {
	if m == nil || !m.enabled || m.ctx.Err() != nil || m.human == nil || tx == nil || e == nil || e.seal != m.seal {
		return chatRunDenied(20)
	}
	m.mu.Lock()
	live := m.entries[e.workID] == e && !e.closed
	run := e.attempt.runID
	m.mu.Unlock()
	if !live {
		return chatRunDenied(21)
	}
	if e.grant.Task && run != "" {
		ctx = withArtifactRunSignIn(ctx, &artifactRunAuthority{RunID: run, HumanUserID: e.grant.Source.UserID})
	}
	return m.checkOriginalGrant(ctx, tx, e.grant)
}

func (m *craftNativeAgentManager) checkOriginalGrant(ctx context.Context, tx *sql.Tx, g craftNativeAgentGrant) error {
	if m == nil || m.human == nil || m.human.clock == nil || tx == nil {
		return chatRunDenied(30)
	}
	boot, now, err := m.human.clock.Now()
	if err != nil || boot != g.Boot || now < 0 || now >= g.Deadline || g.Source != g.Original.OriginalCredential() {
		return chatRunDenied(31)
	}
	current, err := chataudience.RevalidateOriginalUserQuery(ctx, tx, &g.Original)
	if err != nil || current == nil || *current != g.Original {
		return chatRunDenied(32)
	}
	// The workspace's own authority revision is deliberately not compared: it
	// moves with every page anybody creates. The rights are derived again here,
	// and g.Epochs below keeps a right that was taken away and given back from
	// reviving this grant, as for a person's session.
	signIn := ctx
	if g.Task {
		signIn = withSessionSignIn(ctx, g.Source)
	}
	proof, err := m.human.pageAuthority(signIn, tx, g.Source, g.Scope, true)
	if err != nil || proof.application != g.Application || (g.Application == "wordcraft" && proof.pin != g.Proof.pin) || proof.memberID != g.Proof.memberID || proof.memberRevision != g.Proof.memberRevision {
		return chatRunDenied(33)
	}
	// R71 §0.14/1 (#5235), rechecked on every agent write: ownership moving
	// away, or the owner's agent grant ending, stops a running task.
	if !m.human.pages.humanAgentMayWrite(context.WithValue(ctx, pageAuthReaderKey{}, tx), g.Scope.WorkspaceID, g.Scope.ArtifactID, g.Source.UserID, g.AgentID) {
		return chatRunDenied(34)
	}
	var instruction string
	err = tx.QueryRowContext(ctx, `SELECT m.content FROM conversation_messages m
 JOIN agents a ON a.id=m.agent_id AND a.workspace_id=? AND a.crew_id=? AND a.deleted_at IS NULL AND a.expired_at IS NULL
 JOIN crews c ON c.id=a.crew_id AND c.workspace_id=a.workspace_id AND c.deleted_at IS NULL
 WHERE m.id=? AND m.session_id=? AND m.agent_id=? AND m.author_user_id=? AND m.role='user'
 AND length(CAST(m.content AS BLOB))<=?`, g.Scope.WorkspaceID, g.CrewID, g.MessageID, g.Original.ChatID, g.AgentID, g.Source.UserID, mooring.MaxRPCFrame).Scan(&instruction)
	if err != nil || instruction != g.Instruction {
		return chatRunDenied(35)
	}
	// Rechecked on every agent write: excluding the crew or disabling the
	// policy stops a task already running (#4681).
	policyAllows := m.human.pages.artifactScopedPolicyAllows
	if g.ChatSheet {
		policyAllows = m.human.pages.artifactChatSheetPolicyAllows
	}
	if !policyAllows(context.WithValue(ctx, pageAuthReaderKey{}, tx), g.Scope.WorkspaceID, g.CrewID) {
		return chatRunDenied(36)
	}
	epochs, err := craftNativeAgentEpochs(ctx, tx, g, false)
	if err != nil || epochs != g.Epochs {
		return chatRunDenied(37)
	}
	return nil
}

// Reuse the existing canonical non-ABA authority counters, without a D1
// document/application subject. Only fresh original-human admission creates a
// baseline; checks never reconstruct a missing counter or refresh its value.
// The last two are the (Page, human) and (Page, agent) direct-grant
// generations: a grant on another Page moves neither (#5123).
func craftNativeAgentEpochs(ctx context.Context, tx *sql.Tx, g craftNativeAgentGrant, capture bool) ([6]string, error) {
	var result [6]string
	for i, k := range [][2]string{{"user", g.Source.UserID}, {"page", g.Scope.ArtifactID}, {"agent", g.AgentID}, {"app", g.CrewID}} {
		if capture {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mooring_authority_generations(workspace_id,scope_kind,scope_id) SELECT ?,?,? WHERE NOT EXISTS(SELECT 1 FROM mooring_authority_generations WHERE workspace_id=? AND scope_kind=? AND scope_id=?)`, g.Scope.WorkspaceID, k[0], k[1], g.Scope.WorkspaceID, k[0], k[1]); err != nil {
				return result, err
			}
		}
		if err := tx.QueryRowContext(ctx, `SELECT CAST(revision AS TEXT) FROM mooring_authority_generations WHERE workspace_id=? AND scope_kind=? AND scope_id=?`, g.Scope.WorkspaceID, k[0], k[1]).Scan(&result[i]); err != nil {
			return result, err
		}
		if !chataudience.ValidUserAuthorityRevision(result[i]) {
			return result, fmt.Errorf("%w: original epoch unavailable", errCraftNativeAgentDenied)
		}
	}
	for i, k := range [][2]string{{"user", g.Source.UserID}, {"agent", g.AgentID}} {
		revision, err := pageGrantGeneration(ctx, tx, g.Scope.WorkspaceID, g.Scope.ArtifactID, k[0], k[1], capture)
		if err != nil {
			return result, fmt.Errorf("%w: original epoch unavailable", errCraftNativeAgentDenied)
		}
		result[4+i] = revision
	}
	return result, nil
}
