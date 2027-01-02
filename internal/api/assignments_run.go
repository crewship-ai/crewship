package api

// Assignment runtime — Create handler + the goroutine that actually
// runs an assignment (runAssignment) and the post-run state
// reconciliation (finishAssignment). Extracted from assignments.go
// for readability; types and read paths stay in the main file.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/chatentities"
	"github.com/crewship-ai/crewship/internal/dispatch"
	"github.com/crewship-ai/crewship/internal/hooks"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/textblock"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

type createAssignmentBody struct {
	SourceRunID  string `json:"source_run_id,omitempty"`
	ChatOriginID string `json:"-"`
	TargetSlug   string `json:"target_slug"`
	Task         string `json:"task"`
	CrewID       string `json:"crew_id"`
	WorkspaceID  string `json:"workspace_id"`
	ChatID       string `json:"chat_id"`
	// RequestKey is the caller's own key for this hand-over, unique within
	// SourceRunID. A repeated call with it finds the assignment it created.
	RequestKey string `json:"operation_key,omitempty"`
	MissionID  string `json:"mission_id,omitempty"` // optional — mission this assignment belongs to; threaded into journal entries so Cartographer checkpoints can anchor on per-mission journal cursors.
	// ActorAgentID is the agent that actually made the call, as resolved by the
	// sidecar from its per-agent bearer token (#1754). It is NOT the agent's own
	// claim about itself: the sidecar derives it from a token it minted, the
	// agent never sees this body, and crewshipd re-proves the id names a live
	// agent in the bound workspace before using it.
	//
	// It matters because a crew shares ONE sidecar, whose IPC chat_id is the
	// agent that booted it. Attributing every dispatch to that chat's agent was
	// harmless while only leads could dispatch; with sub-agent delegation it
	// would file a sub-agent's dispatch under its lead — and then the depth cap
	// would measure the LEAD's position in the tree, i.e. 1, on every hop
	// forever. Empty (a legacy sidecar) falls back to the chat's agent.
	ActorAgentID string `json:"actor_agent_id,omitempty"`
	// AuthorRunID is the ROUTINE RUN that made this call, injected by the
	// crewship-step dispatcher (crewship_actions.go's crewshipBody, which strips
	// the key from the author's args before setting it — so it names the run
	// that actually executed, not one a routine author chose).
	//
	// It is what lets agent work join the trace routine work already has: the
	// run's chain_origin (or the run itself, when the run IS the root) becomes
	// the new assignment's chain_origin. Without it a routine that dispatches an
	// agent ends its own chain at that boundary, and the causal walk over an
	// issue answers one node.
	//
	// Empty for the sidecar's /assign — an agent's own delegation inherits its
	// chain from the assignment it is executing instead, which is the stronger
	// answer and takes precedence.
	AuthorRunID  string                    `json:"author_run_id,omitempty"`
	CrewMembers  []orchestrator.CrewMember `json:"-"` // populated internally for mission dispatches
	LeadPlanning bool                      `json:"-"` // when true, run as LEAD with sidecar
	// Creator attribution ([4], #810) — copied from the mission's v129
	// columns by the mission engine so the run record + journal attribute
	// the work to the reporter, not just the executor. Empty for a sidecar
	// /assign chat run with no distinct reporter.
	AuthorAgentID   string `json:"-"`
	CreatedByUserID string `json:"-"`
}

// Create handles POST /api/v1/internal/assignments.
// Called by the sidecar when a lead agent invokes `curl localhost:9119/assign`.

func (h *AssignmentHandler) Create(w http.ResponseWriter, r *http.Request) {
	var body createAssignmentBody
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}
	// Pipeline identity comes only from authenticated host context, never
	// recipe-authored JSON aliases of source_run_id.
	if hostPipelineRunID(r.Context()) != "" {
		body.SourceRunID = ""
	}
	if body.SourceRunID != "" {
		chat, err := delegationExecutionChat(r.Context(), h.db, body.SourceRunID, body.ActorAgentID, body.WorkspaceID)
		if err != nil {
			writeChatIssueError(w, err)
			return
		}
		if body.ChatID != "" && body.ChatID != chat {
			writeChatIssueError(w, runauthority.ErrIdentityMismatch)
			return
		}
		body.ChatID = chat
	}
	if len(body.RequestKey) > 200 {
		writeChatIssueError(w, chatentities.ErrInvalid)
		return
	}
	if body.SourceRunID == "" {
		// A key is unique within a proven run; without one it names nothing.
		body.RequestKey = ""
	}
	if body.TargetSlug == "" || body.Task == "" || body.CrewID == "" || body.WorkspaceID == "" || body.ChatID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "target_slug, task, crew_id, workspace_id, chat_id required",
		})
		return
	}
	// PR-F24 F-4: a bound token may only dispatch assignments in its own
	// workspace (body workspace_id is the dispatch scope; the auth
	// middleware can't inspect bodies).
	if !assertInternalTokenWorkspace(w, r, body.WorkspaceID) {
		return
	}
	// PR-F24 foreign-ID closure: the body's crew_id and chat_id are
	// independent of workspace_id above. A bound ws-A token could pass the
	// workspace check while pointing crew_id/chat_id at ws-B rows, so prove
	// both belong to the bound workspace before dispatching the sub-agent.
	//
	// crew_id is the TARGET crew (the sidecar forwards /assign's "crew"). A
	// crew-bound token is about who is calling, so it is enforced on the
	// assigning chat and agent below; the target only has to be in the bound
	// workspace here, and the crew-link check further down decides whether
	// the caller may reach it (#4845).
	if !assertAssignmentTargetCrewDB(w, r, h.db, h.logger, body.CrewID) {
		return
	}
	if !assertBoundChatWorkspaceDB(w, r, h.db, h.logger, body.ChatID) {
		return
	}
	r = r.WithContext(withStepChatOrigin(r.Context(), h.db, h.logger, body.WorkspaceID, body.ChatID))

	// Look up the assigning agent from the parent chat
	var assignedByID string
	err := h.db.QueryRowContext(r.Context(), `SELECT agent_id FROM chats WHERE id = ?`, body.ChatID).Scan(&assignedByID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "chat not found")
			return
		}
		replyInternalError(w, h.logger, "lookup chat for assignment", err)
		return
	}

	// Cross-crew connection check: if the assigning agent's crew differs
	// from the target crew, verify an active crew connection exists.
	var assignerCrewID string
	if err := h.db.QueryRowContext(r.Context(),
		`SELECT a.crew_id FROM agents a JOIN chats ch ON ch.agent_id = a.id WHERE ch.id = ?`,
		body.ChatID).Scan(&assignerCrewID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Cannot determine the assigner's crew; deny cross-crew assignments.
			h.logger.Warn("could not resolve assigner crew from chat", "chat_id", body.ChatID)
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "cannot verify crew connection — assigner crew not found",
			})
			return
		}
		replyInternalError(w, h.logger, "lookup assigner crew for connection check", err)
		return
	}
	chatCrewID := assignerCrewID
	actorNamed, actorCrew := false, ""

	// The ACTING agent (#1754). A crew shares one sidecar, so the chat's agent
	// is only ever the one that booted it; the sidecar resolves who actually
	// called from the per-agent bearer token and forwards that id here. Prove it
	// names a live agent in the bound workspace before it becomes the dispatch's
	// identity — a forwarded id that does not resolve is refused rather than
	// silently downgraded to the boot agent, because the downgrade is exactly
	// the depth-laundering shape the cap exists to stop.
	if body.ActorAgentID != "" {
		var actorCrewID string
		err := h.db.QueryRowContext(r.Context(),
			`SELECT COALESCE(crew_id,'') FROM agents WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
			body.ActorAgentID, body.WorkspaceID).Scan(&actorCrewID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			h.logger.Warn("assignment actor does not resolve in this workspace",
				"actor_agent_id", body.ActorAgentID, "workspace_id", body.WorkspaceID)
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "acting agent not found in this workspace",
			})
			return
		case err != nil:
			replyInternalError(w, h.logger, "lookup acting agent for assignment", err)
			return
		}
		assignedByID = body.ActorAgentID
		actorNamed, actorCrew = true, actorCrewID
		if actorCrewID != "" {
			assignerCrewID = actorCrewID
		}
	}

	// A crew-bound token speaks for its own crew only (#1222, #4845). Three
	// things must be that crew before the crew link below is evaluated:
	//   - the acting agent, when one is named. A crewless or foreign actor
	//     would otherwise be the identity the delegation caps measure;
	//   - the chat, unless the server derived it from source_run_id. A
	//     sub-agent running an assignment keeps its lead's chat, which may
	//     belong to a linked crew (delegationExecutionChat proved that run);
	//   - the effective assigner, i.e. the actor's crew, else the chat's crew.
	if boundCrew := InternalTokenCrewFromContext(r.Context()); boundCrew != "" {
		chatServerDerived := body.SourceRunID != ""
		if (actorNamed && actorCrew != boundCrew) ||
			(!chatServerDerived && chatCrewID != boundCrew) ||
			assignerCrewID != boundCrew {
			h.logger.Warn("internal API assignment refused: caller outside the token's crew",
				"token_crew", boundCrew, "chat_crew", chatCrewID, "actor_crew", actorCrew,
				"chat_server_derived", chatServerDerived, "chat_id", body.ChatID)
			replyError(w, http.StatusForbidden,
				"assigning chat or agent is outside the crew bound to the internal token")
			return
		}
	}

	// Before the caps: the first call already took its place under them, and a
	// repeat creates nothing.
	if answered, err := replayAssignment(w, r.Context(), h.db, body, assignedByID); err != nil {
		replyInternalError(w, h.logger, "look up repeated assignment", err)
		return
	} else if answered {
		return
	}

	// Delegation caps (#1754) — before anything is written, and before the
	// target lookup, so a refusal costs one indexed read rather than a row plus
	// a container. scope is what the new assignment will be STORED with: the
	// next hop is measured from a depth this server derived.
	scope, delegationLim, capErr := enforceDelegationCaps(r.Context(), h.db, agentCaller(assignedByID), body.WorkspaceID, body.ChatID)
	if capErr != nil {
		var refusal *delegationRefusal
		if errors.As(capErr, &refusal) {
			h.logger.Info("assignment refused by delegation cap",
				"actor_agent_id", assignedByID,
				"chat_id", body.ChatID,
				"depth", scope.Depth,
				"reason", refusal.Error(),
			)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": refusal.Error()})
			return
		}
		// Fail closed: the cap could not read its own state, so nothing has
		// established this dispatch is inside it.
		replyInternalError(w, h.logger, "evaluate delegation caps", capErr)
		return
	}
	// Which chain this work belongs to. The scope has already answered when the
	// caller is executing an assignment of its own (agent → agent); rootedAt
	// fills the gap for the other producer, a ROUTINE dispatching an agent,
	// where the only ancestor is the run that made the call. A caller with
	// neither leaves the column NULL and starts its own trace — the row says
	// "did not say" rather than asserting a parentage nothing recorded.
	//
	// causingRun is the author_run_id ONCE IT HAS BEEN PROVEN to name a run of
	// this workspace, and it stays empty otherwise. Both columns written from
	// that field — the chain and the edge — hang off this one resolution, which
	// is the point: the same id cannot be refused as a chain and accepted as a
	// dispatcher, which is what the row said before. body.AuthorRunID is a
	// caller-supplied string on a master-token route the sidecar can reach, so
	// "the caller said so" is not a source for either.
	//
	// One query, not two: chainOriginForCausingRun already asks ChainOf whether
	// the run resolves here, and answers "" for every way of not resolving — no
	// such run, another tenant's run, a read error. So a non-empty answer IS the
	// proof, and a second existence check would be the same question asked twice
	// with two chances to disagree.
	causingRun := ""
	if body.AuthorRunID != "" {
		origin, originErr := chainOriginForCausingRun(r.Context(), h.db, body.WorkspaceID, body.AuthorRunID)
		if originErr != nil {
			// Provenance, not a cap: the dispatch proceeds untraced rather than
			// being refused over a field nobody's safety depends on. Logged at
			// warn because a chain silently losing a hop is exactly the failure
			// that made the causal walk unreliable in the first place.
			h.logger.Warn("could not resolve the causing run; assignment will root its own chain and record no dispatcher",
				"error", originErr, "author_run_id", body.AuthorRunID, "workspace_id", body.WorkspaceID)
		}
		if origin != "" {
			causingRun = body.AuthorRunID
		}
		// rootedAt is a FILL, so this is safe to call whether or not the caller
		// is mid-assignment: a scope that already has an origin keeps it, and the
		// delegation tree stays the authority on which chain this belongs to.
		scope = scope.rootedAt(origin)
	}
	// Outside the branch above on purpose: dispatchedBy's own guard is what
	// keeps a delegated row to ONE parent, and it can only do that if it is
	// reached in the delegation case. A caller that is mid-assignment and also
	// names a valid causing run arrives here with a non-empty causingRun, and
	// the guard drops it. That case is now testable rather than merely believed,
	// because the value reaching this line is one the server resolved:
	// TestAssignmentParentRun_DelegatedCallerNamingAValidRunStillKeepsOneParent.
	scope = scope.dispatchedBy(causingRun)
	if assignerCrewID != body.CrewID {
		connected, connErr := AreCrewsConnected(r.Context(), h.db, assignerCrewID, body.CrewID)
		if connErr != nil {
			h.logger.Error("check crew connection for assignment", "error", connErr)
			replyError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		if !connected {
			// Attribute the receipt only after the caller, workspace and source
			// run were verified. Keep task text out of the refusal audit record.
			if _, emitErr := h.journal.Emit(r.Context(), journal.Entry{
				WorkspaceID: body.WorkspaceID, CrewID: assignerCrewID,
				AgentID: assignedByID, TraceID: body.SourceRunID,
				Type: journal.EntryAssignmentRefused, Severity: journal.SeverityWarn,
				ActorType: journal.ActorAgent, ActorID: assignedByID,
				Summary: "assignment refused: crews are not connected",
				Payload: map[string]any{
					"reason": "crews_not_connected", "http_status": http.StatusForbidden,
					"source_crew_id": assignerCrewID, "target_crew_id": body.CrewID,
					"target_slug": body.TargetSlug,
					"task_sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(body.Task))),
				},
				Refs: map[string]any{"chat_id": body.ChatID},
			}); emitErr != nil {
				h.logger.Warn("assignment refusal journal emit failed", "error", emitErr)
			}
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "crews are not connected — create a crew connection first",
			})
			return
		}
	}

	// Look up the target agent by slug + crew_id
	var target targetAgentInfo
	err = h.db.QueryRowContext(r.Context(), `
		SELECT a.id, a.slug, a.name, COALESCE(a.role_title,''), COALESCE(a.system_prompt_legacy,''),
		       a.cli_adapter, COALESCE(a.llm_model,''), a.tool_profile, a.timeout_seconds, a.memory_enabled, c.slug,
		       COALESCE(a.status,'')
		FROM agents a
		JOIN crews c ON c.id = a.crew_id
		WHERE a.slug = ? AND a.crew_id = ? AND a.workspace_id = ? AND a.deleted_at IS NULL
	`, body.TargetSlug, body.CrewID, body.WorkspaceID).Scan(
		&target.ID, &target.Slug, &target.Name, &target.RoleTitle,
		&target.SystemPrompt, &target.CLIAdapter, &target.LLMModel,
		&target.ToolProfile, &target.TimeoutSeconds, &target.MemoryEnabled, &target.CrewSlug,
		&target.Status,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "target agent not found")
			return
		}
		replyInternalError(w, h.logger, "lookup target agent", err)
		return
	}

	if assignedByID == target.ID {
		replyError(w, http.StatusBadRequest, "cannot assign work to yourself")
		return
	}

	// A staged agent is not assignable. This is the pre-existing half of the
	// PENDING_REVIEW hole (see refuseHeldAgent): the sentinel was honoured only
	// by chatbridge, so a lead could hand work straight to an agent an operator
	// has not approved — including one another agent created for itself.
	//
	// 409, not 403: the target is not forbidden to this caller, it is in a state
	// that cannot accept work yet, and the answer changes the moment somebody
	// approves it. Same code ApproveHire returns for the mirror-image conflict.
	if held := refuseHeldAgent(target.Slug, target.Status); held != nil {
		h.logger.Info("assignment refused: target agent is held",
			"actor_agent_id", assignedByID, "target", target.Slug, "status", target.Status)
		writeJSON(w, http.StatusConflict, map[string]string{"error": held.Error()})
		return
	}

	// Create assignment record in PENDING state (group_id = chat_id for mission linkage)
	now := time.Now().UTC().Format(time.RFC3339)
	// mission_id derivation (closes the gap left after #2256): the sidecar's
	// handleAssign (internal/sidecar/assignment.go) and the routine
	// dispatcher's crewshipBody (internal/api/crewship_actions.go) never put
	// mission_id on this request — only the three original mission-work
	// paths (mission_tasks.go, mission_tasks_planning.go, DispatchMention in
	// issue_mentions.go) do. A delegation hop made FROM one of those runs (a
	// sub-agent calling /assign again while it is itself executing inside a
	// mission or a mention-dispatched run) would otherwise land with
	// mission_id permanently NULL, which is exactly the "every run for this
	// issue" gap #2256 set out to close.
	//
	// Derived here, once, rather than patching every caller: every creator
	// of a synthetic mission chat on this schema — ensureMissionChat here
	// and in internal/orchestrator/mission_tasks.go,
	// mission_handler_mutate.go's Create, issue_handler_workflow.go's
	// Start, cartographer's Fork, task_state.go — uses the mission's OWN id
	// as the chat's primary key. So "does a missions row exist at this
	// chat_id" is not a heuristic guess; it is the exact invariant those six
	// writers maintain and the exact FK target assignments.mission_id
	// points at (ON DELETE SET NULL).
	//
	// Checked by existence against missions(id), deliberately NOT by
	// chats.mode = 'MISSION': a chat can carry that mode with no backing
	// missions row — a mission hard-delete does not cascade to its chat
	// (see the ON DELETE SET NULL rationale on the mission_id migration),
	// and this package's own test fixtures (covAsgRig) seed a MISSION-mode
	// chat with no missions row at all. Trusting mode alone would either
	// mis-attribute an orphaned chat's delegation hops to a mission that no
	// longer exists, or — because mission_id's FK has no matching
	// row to point at — fail assignment creation outright. The existence
	// check can't produce that false positive: it IS the FK's own
	// precondition.
	missionID := body.MissionID
	if missionID == "" {
		var exists int
		// Workspace-scoped like every other read (I7): a mission id from
		// another workspace must not attribute this run, however unlikely a
		// CUID collision is.
		derivedErr := h.db.QueryRowContext(r.Context(),
			`SELECT 1 FROM missions WHERE id = ? AND workspace_id = ?`, body.ChatID, body.WorkspaceID).Scan(&exists)
		switch {
		case derivedErr == nil:
			missionID = body.ChatID
		case errors.Is(derivedErr, sql.ErrNoRows):
			// Genuinely chat-only — no missions row at this id. Leave
			// mission_id unset; that is the correct, honest answer.
		default:
			// Provenance, not a cap: a lookup failure here must not block
			// the assignment. It just leaves mission_id unattributed.
			h.logger.Warn("could not check chat_id against missions for mission_id derivation; leaving mission_id unset",
				"error", derivedErr, "chat_id", body.ChatID)
		}
	}

	// Keep the dispatched body and every journal emission on the persisted issue.
	body.MissionID = missionID
	if missionID != "" {
		r = r.WithContext(journal.WithMission(r.Context(), missionID))
	}

	var missionExists int
	var assignerName, commentID, commentBody string
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin assignment admission", err)
		return
	}
	defer tx.Rollback()
	if !assertLiveDelegationMembers(w, r, tx, h.logger, body.WorkspaceID, assignedByID, assignerCrewID, target.ID, body.CrewID, false) {
		return
	}
	if assignerCrewID != body.CrewID {
		connected, err := AreCrewsConnected(r.Context(), tx, assignerCrewID, body.CrewID)
		if err != nil {
			replyInternalError(w, h.logger, "recheck assignment crew connection", err)
			return
		}
		if !connected {
			replyError(w, http.StatusForbidden, "crews are no longer connected")
			return
		}
	}
	originID, err := hostWorkOrigin(r.Context(), tx, body.WorkspaceID)
	if err != nil {
		writeChatIssueError(w, err)
		return
	}
	if body.SourceRunID != "" {
		chat, err := delegationExecutionChat(r.Context(), tx, body.SourceRunID, assignedByID, body.WorkspaceID)
		if err != nil {
			writeChatIssueError(w, err)
			return
		}
		if chat != body.ChatID {
			writeChatIssueError(w, runauthority.ErrIdentityMismatch)
			return
		}
	}
	if body.SourceRunID != "" {
		origin, err := runauthority.CaptureOrigin(r.Context(), tx, body.SourceRunID, assignedByID, body.WorkspaceID)
		if err != nil {
			writeChatIssueError(w, err)
			return
		}
		if origin.ID != "" {
			originID = origin.ID
		}
	}
	if originID != "" {
		authority, err := runauthority.ValidateOrigin(r.Context(), tx, originID, assignedByID, body.WorkspaceID)
		if err != nil {
			writeChatIssueError(w, err)
			return
		}
		var isIssue bool
		if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM missions WHERE id=? AND workspace_id=?)`, body.ChatID, body.WorkspaceID).Scan(&isIssue); err != nil {
			replyInternalError(w, h.logger, "assignment issue scope", err)
			return
		}
		if isIssue {
			allowed, err := issueRequesterAllowed(r.Context(), tx, authority.HumanAuthority.UserID, body.WorkspaceID, "updated")
			if err != nil {
				replyInternalError(w, h.logger, "assignment requester permission", err)
				return
			}
			if !allowed {
				writeChatIssueError(w, errChatIssueRequesterForbidden)
				return
			}
		}
	}
	body.ChatOriginID = originID
	assignmentID, err := insertCappedAssignment(r.Context(), tx, scope, delegationLim,
		agentCaller(assignedByID), cappedAssignment{
			WorkspaceID:     body.WorkspaceID,
			ChatID:          body.ChatID,
			TargetID:        target.ID,
			Task:            body.Task,
			GroupID:         body.ChatID,
			CreatedAt:       now,
			MissionID:       missionID, // derived above when the body omits it (#2279)
			AuthorAgentID:   body.AuthorAgentID,
			CreatedByUserID: body.CreatedByUserID,
		})
	if err != nil {
		if work.IsIngressFull(err) {
			w.Header().Set("Retry-After", "5")
			replyError(w, http.StatusTooManyRequests, err.Error())
			return
		}
		var refusal *delegationRefusal
		if errors.As(err, &refusal) {
			h.logger.Info("assignment refused by delegation fan-out cap at insert",
				"actor_agent_id", assignedByID, "chat_id", body.ChatID, "parent_assignment_id", scope.ParentID)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": refusal.Error()})
			return
		}
		replyInternalError(w, h.logger, "create assignment", err)
		return
	}

	if _, err := tx.ExecContext(r.Context(), `UPDATE assignments SET chat_origin_id=NULLIF(?, '') WHERE id=? AND workspace_id=?`, originID, assignmentID, body.WorkspaceID); err != nil {
		replyInternalError(w, h.logger, "persist assignment origin", err)
		return
	}
	if body.RequestKey != "" {
		if _, err := tx.ExecContext(r.Context(), `UPDATE assignments SET request_run_id=?, request_key=?, request_hash=? WHERE id=? AND workspace_id=?`,
			body.SourceRunID, body.RequestKey, assignmentRequestHash(body), assignmentID, body.WorkspaceID); err != nil {
			if isAssignmentRequestKeyErr(err) {
				_ = tx.Rollback()
				if answered, replayErr := replayAssignment(w, r.Context(), h.db, body, assignedByID); replayErr == nil && answered {
					return
				}
			}
			replyInternalError(w, h.logger, "persist assignment request key", err)
			return
		}
	}
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM missions WHERE id=? AND workspace_id=?`, body.ChatID, body.WorkspaceID).Scan(&missionExists); err != nil {
		replyInternalError(w, h.logger, "assignment issue scope", err)
		return
	}
	if missionExists == 1 {
		_ = tx.QueryRowContext(r.Context(), `SELECT name FROM agents WHERE id=?`, assignedByID).Scan(&assignerName)
		if assignerName == "" {
			assignerName = "Lead"
		}
		taskPreview := body.Task
		if len(taskPreview) > 300 {
			taskPreview = taskPreview[:300] + "..."
		}
		commentID = generateCUID()
		commentBody = fmt.Sprintf("**%s assigned work to %s**\n\n%s", assignerName, target.Name, taskPreview)
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at,chat_origin_id) VALUES(?,?,'agent',?,?,?,?,NULLIF(?,''))`, commentID, body.ChatID, assignedByID, commentBody, now, now, originID); err != nil {
			replyInternalError(w, h.logger, "assignment issue comment", err)
			return
		}
		if err := runauthority.KeepIssueQuestion(r.Context(), tx, body.ChatID, body.WorkspaceID, originID); err != nil {
			replyInternalError(w, h.logger, "assignment issue origin", err)
			return
		}
		if _, err := tx.ExecContext(r.Context(), `UPDATE missions SET assignee_id=?,assignee_type='agent',delegate_agent_id=?,updated_at=? WHERE id=? AND workspace_id=?`, target.ID, target.ID, now, body.ChatID, body.WorkspaceID); err != nil {
			replyInternalError(w, h.logger, "assignment issue delegate", err)
			return
		}
	}
	created := map[string]string{
		"assignment_id": assignmentID,
		"status":        "PENDING",
	}
	if err := recordRoutineStepEffectTx(r.Context(), tx, http.StatusCreated, created); err != nil {
		writeRoutineStepEffectError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit assignment admission", err)
		return
	}

	// Broadcast assignment_created event to the session channel
	broadcastChannelEvent(h.hub, "session", body.ChatID, "assignment_created",
		map[string]string{
			"id":     assignmentID,
			"target": body.TargetSlug,
			"task":   body.Task,
		})

	// Mirror to the journal so the assignment lifecycle (created →
	// running → completed/failed) shows up in the unified Timeline.
	// Severity stays at info because creation is routine — escalate to
	// warn/error only on failure terminal states.
	taskPreviewForSummary := body.Task
	if len(taskPreviewForSummary) > 120 {
		taskPreviewForSummary = taskPreviewForSummary[:120] + "…"
	}
	// The validated issue identity is carried by the journal context. Ordinary
	// chat assignments keep only their chat reference.
	if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: body.WorkspaceID,
		CrewID:      body.CrewID,
		AgentID:     target.ID,
		Type:        journal.EntryAssignmentCreate,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorAgent,
		ActorID:     assignedByID,
		Summary:     fmt.Sprintf("assigned %s → %s: %s", body.TargetSlug, target.Name, taskPreviewForSummary),
		Payload: map[string]any{
			"assignment_id": assignmentID,
			"chat_id":       body.ChatID,
			"target_slug":   body.TargetSlug,
			"actor_name":    target.Name,
			"target_id":     target.ID,
			"task":          body.Task,
		},
		Refs: map[string]any{"assignment_id": assignmentID, "chat_id": body.ChatID},
	}); jerr != nil {
		h.logger.Warn("assignment journal emit (create) failed", "error", jerr, "assignment_id", assignmentID)
	}

	h.logger.Info("assignment created",
		"assignment_id", assignmentID,
		"target", body.TargetSlug,
		"crew_id", body.CrewID,
	)

	// Durable comment and assignee updates committed with admission above.
	if missionExists == 1 {
		// Mirror the comment into the journal so mission discussion
		// shows up in the unified Timeline alongside operational
		// events. Mission comments today are sparse (auto-generated
		// "X assigned work to Y") so volume is bounded.
		commentSummary := commentBody
		if len(commentSummary) > 200 {
			commentSummary = commentSummary[:200] + "…"
		}
		// Mission comment emit lands under the existing missions row
		// (we already verified `missionExists == 1` above), so passing
		// MissionID is safe here. Other branches in this file
		// deliberately skip MissionID because their ChatID is not
		// guaranteed to have a corresponding missions row.
		if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
			WorkspaceID: body.WorkspaceID,
			AgentID:     assignedByID,
			MissionID:   body.ChatID,
			Type:        journal.EntryMissionComment,
			Severity:    journal.SeverityInfo,
			ActorType:   journal.ActorAgent,
			ActorID:     assignedByID,
			Summary:     commentSummary,
			Payload: map[string]any{
				"comment_id":  commentID,
				"mission_id":  body.ChatID,
				"author_name": assignerName,
				"target_name": target.Name,
				"target_slug": target.Slug,
				"body":        commentBody,
			},
			Refs: map[string]any{"comment_id": commentID, "mission_id": body.ChatID},
		}); jerr != nil {
			h.logger.Warn("mission comment journal emit failed", "error", jerr, "comment_id", commentID)
		}

		// Activity — through the shared emitter (issue_events.go), not a bare
		// INSERT: this was one of the two writers §9.1 (PRD-ISSUES-AND-
		// ROUTINES-2026, #2332/B1) named as bypassing seq allocation and the
		// journal. body.ChatID is a real missions.id here (see the comment
		// above the mission-comment journal emit a few lines up), so the
		// emitter resolves workspace/crew and this now also produces a
		// journal entry — previously this delegation path was audited but
		// never notified.
		h.events().log(r.Context(), issueEvent{
			MissionID: body.ChatID,
			ActorType: "agent",
			ActorID:   assignedByID,
			Action:    actionAssigneeChanged,
			Details:   fmt.Sprintf("%s assigned to %s (@%s)", assignerName, target.Name, target.Slug),
		})

		// Broadcast update
		if h.hub != nil {
			h.hub.Broadcast("workspace:"+body.WorkspaceID, ws.ServerMessage{
				Type: "issue.updated", Channel: "workspace:" + body.WorkspaceID,
				Payload: map[string]string{"id": body.ChatID, "assignee": target.Slug},
			})
		}
	}

	// Run the sub-agent asynchronously
	// Both handles, for the reason given in auth.go's mail send: the
	// per-handler WaitGroup serves callers that know about it, and
	// beginBackgroundWork serves the fixture drain that does not.
	h.dispatchWG.Add(1)
	finish := beginBackgroundWork()
	go func() {
		defer finish()
		defer h.dispatchWG.Done()
		h.runAssignment(context.Background(), assignmentID, body, target)
	}()

	writeJSON(w, http.StatusCreated, created)
}

// targetAgentInfo holds the agent fields needed to run an assignment.

func (h *AssignmentHandler) runAssignment(
	ctx context.Context,
	assignmentID string,
	body createAssignmentBody,
	target targetAgentInfo,
) {
	// New assignments are executed exclusively by the durable dispatcher.
	// The compatibility body remains available only for unlinked legacy runs.
	if ownedAssignmentExecution(ctx) == nil {
		workID, err := assignmentWorkID(ctx, h.db, assignmentID)
		if err != nil {
			h.logger.Error("assignment work ownership unavailable", "error", err)
			return
		}
		if workID != "" {
			if h.workHint != nil {
				h.workHint(workID)
			}
			return
		}
	}
	ctx = withStepChatOrigin(ctx, h.db, h.logger, body.WorkspaceID, body.ChatID)
	var originID string
	originErr := h.db.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,''),COALESCE(created_by_user_id,'') FROM assignments WHERE id=? AND workspace_id=?`, assignmentID, body.WorkspaceID).Scan(&originID, &body.CreatedByUserID)
	if originErr != nil && !errors.Is(originErr, sql.ErrNoRows) {
		h.logger.Error("load assignment origin", "error", originErr, "assignment_id", assignmentID)
		return
	}
	if body.ChatOriginID != "" && body.ChatOriginID != originID {
		h.logger.Error("assignment origin changed", "assignment_id", assignmentID)
		return
	}
	body.ChatOriginID = originID
	if originID != "" {
		if _, err := runauthority.ValidateOrigin(ctx, h.db, originID, target.ID, body.WorkspaceID); err != nil {
			reason := "requester authority is no longer available"
			if errors.Is(err, runauthority.ErrStartByPerson) {
				reason = strings.TrimPrefix(err.Error(), runauthority.ErrUnavailable.Error()+": ")
			}
			h.finishAssignment(ctx, assignmentID, "", body.ChatID, body.TargetSlug, body.WorkspaceID, "", reason, nil)
			return
		}
		ctx = runauthority.WithOriginID(ctx, originID)
	}
	// Channel work can wait in the general assignment queue. Revalidate its
	// permission at the execution door as every queue pump can reach us.
	if allowed, err := h.authorizeConversationAssignment(ctx, assignmentID); err != nil {
		h.logger.Error("conversation assignment authorization failed", "assignment_id", assignmentID, "error", err)
		return
	} else if !allowed {
		return
	}
	// Tier 1 cooperative stop, checked before ANYTHING is spent on this
	// assignment — before the pre_task_delegation hook below, before
	// container provisioning, before the exec that would actually run the
	// agent. Every door that reaches runAssignment (Create, DispatchAssignment,
	// the dispatch-pump retry, and the @mention path — see the four call
	// sites of runAssignment in this package) funnels through here, so this
	// one check is what makes "stop starting new work" true regardless of
	// which door dispatched this row. A row that was already RUNNING when
	// Stop was called has already passed this point; finishAssignment
	// applies the same cancel_requested_at check again once that run
	// eventually completes, so a late completion still lands as CANCELLED
	// rather than resurrecting as COMPLETED/FAILED.
	if h.assignmentCancelRequested(ctx, assignmentID) {
		h.logger.Info("assignment dispatch skipped: cancel already requested",
			"assignment_id", assignmentID, "target", body.TargetSlug)
		h.finishAssignment(ctx, assignmentID, "", body.ChatID, body.TargetSlug, body.WorkspaceID, "", "", nil)
		return
	}

	// Cross-surface exclusivity: at most one live RunAgent exec per AGENT,
	// matching chatbridge.Bridge's per-chat guard on the chat-send door (see
	// chatbridge.AgentRunLock's doc). Two runAssignment calls for the SAME
	// agent — from /assign, an @mention, or a chat send racing an
	// assignment — would otherwise both reach setupTmuxExec.
	//
	// The reason the lock originally gave for that being fatal is GONE as of
	// E0: the two runs no longer race an identical tmux session name and an
	// identical /tmp scratch set, because TmuxSessionName is now
	// (agentSlug, runID) and every derived file with it, so the second exec's
	// opening `tmux kill-session` names its OWN session and cannot tear down
	// the first run mid-turn (internal/orchestrator/orchestrator_exec_env.go).
	//
	// The lock stays regardless. E0 removed the runtime-path collision, not
	// the admission decision about how many runs of one agent may be live at
	// once — that is the parallel profile's call to make, deliberately not
	// this file's, and lifting the lock here would silently enable
	// concurrency nothing else has budgeted for. Claimed FIRST,
	// before the pre_task_delegation hook or any DB write, so a losing call
	// spends nothing beyond this check — same "cheapest check first"
	// placement as the hook comment below.
	//
	// h.agentRunLock is nil only when a caller hasn't wired SetAgentRunLock
	// (tests, or a build that predates it); nil is fail-open (pre-existing
	// unguarded behaviour) rather than fail-closed, matching h.provisioner
	// and h.resolver's nil handling elsewhere in this file.
	//
	// releaseLock is called explicitly right before every finishAssignment
	// call below (not just deferred) — see the rationale on
	// requeueForLockLoss and finishAssignment's queue-drain step. In short:
	// finishAssignment calls pumpAndDispatch synchronously, and that pump
	// must see this agent's slot as free. A plain `defer h.agentRunLock.
	// End(...)` only runs once runAssignment itself returns, which is AFTER
	// the in-body finishAssignment call (and therefore after its pump
	// already ran) — so the very completion that should unblock this
	// agent's own queued row would find the lock still (falsely) held and
	// requeue it again, stalling until an unrelated crew completion or the
	// stuck-QUEUED sweeper eventually retries it. Calling releaseLock()
	// immediately before each finishAssignment closes that window; the
	// deferred call remains only as a safety net for a path that forgets to
	// (or a panic).
	lockReleased := false
	releaseLock := func() {
		if h.agentRunLock != nil && !lockReleased {
			if execution := ownedAssignmentExecution(ctx); execution != nil {
				execution.launch.mu.Lock()
				requested := execution.launch.requested
				execution.launch.mu.Unlock()
				if requested && execution.exitCode == nil {
					execution.release = func() { h.agentRunLock.End(target.ID) }
					return
				}
			}
			lockReleased = true
			h.agentRunLock.End(target.ID)
		}
	}
	if h.agentRunLock != nil {
		if ownedAssignmentExecution(ctx) != nil && !h.agentRunLock.Acquire(ctx, target.ID) {
			return
		} else if ownedAssignmentExecution(ctx) == nil && !h.agentRunLock.TryStart(target.ID) {
			reason := fmt.Sprintf(
				"agent %s already has a live run in progress; queuing this dispatch behind it "+
					"instead of starting a second concurrent exec into the same agent "+
					"container/tmux session — it will be picked up once the live run finishes",
				body.TargetSlug)
			h.logger.Info("assignment requeued: agent busy",
				"assignment_id", assignmentID, "target", body.TargetSlug, "agent_id", target.ID,
				"reason", reason)
			// Losing the lock means nothing failed — the work merely has to
			// wait its turn behind the agent's own live run. Requeue rather
			// than FAILED (see requeueForLockLoss doc): the row is picked up
			// again by pumpAndDispatch the next time ANY assignment in this
			// crew completes (including, correctly, the one currently
			// holding the lock — see releaseLock above), by a fresh pump
			// requeueLockLossAndMaybeDrain triggers itself when some OTHER
			// crew member's row can use the slot this requeue just freed
			// (defect #1, #2269 follow-up — before this fix, that pump never
			// happened here at all, so a queued row for a DIFFERENT, idle
			// agent could sit behind this bounce until an unrelated
			// completion or the sweeper eventually got to it), or by the
			// stuck-QUEUED sweeper as a backstop.
			//
			// The row may be RUNNING (claimCrewSlot/pumpCrewQueue already
			// flipped it before calling us) or still PENDING (the
			// LeadPlanning bypass never goes through the crew-budget CAS) —
			// requeueForLockLoss (inside requeueLockLossAndMaybeDrain)
			// accepts either.
			h.requeueLockLossAndMaybeDrain(ctx, assignmentID, body.CrewID, target.ID, body.ChatID, body.WorkspaceID, body.TargetSlug)
			return
		}
		defer releaseLock()
	}

	// pre_task_delegation: the one point every delegation door (sidecar
	// /assign's Create, its dispatch-pump retry, the mission engine's
	// DispatchAssignment, and the @mention DispatchMention) converges on
	// before a delegated task actually starts running — the assignment row
	// already exists by the time we get here, but nothing has been spent on
	// it yet (no container exec, no LLM call). A blocking hook can refuse
	// the hand-off here; a non-blocking one just observes it. Dispatched
	// before runID exists, so a refusal is reported through finishAssignment
	// on the runID=="" path it already documents for early dispatch failures:
	// no run.* terminal entry (no run ever started), but the assignment.*
	// terminal entry and the status update still land.
	//
	// We fail closed on BOTH error kinds — a gate that cannot be evaluated
	// must not be treated as passed — but say which happened. A
	// *hooks.BlockedError is a hook deciding no; a *hooks.DispatchError is
	// the registry being unreadable or a handler being broken, and calling
	// that "blocked" sends the operator hunting for a policy that does not
	// exist (this is the distinction internal/hooks/types.go's DispatchError
	// doc asks call sites to preserve).
	//
	// DispatchError is checked FIRST, and that order is load-bearing.
	// Dispatch returns errors.Join(dispatchErrs..., blocked) when one
	// blocking hook fails to run and a LATER one blocks — so the joined
	// error satisfies errors.As for both. Asking about BlockedError first
	// would report a clean policy refusal and silently swallow the fact
	// that a hook never ran at all, which is the louder of the two facts.
	if hookErr := hooks.Dispatch(ctx, h.db, h.journal, hooks.EventPreTaskDelegation, hooks.EventContext{
		WorkspaceID: body.WorkspaceID,
		CrewID:      body.CrewID,
		AgentID:     target.ID,
		Payload: map[string]any{
			"assignment_id": assignmentID,
			"target_slug":   body.TargetSlug,
			"chat_id":       body.ChatID,
		},
	}); hookErr != nil {
		reason := "pre_task_delegation hook blocked"
		var dispatchErr *hooks.DispatchError
		var blocked *hooks.BlockedError
		if errors.As(hookErr, &dispatchErr) || !errors.As(hookErr, &blocked) {
			reason = "pre_task_delegation hook could not be evaluated"
		}
		h.logger.Info("assignment refused: "+reason,
			"assignment_id", assignmentID, "target", body.TargetSlug, "error", hookErr)
		releaseLock()
		h.finishAssignment(ctx, assignmentID, "", body.ChatID, body.TargetSlug, body.WorkspaceID, "",
			fmt.Sprintf("%s: %v", reason, hookErr), nil)
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)

	// Session provenance for the terminal run record, filled in once the CLI
	// stream starts (below). Declared up here so every finishAssignment call
	// site can pass it, including the early-dispatch bails that return before
	// an agent runs: those pass it still nil, the getters are nil-safe, and a
	// run that never reached a CLI records nothing rather than blank fields.
	var acc *orchestrator.Accumulator

	// Record the sub-agent run via the journal — this is the source of
	// truth for "run started" post Phase J. trace_id == runID groups
	// every entry the assignment will produce.
	runID := generateCUID()
	if execution := ownedAssignmentExecution(ctx); execution != nil {
		runID = execution.assignment.RunID
	}
	// body.MissionID is set only for mission (issue) dispatches — the mission
	// engine threads ms.ID through DispatchRequest.MissionID. For a lead's
	// `curl localhost:9119/assign` chat run it is empty. Setting it on the
	// run-scoped entries lets a client fetch the issue's full run timeline via
	// `GET /api/v1/journal?mission_id={missionID}`. Empty is safe: nullable()
	// persists NULL so the missions FK is never tripped on a chat-only run.
	missionID := body.MissionID
	// Creator attribution ([4], #810) — attribute the run to whoever
	// reported the mission (human or authoring agent), not just the
	// executing target. Threaded from missions v129 columns → DispatchRequest
	// → body. Omitted when empty (sidecar /assign chat run, legacy mission).
	runStartedPayload := map[string]any{
		"host_admitted":    true,
		"trigger_type":     "ASSIGNMENT",
		"chat_id":          body.ChatID,
		"assignment_id":    assignmentID,
		"assigned_by_chat": body.ChatID,
		"target_slug":      body.TargetSlug,
	}
	if body.ChatOriginID != "" {
		runStartedPayload["chat_origin_id"] = body.ChatOriginID
	}
	if body.CreatedByUserID != "" {
		runStartedPayload["created_by_user_id"] = body.CreatedByUserID
		if body.ChatOriginID == "" {
			runStartedPayload["requester_authority_missing"] = true
		}
	}
	if body.AuthorAgentID != "" {
		runStartedPayload["author_agent_id"] = body.AuthorAgentID
	}
	if _, err := h.emitAssignmentRunStarted(ctx, journal.Entry{
		WorkspaceID: body.WorkspaceID,
		CrewID:      body.CrewID, // target was resolved within this crew
		AgentID:     target.ID,
		MissionID:   missionID,
		Type:        journal.EntryRunStarted,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorOrchestrator,
		Summary:     fmt.Sprintf("run %s started (assignment)", shortRunID(runID)),
		Payload:     runStartedPayload,
		Refs:        map[string]any{"assignment_id": assignmentID},
		TraceID:     runID,
	}); err != nil {
		h.logger.Error("create run record for assignment", "error", err, "assignment_id", assignmentID)
		if execution := ownedAssignmentExecution(ctx); execution != nil {
			execution.runErr = err
			releaseLock()
			h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, "", "run start journal persistence failed", nil)
			return
		}
		if body.ChatOriginID != "" {
			h.finishAssignment(ctx, assignmentID, "", body.ChatID, body.TargetSlug, body.WorkspaceID, "", "durable inherited run authority unavailable", nil)
			return
		}
		runID = "" // prevent finishAssignment from emitting a terminal entry
	}

	// Stamp the run id onto ctx so downstream journal emits inside this
	// assignment (LLM calls, exec, network egress, etc.) inherit the
	// same trace_id without each callsite having to pass runID by hand.
	if runID != "" {
		ctx = journal.WithRunID(ctx, runID)
	}
	// Likewise stamp the mission id so downstream run-scoped emits inherit
	// mission_id and join the issue's timeline. No-op when missionID == "".
	if missionID != "" {
		ctx = journal.WithMission(ctx, missionID)
	}

	// Mark assignment as RUNNING
	if _, err := h.db.ExecContext(ctx,
		`UPDATE assignments SET status='RUNNING', started_at=? WHERE id=?`, now, assignmentID); err != nil {
		h.logger.Error("update assignment to running", "error", err, "assignment_id", assignmentID)
	}

	// B4 lease (§9.4/§17, #2343, F8): stamp this process as the owner of
	// the RUNNING row and start renewing it for as long as this function
	// keeps running. This is the ONE point every dispatch door reaches
	// unconditionally (claimCrewSlot/pumpCrewQueue already flipped the row
	// to RUNNING before calling us; the LeadPlanning bypass skips both and
	// relies on the UPDATE just above), so it is where the lease's story
	// starts regardless of which door dispatched this run. The heartbeat is
	// stopped via `defer`, which fires on EVERY return below (early bails on
	// provisioning/build/backup-guard failure, the exec error path, and the
	// success path) without each of those call sites needing its own stop
	// call.
	//
	// Skip starting the heartbeat when the stamp itself did not land
	// (stamped=false, or a hard DB error): there is nothing to renew, and a
	// heartbeat goroutine started anyway would just find lease_owner still
	// unset on its first tick and exit immediately — starting it would be
	// harmless but pointless. The row is left exactly as any pre-B4 row
	// would be (lease_expires_at NULL), so it still recovers via the
	// legacy process-start heuristic; see stampInitialLease's own doc
	// comment for why the fuller fix (status-aware cleanup before the exec
	// spends anything) is out of this PR's scope.
	var stamped bool
	var stampErr error
	if ownedAssignmentExecution(ctx) == nil {
		stamped, stampErr = stampInitialLease(ctx, h.db, assignmentID, time.Now(), defaultLeaseTTL)
	}
	if stampErr != nil {
		h.logger.Warn("stamp initial lease", "error", stampErr, "assignment_id", assignmentID)
	}
	if stampErr == nil && stamped && ownedAssignmentExecution(ctx) == nil {
		stopHeartbeat := h.startLeaseHeartbeat(ctx, assignmentID, defaultLeaseHeartbeatInterval, defaultLeaseTTL)
		defer stopHeartbeat()
	}

	// B4 session state (§10.1, #2343): "pending -> active requires winning
	// the run-claim CAS; only a live run may hold active". This row just
	// won that CAS (the UPDATE above), so if it carries a session
	// (assignments.session_id, B1/B3), that session becomes 'active' here.
	// No-op for a run with no session (a mission task, a root /assign, or
	// the issue_agent_sessions flag off at dispatch time).
	activateSessionForAssignment(ctx, h.db, h.hub, body.WorkspaceID, assignmentID)

	// post_task_delegation: the hand-off itself is done — the assignment
	// exists, the run record is journaled, and the row now says RUNNING.
	// Fire-and-forget like post_agent_stop below: a hook here observes that
	// delegation happened, it does not gate what already has a runID.
	//
	// Dispatched AFTER the RUNNING update, not before it, for the same
	// reason post_peer_conversation waits for its terminal state: an
	// observation hook that reads back the row it was told about must not
	// see a status the platform has already moved past. Fired before the
	// update, every handler that queried `assignments` saw PENDING for a
	// delegation the event itself declared had started.
	//
	// context.Background(), not ctx, matching the other post_* sites: the
	// dispatcher runs observation handlers on a background context but does
	// the registry lookup on the one it is given, so a caller cancelled
	// mid-flight would silently drop the observation rather than record it.
	_ = hooks.Dispatch(context.Background(), h.db, h.journal, hooks.EventPostTaskDelegation, hooks.EventContext{
		WorkspaceID: body.WorkspaceID,
		CrewID:      body.CrewID,
		AgentID:     target.ID,
		Payload: map[string]any{
			"assignment_id": assignmentID,
			"target_slug":   body.TargetSlug,
			"chat_id":       body.ChatID,
			"run_id":        runID,
		},
	})
	// Resolve the assigner (assigned_by_id) so the RUNNING entry carries
	// the same "from" the created entry does. Without this the emit left
	// actor_id empty, and every activity-feed reader (CLI + dashboard)
	// fell back to agent_id — the TARGET — rendering the row as the agent
	// assigning work to itself. Best-effort: a missing assigner just
	// leaves the from column blank, same as any unresolved actor.
	var runAssignerID string
	if err := h.db.QueryRowContext(ctx,
		`SELECT COALESCE(assigned_by_id,'') FROM assignments WHERE id=?`, assignmentID).Scan(&runAssignerID); err != nil {
		h.logger.Warn("resolve assigner for assignment.running emit", "error", err, "assignment_id", assignmentID)
	}
	// Mirror RUNNING to the journal so the Timeline records the
	// kick-off. Without this the gap between "created" and the first
	// exec.command can be seconds-to-minutes (image pull, container
	// boot) and the user has no signal that work is actually happening.
	// MissionID is the real mission id for an issue dispatch (or "" for a
	// chat-only run, in which case nullable() stores NULL and the missions
	// FK is not tripped). Note: this differs from assignment.created above,
	// which keys off body.ChatID (a chat-session id with no guaranteed
	// missions row) and so must omit MissionID. trace_id ties the entry
	// back to the run; chat_id lives in payload + refs. CrewID mirrors the
	// created entry so a crew-scoped feed query keeps the row.
	if _, jerr := h.journal.Emit(ctx, journal.Entry{
		WorkspaceID: body.WorkspaceID,
		CrewID:      body.CrewID,
		AgentID:     target.ID,
		MissionID:   missionID,
		Type:        journal.EntryAssignmentRun,
		Severity:    journal.SeverityInfo,
		// The orchestrator performs the transition, but the assignment's
		// "from" is the assigner — mirror the created entry so the feed's
		// from→to reads assigner→target consistently across the lifecycle.
		ActorType: journal.ActorOrchestrator,
		ActorID:   runAssignerID,
		Summary:   fmt.Sprintf("assignment %s running on %s", shortRunID(assignmentID), body.TargetSlug),
		Payload: map[string]any{
			"assignment_id": assignmentID,
			"target_slug":   body.TargetSlug,
			"target_id":     target.ID,
			"started_at":    now,
		},
		Refs:    map[string]any{"assignment_id": assignmentID, "chat_id": body.ChatID},
		TraceID: runID,
	}); jerr != nil {
		h.logger.Warn("assignment journal emit (running) failed", "error", jerr, "assignment_id", assignmentID)
	}
	broadcastChannelEvent(h.hub, "session", body.ChatID, "assignment_running",
		map[string]string{
			"id":     assignmentID,
			"target": body.TargetSlug,
		})
	broadcastWorkspaceEvent(h.hub, body.WorkspaceID, "assignment.updated",
		map[string]string{
			"id":     assignmentID,
			"status": "RUNNING",
			"target": body.TargetSlug,
		})

	if h.orch == nil {
		releaseLock()
		h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, "", "orchestrator not available", acc)
		return
	}

	// Ensure the crew's devcontainer image is built BEFORE we try to run the
	// agent. A cold crew (just seeded, never provisioned, or with a cache tag
	// pruned from the daemon) would otherwise be started from the bare runtime
	// image — which has no `claude` CLI — and the exec would die with exit 127
	// ("stdbuf: failed to run command 'claude'"). EnsureProvisioned blocks
	// until the build finishes, emitting the provision.* events the top-right
	// toolbar popover renders, so dispatch shows "preparing container" and then
	// runs instead of failing. nil provisioner (Docker disabled) skips the gate.
	if h.provisioner != nil {
		if perr := h.provisioner.EnsureProvisioned(ctx, body.CrewID, body.WorkspaceID, 0); perr != nil {
			h.logger.Error("ensure provisioned for assignment", "error", perr,
				"assignment_id", assignmentID, "crew_id", body.CrewID)
			releaseLock()
			h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, "",
				fmt.Sprintf("preparing the crew container failed: %v", perr), acc)
			return
		}
	}

	// Resolve the crew's full runtime config so the container is created from
	// the PROVISIONED image (with claude + tools), not the bare runtime
	// default. Fail closed if resolution fails: buildCrewRuntimeConfig is also
	// the step that proves the crew exists in this workspace and isn't
	// soft-deleted, and carries the cached image / network / env / capability
	// settings — falling back to the bare {slug, id} path could start a
	// deleted or misconfigured crew from the base image and bypass all of it.
	var (
		containerID string
		err         error
	)
	crewCfg, cfgErr := buildCrewRuntimeConfig(ctx, h.db, body.CrewID, body.WorkspaceID)
	if cfgErr != nil {
		h.logger.Error("resolve crew runtime config for assignment",
			"error", cfgErr, "crew_id", body.CrewID, "assignment_id", assignmentID)
		releaseLock()
		h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, "",
			fmt.Sprintf("resolve crew runtime config: %v", cfgErr), acc)
		return
	}
	// Journal + live-stream the runtime container-preparation steps the
	// provider emits while ensuring the crew container, so an agent-triggered
	// container creation is auditable exactly like an explicit provisioning job
	// (nothing prepared silently). nil provisioner → nil sink → provider no-op.
	if h.provisioner != nil {
		crewCfg.ProvisionSink = h.provisioner.RuntimeProvisionSink(ctx, body.CrewID, body.WorkspaceID)
	}
	runtimeUse, err := h.orch.AcquireContainerCfg(ctx, crewCfg, body.WorkspaceID)
	defer runtimeUse.Release()
	containerID = runtimeUse.ContainerID()
	if err != nil {
		h.logger.Error("get container for assignment", "error", err, "assignment_id", assignmentID)
		releaseLock()
		h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, "",
			fmt.Sprintf("container error: %v", err), acc)
		return
	}

	// Collect agent output. The shared buffering handler runs underneath for
	// its session-init capture only — this path keeps its own text collection
	// (joinAssignmentOutput caps and truncates what becomes result_summary,
	// which the accumulator's plain concatenation would not).
	var outputParts []string
	textBlockBreak := false
	base, bufAcc := orchestrator.NewBufferingHandler(orchestrator.BufferingHandlerOpts{
		CaptureResultMeta: true,
	})
	acc = bufAcc
	handler := func(event orchestrator.AgentEvent) {
		if body.MissionID != "" && h.hub != nil {
			metadata := map[string]any{"agent_id": target.ID, "agent_name": target.Name, "run_id": runID, "assignment_id": assignmentID}
			if original, ok := event.Metadata.(map[string]any); ok {
				for key, value := range original {
					metadata[key] = value
				}
			}
			typ := event.Type
			if typ == "error" {
				typ = "assignment_error"
			}
			if typ == "done" {
				typ = "assignment_done"
			}
			metadata["agent_id"] = target.ID
			metadata["agent_name"] = target.Name
			metadata["run_id"] = runID
			metadata["assignment_id"] = assignmentID
			h.hub.EmitSessionEvent(body.ChatID, ws.ChatEvent{Type: typ, Content: event.Content, Metadata: metadata})
		}

		// Text events are streaming deltas; a tool call between them ends
		// one assistant text block and the next text starts another. Keep
		// them apart so "I'll create it now." and "ENG-6" do not run together.
		if (event.Type == "tool_call" || event.Type == "tool_result") && len(outputParts) > 0 {
			textBlockBreak = true
		}
		if event.Type == "text" && event.Content != "" {
			outputParts = appendAssignmentText(outputParts, event.Content, textBlockBreak)
			textBlockBreak = false
		}
		base(event)
	}

	agentRole := "AGENT"
	// Every assignment can be the first run in a cold crew container. The
	// orchestrator's serialized settle operation reuses a compatible warm
	// sidecar; skipping it instead delivered provider credentials directly to
	// worker CLIs and left cold mentions without the network/auth boundary.
	if body.LeadPlanning {
		agentRole = "LEAD" // Lead planning: full LEAD privileges with sidecar
	}

	req, buildErr := h.buildAssignmentRunRequest(ctx, body, target, containerID, agentRole, runID)
	req.RuntimeUse = runtimeUse
	if buildErr != nil {
		// Fail closed: the single builder could not assemble the request (no
		// resolver / resolve failure). Surface it as an assignment failure
		// rather than dispatch an MCP-blind, HITL-inert degraded run.
		h.logger.Error("assignment dispatch build failed", "error", buildErr, "assignment_id", assignmentID)
		releaseLock()
		h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, "",
			fmt.Sprintf("dispatch error: %v", buildErr), acc)
		return
	}

	// B7 (§10.3 Tier 2, #2356): persist which exec is this run's live
	// process the moment it starts, so a hard stop can find it again by
	// pid. context.Background(), not ctx: this fires from inside the run
	// goroutine and must land even if the very next thing that happens is
	// ctx being cancelled by a stop request racing the exec's own start —
	// the whole point is that a hard stop arriving a moment later still
	// finds a row to read. Best-effort like every other side-write in this
	// path: a failed UPDATE degrades Tier 2 to "unsupported for this run",
	// never blocks or fails the run itself.
	if execution := ownedAssignmentExecution(ctx); execution != nil {
		location := orchestrator.RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: req.RunID}
		if err := execution.launch.Launch(location); err != nil {
			execution.runErr = err
			h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, "", err.Error(), acc)
			return
		}
		req.ExecGate = func(gateCtx context.Context) error {
			decision, err := (assignmentWorkAuthorizer{h: h}).Authorize(gateCtx, execution.assignment)
			if err != nil {
				return err
			}
			if decision != dispatch.Allow() {
				return fmt.Errorf("%w: assignment permission changed before creation", orchestrator.ErrExecRefused)
			}
			return requestWebhookCreation(gateCtx, h.orch, location, execution.launch)
		}
	}
	bindAssignmentExitObservers(ctx, &req)
	req.OnExecStarted = func(execID string) {
		if execID == "" {
			return
		}
		if execution := ownedAssignmentExecution(ctx); execution != nil {
			execution.launch.mu.Lock()
			execution.launch.confirmed = true
			execution.launch.mu.Unlock()
			execution.once.Do(func() {
				if execution.started != nil {
					execution.started()
				}
			})
		}
		if _, err := h.db.ExecContext(context.Background(),
			`UPDATE assignments SET exec_id = ?, exec_container_id = ? WHERE id = ?`,
			execID, containerID, assignmentID); err != nil {
			h.logger.Warn("persist exec id for assignment", "error", err, "assignment_id", assignmentID)
		}
	}

	// Refuse the run if a backup currently holds the workspace's
	// advisory lock. Otherwise this execution would write agent
	// state that the in-flight dump has already passed and therefore
	// miss from the bundle.
	guardRelease, guardErr := refuseIfBackupInProgress(ctx, h.db, body.WorkspaceID)
	if guardErr != nil {
		h.logger.Warn("assignment refused — backup in progress", "assignment_id", assignmentID, "workspace_id", body.WorkspaceID)
		releaseLock()
		h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, "", guardErr.Error(), acc)
		return
	}
	defer guardRelease()

	if err := h.orch.RunAgentForAssignment(ctx, req, handler); err != nil {
		if execution := ownedAssignmentExecution(ctx); execution != nil {
			execution.runErr = err
		}

		h.logger.Error("assignment execution failed", "error", err, "assignment_id", assignmentID)
		// In-band failure: the CLI exited 0 and then reported its own turn
		// failed, so unlike a crashed exec this run usually DID produce text —
		// a refusal, or partial work before the turn cap. Hand that text to
		// finishAssignment alongside the error so result_summary is written
		// instead of NULL: the assignment (and the mission task behind it) is
		// still FAILED — status is driven by errMsg, and every consumer branches
		// on errMsg first — but the delegating agent and the mission timeline can
		// still read what the sub-agent managed to say. Matches the chat path's
		// persistInBandFailureTurn; without it the correct FAILED status would
		// silently discard the output. Owned work retains partial text for every
		// failed observed exec as well, matching protected replay analysis.
		partial := ""
		if errors.Is(err, orchestrator.ErrAgentInBandFailure) || ownedAssignmentExecution(ctx) != nil {
			partial = joinAssignmentOutput(outputParts)
		}
		releaseLock()
		h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID, partial,
			fmt.Sprintf("execution error: %v", err), acc)
		return
	}

	releaseLock()
	h.finishAssignment(ctx, assignmentID, runID, body.ChatID, body.TargetSlug, body.WorkspaceID,
		joinAssignmentOutput(outputParts), "", acc)
}

// appendAssignmentText adds one streamed text delta. When a tool call came
// since the previous text, the delta opens a new assistant text block, which
// is separated from the last one by a blank line.
func appendAssignmentText(parts []string, text string, newBlock bool) []string {
	if newBlock && len(parts) > 0 {
		if separator := textblock.Separator(parts[len(parts)-1], text); separator != "" {
			parts = append(parts, separator)
		}
	}
	return append(parts, text)
}

// joinAssignmentOutput concatenates the collected agent text into the
// assignment's result_summary, capped so a chatty agent can't bloat the row.
func joinAssignmentOutput(parts []string) string {
	const maxLen = 10000
	result := strings.Join(parts, "")
	if len(result) > maxLen {
		result = result[:maxLen] + "...(truncated)"
	}
	return result
}

// buildAssignmentRunRequest constructs the AgentRunRequest for an assignment
// (mission task or sidecar /assign) run. It funnels EXCLUSIVELY through the ONE
// request-builder (ChatInfo.ToAgentRunRequest), so the sub-agent gets the
// ASSEMBLED system prompt (skills, persona, ethos, connected integrations), its
// MCP servers, installed skills, and the crew-policy ApprovalMode that arms the
// harbormaster HITL gate.
//
// There is NO legacy raw-system_prompt fallback. A missing resolver or a
// resolve failure returns an ERROR — the assignment fails LOUDLY rather than
// silently dispatching an MCP-blind, HITL-inert, unassembled-prompt degraded
// run. (The mission/peer paths used to read raw system_prompt_legacy with no
// MCP; the earlier #810 cut kept that as a fallback and re-introduced a
// silent-degrade on resolve error — this removes it.) Production always wires
// the resolver; the error path exists so a resolver blip surfaces instead of
// quietly shipping a broken agent.
// runID is the id this handler already minted for the journal (trace_id) and
// is threaded in as a PARAMETER rather than set by the caller afterwards, so a
// future dispatch path cannot build an assignment request that reaches the
// orchestrator without one. It matters more here than on most paths: a
// sub-agent run deliberately reuses the DELEGATING chat's id (body.ChatID), so
// ChatID has never distinguished two live runs on this path.
func (h *AssignmentHandler) buildAssignmentRunRequest(
	ctx context.Context,
	body createAssignmentBody,
	target targetAgentInfo,
	containerID, agentRole, runID string,
) (orchestrator.AgentRunRequest, error) {
	if h.resolver == nil {
		return orchestrator.AgentRunRequest{}, fmt.Errorf("assignment dispatch: no agent resolver wired")
	}
	resolve := h.resolver.ResolveAgent
	// The IPC resolver labels the resolve as a delegation, so its delivery
	// audit rows carry their real purpose (security review 6, finding 5).
	if d, ok := h.resolver.(interface {
		ResolveAgentForDelegation(ctx context.Context, agentID, workspaceID string) (*chatbridge.ChatInfo, error)
	}); ok {
		resolve = d.ResolveAgentForDelegation
	}
	info, rerr := resolve(ctx, target.ID, body.WorkspaceID)
	if rerr != nil {
		return orchestrator.AgentRunRequest{}, fmt.Errorf("assignment dispatch: resolve agent %s: %w", target.ID, rerr)
	}
	if info == nil {
		return orchestrator.AgentRunRequest{}, fmt.Errorf("assignment dispatch: resolver returned no config for agent %s", target.ID)
	}
	req := info.ToAgentRunRequest(chatbridge.AgentRunOverrides{
		ChatID:          body.ChatID,
		ContainerID:     containerID,
		UserMessage:     body.Task,
		LLMModel:        info.LLMModel,
		TimeoutSecs:     info.TimeoutSecs,
		MemoryMB:        info.MemoryMB,
		CPUs:            info.CPUs,
		AuthorAgentID:   body.AuthorAgentID,
		CreatedByUserID: body.CreatedByUserID,
	})
	req.MissionID = body.MissionID
	req.RunID = runID // E0 run identity — see the doc comment above.

	// Dispatch-specific fields. AgentRole distinguishes LEAD planning from a
	// worker. Every assignment settles its sidecar, including a cold mention
	// and a delegated worker; a compatible warm sidecar is reused safely.
	// SkipConvHistory is always true for sub-agent runs.
	req.ChatID = body.ChatID
	req.ContainerID = containerID
	req.UserMessage = body.Task + orchestrator.AssignmentOutcomeInstructions
	req.AgentRole = agentRole
	req.SkipSidecar = false
	req.SkipConvHistory = true
	// Mission dispatches pass an explicit peer-context member list; prefer it
	// so a LEAD sees exactly the teammates the engine intends.
	if len(body.CrewMembers) > 0 {
		req.CrewMembers = body.CrewMembers
	}
	// Cost lever: route worker (non-lead-planning) sub-agents to a cheaper
	// model when the operator opts in via CREWSHIP_SUBAGENT_MODEL. Delegated
	// workers do bounded sub-tasks and rarely need the top tier; the lead
	// planner keeps its configured model. Unset env leaves the model
	// untouched — no silent quality downgrade.
	req.LLMModel = resolveSubAgentModel(req.LLMModel, body.LeadPlanning, os.Getenv)
	return req, nil
}

// userFacingAssignmentError maps an assignment's raw failure message to a
// concise, safe-to-display string for the two USER-facing surfaces —
// the chat "assignment_failed" broadcast and the durable mission
// comment. Several call sites in this file compose errMsg by wrapping a
// raw internal error (e.g. "execution error: %v", a container exec
// failure, a crew-runtime-config resolution error) which can carry
// container/exec internals (paths, stack fragments) that must never
// reach chat history or a persisted mission comment. Those sinks keep
// getting the sanitized string; the DB run record (assignments.
// error_message) and the run journal entry built from the same errMsg
// keep the raw text unchanged — see the two call sites in
// finishAssignment below — so operators can still see the real cause.
//
// A handful of error classes are safe (and more useful than the
// generic fallback) verbatim: they're either already curated,
// actionable messages (no internals) or a well-known, non-sensitive
// failure mode like a timeout.
//
// Curated recovery reasons (recoveryReason* prefixes below) are the
// failure messages written by the assignment recovery paths — the
// boot-time crash recovery and the stuck-RUNNING sweeper
// (fix/assignments-running-recovery). They're authored as user-facing
// copy (actionable, no internals), so collapsing them to the generic
// fallback would strictly lose information. Matched by stable prefix
// because the sweeper message carries a dynamic duration tail; the
// prefixes must stay in sync with the literals in
// failInterruptedAssignment's two call sites.
const (
	recoveryReasonInterruptedPrefix  = "interrupted by server restart"
	recoveryReasonStuckRunningPrefix = "assignment stuck in RUNNING for over"
)

func userFacingAssignmentError(raw string) string {
	if raw == "" {
		return ""
	}
	const journalHint = " Details in the run journal."
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(raw, recoveryReasonInterruptedPrefix),
		strings.HasPrefix(raw, recoveryReasonStuckRunningPrefix):
		// Curated recovery reasons pass through verbatim (see the
		// constants' doc comment above).
		return raw
	case strings.Contains(lower, "context deadline exceeded"),
		strings.Contains(lower, "run timed out"),
		strings.Contains(lower, "execution timed out"):
		// Only genuine run-timeout shapes: "context deadline exceeded"
		// is what our own context.WithTimeout produces when the exec
		// deadline expires and bubbles up through the error chain
		// ("execution error: exec agent: … context deadline exceeded"),
		// plus anchored self-authored phrases. A bare "timeout" /
		// "timed out" substring is deliberately NOT enough — it would
		// mislabel config errors ("invalid timeout_seconds
		// configuration") and network errors ("dial tcp: i/o timeout")
		// as run timeouts; those fall to the generic branch.
		return "The run timed out." + journalHint
	case strings.Contains(lower, "being backed up"):
		// refuseIfBackupInProgress's curated refusal message — already
		// actionable and carries no internals.
		return raw
	case raw == "orchestrator not available":
		return "The agent runtime is temporarily unavailable." + journalHint
	default:
		return "The run failed." + journalHint
	}
}

// finishAssignment updates the assignment and run records, then broadcasts the final event.
//
// The status UPDATE is a CAS: only a row that is not already terminal
// may transition. Exactly one terminal writer wins per assignment —
// the losing side (typically a driver goroutine finishing after the
// stuck-RUNNING sweeper or boot recovery already failed the row) gets
// false back and MUST NOT emit any completion signals; the winner
// already emitted them, and a second, contradictory set (COMPLETED
// after FAILED) would corrupt the timeline, double-fire the mission
// callback, and double-pump the freed crew slot.
//
// Returns true when this call owned the terminal transition.
//
// acc carries the CLI's session-init provenance onto the terminal run entry
// and is nil at every call site that finished the assignment without running
// an agent (early dispatch failure, the recovery sweeper). It is passed as the
// accumulator rather than as a pre-built metadata map so the projection stays
// in ONE place: which keys a run record keeps is a decision that has already
// moved once, and nine call sites each building their own map is how the chat
// bridge ended up recording provenance on COMPLETED only.

func (h *AssignmentHandler) finishAssignment(
	ctx context.Context,
	assignmentID, runID, chatID, targetSlug, workspaceID, result, errMsg string,
	acc *orchestrator.Accumulator,
) bool {
	ctx = withStepChatOrigin(ctx, h.db, h.logger, workspaceID, chatID)
	if h.stageAssignmentResult(ctx, assignmentID, runID, result, errMsg, acc) {
		return true
	}
	if workID, err := assignmentWorkID(ctx, h.db, assignmentID); err != nil || workID != "" {
		h.logger.Warn("legacy assignment finalizer refuses owned or unreadable work", "assignment_id", assignmentID, "error", err)
		return false
	}
	now := time.Now().UTC().Format(time.RFC3339)
	status := "COMPLETED"
	if errMsg != "" {
		status = "FAILED"
	}

	// Tier 1 cooperative stop: a cancel_requested_at stamp (written by issue
	// Stop, internal/api/issue_handler_workflow.go) always wins over whatever
	// the run itself reported — COMPLETED, FAILED, or anything else. There is
	// no kill primitive for a shared crew container, so a run already in
	// flight when Stop was called is not interrupted; this is what keeps its
	// eventual, unstoppable completion from being recorded (and reported to
	// OnAssignmentCompleted below) as anything other than CANCELLED.
	if h.assignmentCancelRequested(ctx, assignmentID) {
		status = "CANCELLED"
	}

	var resultVal, errVal interface{}
	if result != "" {
		resultVal = result
	}
	if errMsg != "" {
		errVal = errMsg
	}

	// §9.6 outcome contract (work package B6, #2349): the ONE place an
	// assignment's outcome is decided, alongside the status it has always
	// been decided next to. ReportedOutcome checks both existing
	// structured hand-off shapes (CHECKPOINT for session-bearing runs,
	// HANDOFF for mission tasks) — see orchestrator/outcome.go for why
	// extending both beats inventing a third block. DeriveOutcome refuses
	// to trust a self-report from a CANCELLED or FAILED run (Tier 1 stop
	// and a crashed execution both win over whatever the model said) and
	// defaults an unreported outcome on an otherwise-clean completion to
	// FAILED — "an absent outcome is a bug, not a silent success" (§9.6).
	//
	// An assignment IS an agent run — there is always somebody who was
	// asked to hand an outcome back — so it passes true for
	// hasOutcomeCapableStep and keeps the strict default. (The routine
	// side, internal/pipeline, decides that per run: an agentless routine
	// has nobody to report, so nothing to flag.)
	const assignmentHasOutcomeCapableStep = true
	outcome, defaultedReason := orchestrator.DeriveOutcome(status, orchestrator.ReportedOutcome(result), assignmentHasOutcomeCapableStep)
	// effectiveErrMsg tracks whatever ends up in errVal (the DB write
	// below) as a plain string, so every OTHER sink that reports an error
	// reason for this run — the terminal run.* journal entry, a few lines
	// down — stays in sync with the row rather than reading the original,
	// possibly-empty errMsg parameter and silently disagreeing with it.
	effectiveErrMsg := errMsg
	if defaultedReason != "" && errVal == nil {
		// Rev 3 dropped a dedicated outcome_reason column in favor of
		// reusing error_message (§9.4/§9.6) — so a COMPLETED run that
		// never reported an outcome ends up with a non-empty error_message
		// even though its technical status stays COMPLETED. That is
		// deliberate: error_message is the "stated reason" §9.6 requires,
		// and it must never overwrite a REAL failure reason, hence the
		// errVal == nil guard.
		errVal = defaultedReason
		effectiveErrMsg = defaultedReason
	}

	// CAS on "not already terminal" rather than status='RUNNING': early
	// dispatch failures can reach here while the row is still PENDING
	// (the RUNNING stamp itself failed), and those must still finish.
	res, err := h.db.ExecContext(ctx,
		`UPDATE assignments SET status=?, result_summary=?, error_message=?, finished_at=?, outcome=?
		  WHERE id=? AND status NOT IN ('COMPLETED','FAILED','CANCELLED')`,
		status, resultVal, errVal, now, outcome, assignmentID)
	if err != nil {
		// Unknown whether the transition landed — emit nothing. If it
		// didn't land, the row is still RUNNING and the stuck-RUNNING
		// sweeper will reclaim it; emitting on a failed UPDATE would
		// announce a status the DB doesn't hold.
		h.logger.Error("update assignment status", "error", err, "assignment_id", assignmentID)
		return false
	}
	if n, raErr := res.RowsAffected(); raErr != nil {
		h.logger.Error("update assignment status rows affected", "error", raErr, "assignment_id", assignmentID)
		return false
	} else if n == 0 {
		// Lost the terminal CAS — a sweeper/recovery/other driver already
		// finished this row and emitted the completion signals.
		h.logger.Warn("assignment already terminal — suppressing late completion signals",
			"assignment_id", assignmentID, "late_status", status)
		return false
	}

	// B4 session state (§10.1, #2343), now driven by the §9.6 outcome table
	// (B6, #2349): the terminal CAS just won above means THIS call owns
	// this run's fate, so it also owns the session transition off 'active'.
	// settleSessionForAssignment resolves outcome through
	// orchestrator.RouteForOutcome — NEEDS_HUMAN reaches 'awaiting_input',
	// which no combination of status alone could distinguish from a plain
	// completion before this column existed. No-op for a run with no
	// session, and a no-op if a newer run has already taken over
	// active_run_id (see that function's CAS guard).
	settleSessionForAssignment(ctx, h.db, h.hub, workspaceID, assignmentID, outcome)

	// B11 (§14.2, #2368): `run.outcome` — the last of the five signals the
	// board's "moves without refresh" accept line names. Broadcast right
	// alongside the session settle above: both are decided by this exact
	// call having won the terminal CAS, and both degrade the same way
	// (best-effort; a missed frame is stale-until-reload, not incorrect).
	broadcastRunOutcome(ctx, h.db, h.hub, workspaceID, assignmentID, status, outcome)

	// §12/§9.6 (work package B6, #2349): the ROUTING TABLE decides whether
	// this outcome reaches the inbox — not a literal `== NEEDS_HUMAN`
	// comparison here, so a future change to outcomeRoutes (orchestrator/
	// outcome.go) can't update session routing while leaving this call
	// site on a stale copy of the same decision (caught in review).
	// CreatesInboxItem is true only for NEEDS_HUMAN today (§12's hard
	// rule: "NO_CHANGE and SUCCEEDED never create an item"). Exactly one
	// item per run: createOutcomeInboxItem keys the row's id on
	// assignmentID and inserts (never upserts), so a retried call — the
	// sweeper re-finishing a row, a duplicate terminal write losing the
	// CAS above and never reaching here — cannot double it.
	if orchestrator.RouteForOutcome(outcome).CreatesInboxItem {
		h.createOutcomeInboxItem(ctx, assignmentID, workspaceID, targetSlug, result)
	}

	// Consume every delivery this run claimed (§9.3/§10.2, work package B2,
	// #2337) — "did a run consume this" is a fact about whether the run's
	// turn PROCESSED the delivery, not about whether it succeeded, so this
	// runs for every terminal status (COMPLETED, FAILED, CANCELLED) and
	// every outcome alike — B6 does not change that: a NEEDS_HUMAN or
	// FAILED outcome still means the run's turn read and acted on the
	// delivery, it just didn't finish the job. Placed right after the
	// terminal CAS is won: this is the one place an assignment's outcome is
	// decided, and a delivery left 'claimed' forever is exactly the gap
	// intent.go's F37 comment on mission_comment_mentions names as needing
	// B4's lease sweep to close — this closes the ordinary (non-crash) case
	// without waiting for it.
	if n, err := consumeDeliveriesForRun(ctx, h.db, assignmentID); err != nil {
		h.logger.Warn("consume deliveries for run", "error", err, "assignment_id", assignmentID)
	} else if n > 0 {
		h.logger.Info("deliveries consumed", "assignment_id", assignmentID, "count", n, "outcome", outcome)
	}

	// §11.3 (work package B5, #2345): a checkpoint at the end of EVERY
	// session-bearing run, regardless of terminal status — same reasoning
	// as consumeDeliveriesForRun just above (COMPLETED/FAILED/CANCELLED
	// all end the run's turn the same way). No-op for a run with no
	// session_id (a mission task, a root /assign, or a dispatch that
	// predates B1/B5).
	h.recordSessionCheckpoint(ctx, assignmentID, workspaceID, result)

	// B3 (§9.4/§17, #2339): this run's session slot (if it had one) just
	// freed — idx_assignments_one_active_per_session no longer blocks a
	// new PENDING row for it. Fold every delivery that was left 'pending'
	// while this run was live (deliverAndDispatch's releaseClaimedDelivery,
	// issue_mentions.go) into exactly ONE new dispatch, so a burst of
	// follow-up comments produces one more run, not one per comment.
	// Deliberately AFTER consumeDeliveriesForRun and unconditional on
	// status (COMPLETED/FAILED/CANCELLED all free the slot the same way).
	h.dispatchQueuedFollowUpsForSession(ctx, assignmentID, workspaceID)

	// Emit the terminal run.* journal entry — the source of truth post
	// Phase J. trace_id == runID joins it with the run.started entry.
	if runID != "" {
		entryType := terminalEntryType(status)
		severity := journal.SeverityInfo
		if status == "FAILED" {
			severity = journal.SeverityError
		}
		payload := map[string]any{"outcome": outcome}
		if effectiveErrMsg != "" {
			payload["error_message"] = effectiveErrMsg
		}
		if status == "COMPLETED" {
			payload["exit_code"] = 0
		}
		// Unconditional on status: a FAILED delegation is precisely when
		// someone asks which CLI answered and whether it dropped an MCP
		// server on the way in.
		if md := runSessionProvenance(acc); md != nil {
			payload["metadata"] = md
		}
		if _, err := h.journal.Emit(ctx, journal.Entry{
			WorkspaceID: workspaceID,
			Type:        entryType,
			Severity:    severity,
			ActorType:   journal.ActorOrchestrator,
			Summary:     fmt.Sprintf("run %s %s (assignment)", shortRunID(runID), entryType[len("run."):]),
			Payload:     payload,
			Refs:        map[string]any{"assignment_id": assignmentID},
			TraceID:     runID,
		}); err != nil {
			h.logger.Error("emit terminal run entry for assignment", "error", err, "run_id", runID)
		}
	}

	// Emit the terminal assignment.* lifecycle entry — the ONE terminal
	// signal the cross-crew activity feed shows. The run.* entry above is
	// keyed by trace_id for run-tracking consumers (metrics, trajectory)
	// and, crucially, is NOT emitted when runID=="" (early dispatch
	// failures, and the recovery sweeper which owns no run trace). Without
	// this emit a completed/failed assignment vanishes from the feed
	// entirely — the feed only ever saw created/running. Emitted
	// unconditionally (independent of runID) so recovery-failed rows land
	// here too; this is the single place assignment.completed /
	// assignment.failed are written, so failInterruptedAssignment no
	// longer emits its own.
	{
		termType := journal.EntryAssignmentDone
		termSeverity := journal.SeverityInfo
		switch status {
		case "FAILED":
			termType = journal.EntryAssignmentFail
			termSeverity = journal.SeverityWarn
		case "CANCELLED":
			termType = journal.EntryAssignmentCancel
		}
		// Routing/attribution for the feed: crew_id scopes a crew-filtered
		// feed query, agent_id is the target, actor_id is the assigner so
		// the from→to column reads assigner→target like created/running.
		// All best-effort — a lookup miss degrades a column, never blocks
		// the terminal signal.
		var crewID, assignedByID, assignedToID string
		_ = h.db.QueryRowContext(ctx,
			`SELECT COALESCE(a.crew_id,''), COALESCE(asn.assigned_by_id,''), COALESCE(asn.assigned_to_id,'')
			   FROM assignments asn
			   LEFT JOIN agents a ON a.id = asn.assigned_to_id
			  WHERE asn.id = ?`, assignmentID).Scan(&crewID, &assignedByID, &assignedToID)

		termPayload := map[string]any{"assignment_id": assignmentID, "outcome": outcome}
		if targetSlug != "" {
			termPayload["target_slug"] = targetSlug
		}
		if errMsg != "" {
			termPayload["error_message"] = errMsg
		}
		if status == "COMPLETED" {
			termPayload["exit_code"] = 0
		}
		if _, err := h.journal.Emit(ctx, journal.Entry{
			WorkspaceID: workspaceID,
			CrewID:      crewID,
			AgentID:     assignedToID,
			Type:        termType,
			Severity:    termSeverity,
			ActorType:   journal.ActorOrchestrator,
			ActorID:     assignedByID,
			Summary:     fmt.Sprintf("assignment %s %s on %s", shortRunID(assignmentID), strings.ToLower(status), targetSlug),
			Payload:     termPayload,
			Refs:        map[string]any{"assignment_id": assignmentID, "chat_id": chatID},
			TraceID:     runID,
		}); err != nil {
			h.logger.Error("emit terminal assignment entry", "error", err, "assignment_id", assignmentID)
		}
	}

	if status == "COMPLETED" {
		h.publishIssueDeliverables(ctx, assignmentID, result)
	}

	// Drain the queue: now that this assignment's slot is free,
	// promote the oldest QUEUED row for the same crew (if any)
	// before doing any further work. Done BEFORE the mission
	// callback so the next dispatch fires while the mission engine
	// is still processing this completion — improves end-to-end
	// queue latency by ~one orchestrator tick.
	//
	// We use a fresh context.Background for the pump scheduling
	// because the spawned dispatchByID goroutines outlive the
	// caller's ctx (caller is typically the HTTP request that
	// finished the agent run). The pump's own DB work uses ctx so
	// a cancelled completion doesn't leave the pump running.
	if crewID, cerr := h.crewIDForAssignment(ctx, assignmentID); cerr == nil && crewID != "" {
		if claimed, perr := h.pumpAndDispatch(ctx, crewID); perr != nil {
			h.logger.Warn("post-completion queue pump failed",
				"assignment_id", assignmentID,
				"crew_id", crewID,
				"error", perr,
			)
		} else if claimed > 0 {
			h.logger.Info("post-completion queue pump dispatched",
				"assignment_id", assignmentID,
				"crew_id", crewID,
				"dispatched", claimed,
			)
		}
	} else if cerr != nil {
		h.logger.Warn("crewIDForAssignment failed; queue not pumped",
			"assignment_id", assignmentID, "error", cerr)
	}

	// Notify MissionEngine first — must run regardless of websocket availability
	if h.missionCallback != nil {
		if err := h.missionCallback.OnAssignmentCompleted(ctx, assignmentID, status, result, errMsg); err != nil {
			h.logger.Error("mission callback failed", "error", err, "assignment_id", assignmentID)
		}
	}

	// Post completion comment for assignments linked to a mission (via group_id or chat_id).
	// This covers sub-agent assignments from sidecar /assign and lead planning assignments.
	// Unique to feat/code-quality (commit 686c6c2) — main does not post these comments.
	{
		var groupID sql.NullString
		var agentID string
		_ = h.db.QueryRowContext(ctx,
			`SELECT COALESCE(group_id, chat_id), assigned_to_id FROM assignments WHERE id = ?`,
			assignmentID).Scan(&groupID, &agentID)
		if groupID.Valid && groupID.String != "" {
			var missionExists, hasLinkedTask int
			_ = h.db.QueryRowContext(ctx, `SELECT 1 FROM missions WHERE id = ?`, groupID.String).Scan(&missionExists)
			_ = h.db.QueryRowContext(ctx, `SELECT 1 FROM mission_tasks WHERE assignment_id = ?`, assignmentID).Scan(&hasLinkedTask)

			// Only post if this is mission-linked and NOT already handled by OnAssignmentCompleted (which handles mission_tasks)
			if missionExists == 1 && hasLinkedTask == 0 {
				var agentName string
				_ = h.db.QueryRowContext(ctx, `SELECT name FROM agents WHERE id = ?`, agentID).Scan(&agentName)

				var commentBody string
				if status == "CANCELLED" {
					// cancel_requested_at wins even when the run itself
					// reported a late failure (errMsg may be non-empty here)
					// — this must be checked before errMsg != "" or a stopped
					// run announces itself as failed. Never the failure
					// framing/text, mirroring the broadcast switch below.
					commentBody = fmt.Sprintf("**%s's work was cancelled.**", agentName)
				} else if errMsg != "" {
					// Durable, user-facing surface — never the raw error (may
					// carry container/exec internals). The full errMsg already
					// landed in assignments.error_message + the run journal
					// entry above, unsanitized, for operators.
					commentBody = fmt.Sprintf("**%s encountered an issue.** %s", agentName, userFacingAssignmentError(errMsg))
				} else if outcome == orchestrator.OutcomeNeedsHuman || outcome == orchestrator.OutcomePartial || outcome == orchestrator.OutcomeFailed {
					label := "reported an incomplete result"
					if outcome == orchestrator.OutcomeNeedsHuman {
						label = "needs your input"
					}
					if outcome == orchestrator.OutcomeFailed {
						label = "encountered an issue"
					}
					summary := orchestrator.ParseHandoff(result).Summary
					if cp := orchestrator.ParseCheckpoint(result); cp.Blockers != "" {
						summary = cp.Blockers
					}
					if summary == "" {
						summary = defaultedReason
					}
					commentBody = fmt.Sprintf("**%s %s.**\n\n%s", agentName, label, summary)
				} else if result != "" {
					handoff := orchestrator.ParseHandoff(result)
					if handoff.Parsed && handoff.Summary != "" {
						commentBody = fmt.Sprintf("**%s completed their work** (confidence: %s)\n\n%s", agentName, handoff.Confidence, handoff.Summary)
						if handoff.Artifacts != "" {
							commentBody += "\n\n**Artifacts:** " + handoff.Artifacts
						}
					} else {
						summary := result
						if len(summary) > 500 {
							summary = summary[:500] + "..."
						}
						commentBody = fmt.Sprintf("**%s completed their work**\n\n%s", agentName, summary)
					}
				}
				if commentBody != "" {
					cid := generateCUID()
					written, commentErr := orchestrator.WriteAssignmentResultComment(ctx, h.db, assignmentID, workspaceID, groupID.String, agentID, cid, commentBody, now)
					if commentErr != nil {
						h.logger.Warn("assignment result comment withheld", "assignment_id", assignmentID, "error", commentErr)
					}
					if written {
						action := actionTaskCompleted
						switch {
						case status == "CANCELLED":
							action = actionTaskCancelled
						case errMsg != "" || outcome == orchestrator.OutcomeFailed || outcome == orchestrator.OutcomePartial:
							action = actionTaskFailed
						case outcome == orchestrator.OutcomeNeedsHuman:
							action = actionCommented
						}
						// Through the shared emitter, not a bare INSERT — the
						// second of the two writers §9.1 (#2332/B1) named as
						// bypassing seq allocation and the journal. groupID.String
						// is a confirmed missions.id here (missionExists == 1,
						// checked above), so this now also produces a journal
						// entry for a completion that used to be audited only.
						h.events().log(ctx, issueEvent{
							MissionID: groupID.String,
							ActorType: "agent",
							ActorID:   agentID,
							Action:    action,
							Details:   fmt.Sprintf("%s finished work", agentName),
						})
					}
				}
			}
		}
	}

	if h.hub == nil {
		return true
	}

	switch {
	case status == "CANCELLED":
		// cancel_requested_at wins over whatever the run itself reported —
		// a clean completion (no error text either way) AND a late failure
		// (errMsg may be non-empty here; see the error_message decision in
		// this function's own comment above the CAS UPDATE). Checked before
		// errMsg != "" specifically so a late failure that arrived after
		// Stop still reads as cancelled, not failed — "assignment_completed"
		// would be a lie here too (Stop was called and the row is not
		// COMPLETED), so this case must come first, not merely before
		// "default".
		broadcastChannelEvent(h.hub, "session", chatID, "assignment_cancelled",
			map[string]string{
				"id":     assignmentID,
				"target": targetSlug,
			})
	case errMsg != "":
		// Chat bubble — user-facing, same sanitization as the mission
		// comment above. The raw errMsg already reached the DB run
		// record + journal entry earlier in this function.
		broadcastChannelEvent(h.hub, "session", chatID, "assignment_failed",
			map[string]string{
				"id":     assignmentID,
				"target": targetSlug,
				"error":  userFacingAssignmentError(errMsg),
			})
	default:
		broadcastChannelEvent(h.hub, "session", chatID, "assignment_completed",
			map[string]string{
				"id":     assignmentID,
				"target": targetSlug,
				"result": result,
			})
	}

	// Broadcast to workspace channel for real-time dashboard updates
	if workspaceID != "" {
		broadcastWorkspaceEvent(h.hub, workspaceID, "assignment.updated",
			map[string]string{
				"id":     assignmentID,
				"status": status,
				"target": targetSlug,
			})
	}

	h.logger.Info("assignment finished", "assignment_id", assignmentID, "status", status)
	return true
}

// assignmentCancelRequested reports whether issue Stop
// (internal/api/issue_handler_workflow.go) has stamped cancel_requested_at
// on this assignment row — the Tier 1 cooperative signal that the runner
// (runAssignment, finishAssignment above) checks before starting further
// work and when deciding a late completion's terminal status.
//
// Best-effort, fails open (false) on a lookup error: this mirrors the
// posture of finishAssignment's other best-effort reads in this file
// (runAssignerID, crewID/assignedByID/assignedToID) — a DB hiccup here
// must not turn into a spuriously-cancelled run.
func (h *AssignmentHandler) assignmentCancelRequested(ctx context.Context, assignmentID string) bool {
	var cancelAt sql.NullString
	if err := h.db.QueryRowContext(ctx,
		`SELECT cancel_requested_at FROM assignments WHERE id = ?`, assignmentID).Scan(&cancelAt); err != nil {
		return false
	}
	return cancelAt.Valid
}

// List handles GET /api/v1/crews/{crewId}/assignments.
// Returns the crew's assignments, newest first, optionally narrowed by
// ?assigned_to= (agent id or slug) and ?status= (comma list) before paging;
// the filtered total goes out in X-Total-Count.
