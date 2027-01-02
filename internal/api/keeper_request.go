package api

// HandleRequest — keeper credential-access request handler. The agent
// asks for a credential, the gatekeeper Evaluator decides allow/deny
// based on intent, role, history. Extracted from keeper.go.

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/keeper/gatekeeper"
	"github.com/crewship-ai/crewship/internal/keeper/governance"
	"github.com/crewship-ai/crewship/internal/keeper/health"
)

type keeperRequestBody struct {
	RequestingAgentID string `json:"requesting_agent_id"`
	RequestingRunID   string `json:"requesting_run_id,omitempty"`
	RequestingCrewID  string `json:"requesting_crew_id"`
	WorkspaceID       string `json:"workspace_id"`
	CredentialID      string `json:"credential_id"`
	CredentialName    string `json:"credential_name"`
	TaskID            string `json:"task_id,omitempty"`
	Intent            string `json:"intent"`
	// ApprovalRequestID presents a human-approved escalation for consumption
	// (#2574): the id of a keeper request resolved ALLOW by a person, which —
	// if it binds — spares this request a fresh judgement. See
	// consumeKeeperApproval for the binding rules.
	ApprovalRequestID string `json:"approval_request_id,omitempty"`
}

// HandleRequest handles POST /api/v1/internal/keeper/request.
// Called by the sidecar bridge when an agent requests a non-API credential.

func (h *KeeperHandler) HandleRequest(w http.ResponseWriter, r *http.Request) {
	// Only verified calling/stored run identity may enter the audit context.
	r = r.WithContext(journal.WithoutRunID(r.Context()))
	var body keeperRequestBody
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if body.RequestingAgentID == "" || body.RequestingCrewID == "" ||
		body.WorkspaceID == "" || body.Intent == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "requesting_agent_id, requesting_crew_id, workspace_id, intent required",
		})
		return
	}
	if body.CredentialID == "" && body.CredentialName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "credential_id or credential_name required",
		})
		return
	}

	// Scrubbed HERE, before anything reads it, and the position is the whole
	// point: keeper.Request copies Intent by VALUE, and that copy is what
	// gatekeeper.EvalRequest carries into buildAccessPrompt. Scrubbing further
	// down — after `req` is built — sanitises a string nobody goes on to use,
	// so the judge still receives the raw intent, keeper_requests.intent still
	// stores it, and the keeper.request journal payload still carries it. A
	// scrub that satisfies review by existing and protects nothing.
	//
	// The intent is agent-authored, exactly like the conversation history it
	// sits beside in the prompt, and an agent that pastes a token into a chat
	// will paste one into a justification. Validation comes first so an empty
	// intent is still rejected as empty rather than as scrubbed-to-empty.
	body.Intent = scrubJudgeText(body.Intent)

	// Cross-tenant binding: a workspace-bound sidecar token is scoped to
	// one workspace, but this handler reads workspace_id from the JSON body
	// (not the query the auth middleware scopes), so the body claim must be
	// proven against the token's workspace. Without this a token captured in
	// workspace A could name workspace B's agent/credential and, on ALLOW,
	// have B's plaintext secret evaluated for injection. The downstream
	// agent/crew/credential checks only prove the body is internally
	// consistent — never that the body workspace is the caller's. Master-
	// token callers (empty binding) are unaffected. Mirrors the guard every
	// other internal endpoint runs (assignments_run.go, escalation_handler.go,
	// internal_status.go, …). assertBoundCrewWorkspaceDB additionally proves
	// the named crew belongs to that workspace, so a body-consistent but
	// foreign crew cannot slip through.
	if !assertInternalTokenWorkspace(w, r, body.WorkspaceID) {
		return
	}
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &body.RequestingCrewID) {
		return
	}

	// Admit the calling run before consuming a one-use approval or claiming a
	// dedup key. The audit transaction rechecks before persisting a request.
	if err := validateKeeperRunTx(r.Context(), h.db, body.WorkspaceID, body.RequestingAgentID, body.RequestingCrewID, body.RequestingRunID); err != nil {
		if errors.Is(err, errKeeperRunScope) {
			replyError(w, http.StatusForbidden, "keeper calling run unavailable")
		} else {
			replyInternalError(w, h.logger, "keeper run admission", err)
		}
		return
	}

	// Resolve credential_name to credential_id if only name provided
	if body.CredentialID == "" && body.CredentialName != "" {
		err := h.db.QueryRowContext(r.Context(), `
			SELECT c.id FROM credentials c
			JOIN agent_credentials ac ON ac.credential_id = c.id
			WHERE ac.agent_id = ? AND ac.env_var_name = ? AND c.workspace_id = ?
			  AND c.status = 'ACTIVE' AND c.deleted_at IS NULL
			LIMIT 1`,
			body.RequestingAgentID, body.CredentialName, body.WorkspaceID).Scan(&body.CredentialID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error": "credential not found for name: " + body.CredentialName,
			})
			return
		}
	}

	// Validate that the requesting agent exists, is not deleted, and belongs to the
	// claimed crew and workspace. Prevents cross-crew and cross-workspace spoofing.
	var agentName, crewName, agentWorkspaceID string
	var agentCrewID sql.NullString
	err := h.db.QueryRowContext(r.Context(), `
		SELECT COALESCE(a.name,''), COALESCE(c.name,''), a.workspace_id, a.crew_id
		FROM agents a
		LEFT JOIN crews c ON c.id = a.crew_id
		WHERE a.id = ? AND a.deleted_at IS NULL`, body.RequestingAgentID).Scan(
		&agentName, &crewName, &agentWorkspaceID, &agentCrewID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusUnauthorized, "requesting agent not found")
			return
		}
		h.logger.Error("keeper: lookup agent", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Workspace boundary: agent must belong to the workspace claimed in the request
	if agentWorkspaceID != body.WorkspaceID {
		replyError(w, http.StatusForbidden, "workspace boundary violation")
		return
	}
	// Crew boundary: the claimed requesting_crew_id must match the agent's
	// actual crew. #1057: a crew-LESS agent (crew_id NULL) must NOT get an
	// escape hatch — the old `agentCrewID.Valid && …` skipped the check
	// entirely when NULL, letting a crew-less agent claim ANY crew and
	// mis-attribute the ESCALATE inbox item (TargetRole MANAGER) and the
	// journal rows. A crew-less agent may only pass an empty crew claim.
	if agentCrewID.Valid {
		if agentCrewID.String != body.RequestingCrewID {
			replyError(w, http.StatusForbidden, "crew boundary violation")
			return
		}
	} else if body.RequestingCrewID != "" {
		replyError(w, http.StatusForbidden, "crew boundary violation")
		return
	}

	// Look up credential metadata (name, security_level). The JOIN on
	// agent_credentials binds the requesting agent: the credential_id-direct
	// path must require an assignment just like the credential_name path, so an
	// agent cannot name a PEER agent's credential_id in the same workspace. No
	// assignment row → treated as "credential not found" (no existence leak).
	//
	// status = 'ACTIVE' gate: an EXPIRED / ERROR / REVOKED / RATE_LIMITED
	// credential (set by the OAuth refresh worker or UpdateCredentialStatus) is
	// treated as unavailable on this not-found path, so the gatekeeper never
	// evaluates — and an operator never approves — a request for a credential
	// that can no longer be used.
	var credName string
	var secLevel int
	// The tier is the credential's own, never below its Vault folder's floor
	// (credentialEffectiveLevelSQL).
	err = h.db.QueryRowContext(r.Context(), `
		SELECT c.name, `+credentialEffectiveLevelSQL("c")+`
		FROM credentials c
		JOIN agent_credentials ac ON ac.credential_id = c.id
		WHERE c.id = ? AND ac.agent_id = ? AND c.workspace_id = ?
		  AND c.status = 'ACTIVE' AND c.deleted_at IS NULL`,
		body.CredentialID, body.RequestingAgentID, body.WorkspaceID).Scan(&credName, &secLevel)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, "credential not found")
			return
		}
		h.logger.Error("keeper: lookup credential", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Build the keeper request record
	reqID := generateCUID()
	req := keeper.Request{
		ID:                reqID,
		RequestingAgentID: body.RequestingAgentID,
		RequestingCrewID:  body.RequestingCrewID,
		CredentialID:      body.CredentialID,
		CredentialName:    credName,
		SecurityLevel:     keeper.SecurityLevel(secLevel),
		TaskID:            body.TaskID,
		Intent:            body.Intent,
		WorkspaceID:       body.WorkspaceID,
		CreatedAt:         time.Now().UTC(),
	}

	// A presented approval is consumed BEFORE the audit insert: spending it is
	// what decides this request, and the row written below must be born with
	// the outcome it will carry. The retry row is also born CONSUMED
	// (approval_consumed_at set at insert) — it carries decision ALLOW and a
	// resolved-looking provenance, and an approval-minting chain (retry → new
	// ALLOW row → presented as approval → …) is exactly what resolved_by_user_id
	// being NULL on it exists to prevent (#2574).
	var approvedVia *consumedApproval
	var approvalTx *sql.Tx
	if body.ApprovalRequestID != "" {
		var txErr error
		approvalTx, txErr = h.db.BeginTx(r.Context(), nil)
		if txErr != nil {
			replyInternalError(w, h.logger, "keeper approval transaction", txErr)
			return
		}
		defer approvalTx.Rollback() // no-op after pending request transaction commits
		if err := validateKeeperRunTx(r.Context(), approvalTx, body.WorkspaceID, body.RequestingAgentID, body.RequestingCrewID, body.RequestingRunID); err != nil {
			if errors.Is(err, errKeeperRunScope) {
				replyError(w, http.StatusForbidden, "keeper calling run unavailable")
			} else {
				replyInternalError(w, h.logger, "keeper run admission", err)
			}
			return
		}
		ap, fail := h.consumeKeeperApproval(r.Context(), approvalTx, body.ApprovalRequestID,
			body.WorkspaceID, body.RequestingAgentID, body.CredentialID,
			keeper.RequestTypeAccess, "")
		if fail != nil {
			fail.write(w)
			return
		}
		approvedVia = ap
	}

	insertSQL := `
		INSERT INTO keeper_requests (id, requesting_agent_id, requesting_run_id, requesting_crew_id, credential_id, task_id, intent, decision, created_at)
		VALUES (?, ?, NULLIF(?,''), ?, ?, NULLIF(?,?), ?, 'PENDING', ?)`
	insertArgs := []any{reqID, body.RequestingAgentID, body.RequestingRunID, body.RequestingCrewID, body.CredentialID,
		body.TaskID, "", body.Intent, req.CreatedAt.Format(time.RFC3339)}
	if approvedVia != nil {
		// Born CONSUMED: this row will carry decision ALLOW, and without the
		// marker an approval-minting chain (retry → new ALLOW row → presented
		// as an approval → …) would make single-use meaningless. resolved_by_
		// user_id stays NULL on it for the same reason — only
		// consumeKeeperApproval's provenance check reads either, and both
		// markers must agree that this row is not spendable (#2574).
		nowUTC := time.Now().UTC().Format(time.RFC3339)
		insertSQL = `
		INSERT INTO keeper_requests (id, requesting_agent_id, requesting_run_id, requesting_crew_id, credential_id, task_id, intent, decision, created_at, approval_consumed_at)
		VALUES (?, ?, NULLIF(?,''), ?, ?, NULLIF(?,?), ?, 'PENDING', ?, ?)`
		insertArgs = []any{reqID, body.RequestingAgentID, body.RequestingRunID, body.RequestingCrewID, body.CredentialID,
			body.TaskID, "", body.Intent, req.CreatedAt.Format(time.RFC3339), nowUTC}
	}

	// Persist PENDING request. #1021: this is FATAL — a keeper decision
	// (including an ALLOW that injects a credential) must never proceed with
	// no audit row. Swallowing the insert and continuing let an attacker who
	// can induce DB write pressure suppress the audit trail while still
	// obtaining the decision. Fail closed, matching the F4 recordKeeperRequest
	// path which 500s on the same failure.
	//
	// #1369: the PENDING row and its seq-1 ledger transition are written in ONE
	// transaction. keeper_requests is UPDATEd in place to its decision below, so
	// without the ledger there would be no surviving record that this request was
	// ever pending — and the projection and the history must never be able to
	// disagree about that.
	if err := insertKeeperRequestWithTransition(r.Context(), h.db, insertSQL, insertArgs,
		keeperTransition{
			RequestID:    reqID,
			WorkspaceID:  body.WorkspaceID,
			State:        keeperStatePending,
			RequestType:  string(keeper.RequestTypeAccess),
			AgentID:      body.RequestingAgentID,
			CrewID:       body.RequestingCrewID,
			CredentialID: body.CredentialID,
			Intent:       body.Intent,
			ActorType:    keeperActorAgent,
			ActorID:      body.RequestingAgentID,
		}, approvalTx); err != nil {
		if errors.Is(err, errKeeperRunScope) {
			replyError(w, http.StatusForbidden, "run scope unavailable")
			return
		}
		h.logger.Error("keeper: insert PENDING request failed; refusing to decide without an audit row", "error", err)
		replyError(w, http.StatusInternalServerError, "audit persistence failed")
		return
	}

	if body.RequestingRunID != "" {
		r = r.WithContext(journal.WithRunID(r.Context(), body.RequestingRunID))
	}

	// Emit keeper.request to the journal so a credential access ask
	// shows up in the Timeline even before the gatekeeper has decided.
	// Pairs with keeper.decision below — both share `request_id` in
	// payload so the UI can collapse a request+decision pair into a
	// single visual row when needed. The stated intent can repeat what a
	// person asked in their chat; it stays in keeper_requests.
	if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: body.WorkspaceID,
		CrewID:      body.RequestingCrewID,
		AgentID:     body.RequestingAgentID,
		Type:        journal.EntryKeeperRequest,
		Severity:    journal.SeverityNotice,
		ActorType:   journal.ActorAgent,
		ActorID:     body.RequestingAgentID,
		Summary:     fmt.Sprintf("%s requested credential %s", agentName, credName),
		Payload: map[string]any{
			"request_id":      reqID,
			"credential_id":   body.CredentialID,
			"credential_name": credName,
			"security_level":  secLevel,
			"task_id":         body.TaskID,
		},
		Refs: map[string]any{"keeper_request_id": reqID, "credential_id": body.CredentialID},
	}); jerr != nil {
		h.logger.Warn("keeper: journal emit request failed", "error", jerr, "request_id", reqID)
	}

	var gkResp keeper.GatekeeperResponse
	var read map[string]any // about the judge, see judgeRecord
	if approvedVia != nil {
		// A human already ruled on this exact ask (agent, credential, request
		// type): the approval WAS the judgement, and re-judging would
		// re-escalate every L4 read — the dead end #2574 exists to close. No
		// model call, no evidence gather, no conversation history.
		gkResp = keeper.GatekeeperResponse{
			Decision: string(keeper.DecisionAllow),
			Reason: fmt.Sprintf("human approval consumed (escalation %s): %s",
				approvedVia.RequestID, approvedVia.Reason),
			RiskScore: approvedVia.RiskScore,
		}
	} else {
		// Load the conversation of the asking run for Keeper context
		convHistory, why := h.conversationHistory(r.Context(), body.WorkspaceID, body.RequestingAgentID, body.RequestingRunID)
		from := h.escalateFrom()

		// Run gatekeeper evaluation. (body.Intent was scrubbed at the top of the
		// handler — before `req` copied it — see the note there.)
		facts, hardGate, factKeys, inPrompt := h.gatherEvidence(r.Context(), body.WorkspaceID, body.RequestingAgentID, body.CredentialID)
		evalReq := gatekeeper.EvalRequest{
			Request:            req,
			CredentialName:     credName,
			SecurityLevel:      keeper.SecurityLevel(secLevel),
			AgentName:          agentName,
			CrewName:           crewName,
			ConvHistory:        convHistory,
			NeedsConversation:  true,
			Evidence:           facts,
			HardGate:           hardGate,
			EvidenceFacts:      factKeys,
			EvidenceInPrompt:   inPrompt,
			PromptBudgetTokens: h.promptBudget(),
			EscalateFrom:       from,
		}

		judgeStart := time.Now()
		if h.gatekeeper != nil {
			var evalErr error
			gkResp, evalErr = h.gatekeeper.Evaluate(r.Context(), evalReq)
			if evalErr != nil {
				h.logger.Error("keeper: gatekeeper evaluate failed", "error", evalErr)
				gkResp = keeper.GatekeeperResponse{
					Decision:  string(keeper.DecisionDeny),
					Reason:    "Keeper evaluation failed — deny by default",
					RiskScore: 10,
				}
			}
			// PR-P6: nothing watched Keeper's own verdicts, so #1624 denied every
			// credential request for several milestones unnoticed. Recorded only
			// when a judge actually ran — an instance with no gatekeeper wired
			// denies by configuration, not by malfunction, and counting that would
			// alarm on every unconfigured install. Fire-and-forget by contract;
			// see health.Record.
			health.Record(r.Context(), h.db, h.logger, health.Verdict{
				WorkspaceID: body.WorkspaceID,
				Decision:    gkResp.Decision,
				JudgeFailed: gkResp.InfraFailure || evalErr != nil,
				Latency:     time.Since(judgeStart),
			})
		} else {
			gkResp = keeper.GatekeeperResponse{
				Decision:  string(keeper.DecisionDeny),
				Reason:    "Keeper not configured",
				RiskScore: 10,
			}
		}
		read = judgeRecord(gkResp, why, from)
	}

	// A judge may finish after its calling run. Persist a system denial through
	// the normal decision ledger before returning, without issuing a lease.
	runUnavailable := false
	if err := validateKeeperRunTx(r.Context(), h.db, body.WorkspaceID, body.RequestingAgentID, body.RequestingCrewID, body.RequestingRunID); err != nil {
		if !errors.Is(err, errKeeperRunScope) {
			replyInternalError(w, h.logger, "keeper post-judge run admission", err)
			return
		}
		runUnavailable = true
		gkResp.Decision = string(keeper.DecisionDeny)
		gkResp.Reason = "keeper calling run ended or unavailable"
	}

	// Clamp risk score to valid range [1, 10] regardless of evaluator output
	if gkResp.RiskScore < 1 {
		gkResp.RiskScore = 1
	}
	if gkResp.RiskScore > 10 {
		gkResp.RiskScore = 10
	}

	now := time.Now().UTC().Format(time.RFC3339)
	// #1369: the in-place UPDATE to the decision now rides a transaction that also
	// appends the transition to the append-only ledger, so the PENDING→decided
	// step is recorded rather than overwritten. Persistence failure is fatal
	// before an ALLOW or lease can escape; no command side effect exists yet.
	// The ledger says WHO. An approval-consumed ALLOW is a human decision
	// exercised by the agent's retry — recording the keeper as its author
	// would tell the audit trail the model granted what a person did.
	decidedActorType, decidedActorID := keeperActorKeeper, "keeper"
	if approvedVia != nil {
		decidedActorType, decidedActorID = keeperActorUser, approvedVia.ApproverID
	}
	if runUnavailable {
		decidedActorType, decidedActorID = keeperActorSystem, "keeper-run-admission"
	}

	// Resolve configuration before acquiring the admission write transaction.
	gov := governance.Resolve(r.Context(), h.db, h.logger, body.WorkspaceID)
	leaseInput := leaseIssueInput{WorkspaceID: body.WorkspaceID, CrewID: body.RequestingCrewID, AgentID: body.RequestingAgentID, AgentName: agentName, CredentialID: body.CredentialID, CredentialName: credName, SecurityLevel: secLevel, Source: leaseSourceKeeperAllow, RequestID: reqID, TTLSeconds: gov.AutoLeaseSeconds}
	judgeProfile := nullIfEmpty(h.judgeProfileStamp())
	var committedLease keeperLeaseEffect
	persistDecision := func() error {
		statement := `UPDATE keeper_requests SET decision=?, reason=?, risk_score=?, decided_at=?, ollama_prompt=?, ollama_raw_response=?, judge_profile=? WHERE id=?`
		args := []any{gkResp.Decision, gkResp.Reason, gkResp.RiskScore, now, nullIfEmpty(gkResp.Prompt), nullIfEmpty(gkResp.RawLLMResponse), judgeProfile, reqID}
		tr := keeperTransition{RequestID: reqID, WorkspaceID: body.WorkspaceID, State: gkResp.Decision, RequestType: string(keeper.RequestTypeAccess), AgentID: body.RequestingAgentID, CrewID: body.RequestingCrewID, CredentialID: body.CredentialID, Intent: body.Intent, Reason: gkResp.Reason, RiskScore: &gkResp.RiskScore, ActorType: decidedActorType, ActorID: decidedActorID}
		if gkResp.Decision != string(keeper.DecisionAllow) {
			return updateKeeperDecisionWithTransition(r.Context(), h.db, statement, args, tr)
		}
		var effect keeperLeaseEffect
		err := withKeeperRunAdmission(r.Context(), h.db, tr, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(r.Context(), statement, args...); err != nil {
				return err
			}
			if err := appendKeeperTransitionTx(r.Context(), tx, tr); err != nil {
				return err
			}
			var err error
			effect, err = issueKeeperLeaseTx(r.Context(), tx, leaseInput)
			return err
		})
		if err == nil {
			committedLease = effect
		}
		return err
	}
	persistErr := persistDecision()
	if errors.Is(persistErr, errKeeperRunScope) {
		// The ALLOW/lease transaction rolled back. Record the refusal in its
		// own transaction; never publish a rolled-back lease notification.
		runUnavailable = true
		gkResp.Decision = string(keeper.DecisionDeny)
		gkResp.Reason = "keeper calling run ended or unavailable"
		decidedActorType, decidedActorID = keeperActorSystem, "keeper-run-admission"
		persistErr = persistDecision()
	}
	if persistErr != nil {
		h.logger.Error("keeper: update request decision", "error", persistErr)
		replyError(w, http.StatusInternalServerError, "audit persistence failed")
		return
	}
	committedLease.emit(r.Context(), h.journal, h.logger)

	// Emit keeper.decision so the Timeline shows the verdict alongside
	// the request. Severity escalates to warn for DENY because a denied
	// credential ask is the kind of event an operator wants to see
	// without scrolling — it often means an agent went off the rails.
	decisionSeverity := journal.SeverityNotice
	if gkResp.Decision == string(keeper.DecisionDeny) {
		decisionSeverity = journal.SeverityWarn
	}
	if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: body.WorkspaceID,
		CrewID:      body.RequestingCrewID,
		AgentID:     body.RequestingAgentID,
		Type:        journal.EntryKeeperDecision,
		Severity:    decisionSeverity,
		ActorType:   journal.ActorType(decidedActorType),
		ActorID:     decidedActorID,
		Summary: fmt.Sprintf("keeper %s credential %s for %s (risk %d)",
			gkResp.Decision, credName, agentName, gkResp.RiskScore),
		Payload: func() map[string]any {
			p := map[string]any{
				"request_id":      reqID,
				"credential_id":   body.CredentialID,
				"credential_name": credName,
				"decision":        gkResp.Decision,
				"risk_score":      gkResp.RiskScore,
				"security_level":  secLevel,
				// The reason stays in keeper_requests: it can repeat the
				// intent, and every member reads the journal.
			}
			if approvedVia != nil {
				// The chain matters more than the verdict alone: this ALLOW
				// exists because escalation <id> was approved by a person and
				// the approval was spent here (#2574).
				p["approval_request_id"] = approvedVia.RequestID
				p["approved_by_user_id"] = approvedVia.ApproverID
			}
			for field, value := range read {
				p[field] = value
			}
			return p
		}(),
		Refs: map[string]any{"keeper_request_id": reqID, "credential_id": body.CredentialID},
	}); jerr != nil {
		h.logger.Warn("keeper: journal emit decision failed", "error", jerr, "request_id", reqID)
	}

	// PR-Z Z.4: ESCALATE decisions land in the inbox as blocking items so
	// operators see them in the bell badge / unified feed. Prior to Z.4
	// ESCALATE only emitted to the journal — operators had no actionable
	// surface, escalations died silently. F4 endpoints in PR-C reuse the
	// same inbox.Insert plumbing for skill-review / behavior / memory-
	// health / negative-learning escalations.
	//
	// inbox.Insert is intentionally fire-and-forget (see writer.go doc:
	// "Best-effort: a SQL failure is logged and swallowed so the caller's
	// path stays intact. The inbox is a projection; the source table
	// remains the source of truth"). The escalation itself is already
	// persisted to keeper_requests (line 211 above) and journal (line 226)
	// — if the inbox projection write fails the operator misses the bell
	// badge but the data exists and can be re-projected by a backfill.
	// Failing the keeper /request response on a projection error would
	// flip the agent's credential request semantics from "ESCALATE
	// pending operator" to "transient transport error → retry" which is
	// the wrong recovery for the same outcome.
	// Workspace watchdog governance (#1001 M0): a configured security
	// contact highlights the snitch for a named admin (TargetUserID) while
	// KEEPING the MANAGER fanout, so the escalation stays visible to every
	// manager as a fallback (the inbox visibility filter ORs the two). The
	// high-risk DENY notify is opt-in and gated on the workspace watchdog
	// being enabled — Resolve returns disabled for an unconfigured workspace
	// (default OFF), matching the behavior hook so the two paths agree on
	// what "enabled" means. (gov is resolved once above, where the lease TTL
	// is also read off the same row.)

	// inbox.Insert returns its SQL error; only broadcast on a real write so
	// a failed projection doesn't flash a phantom bell update with nothing
	// behind it.
	inboxWritten := false
	if gkResp.Decision == string(keeper.DecisionEscalate) {
		if err := inbox.Insert(r.Context(), h.db, h.logger, inbox.Item{
			WorkspaceID:  body.WorkspaceID,
			Kind:         inbox.KindEscalation,
			SourceID:     reqID,
			TargetUserID: gov.SecurityContactUserID,
			// ADMIN, not MANAGER. Inbox visibility is HIERARCHICAL and the resolve
			// route is roleManage, so addressing this to MANAGER — as it did — showed
			// every MANAGER and above "ACCESS REQUEST, decide this" about a
			// production credential they could not decide. Exposure without
			// authority: the reader learns the credential exists, who asked, with
			// what justification and at what risk, and has no part in the ruling.
			// Pinned against the route's tier by TestInboxTargetRoleMatchesDecider,
			// which is why this is a literal and not a shared constant — that test
			// reads the source.
			TargetRole: "ADMIN",
			Title:      fmt.Sprintf("Keeper escalation: %s requested %s (risk %d)", agentName, credName, gkResp.RiskScore),
			BodyMD:     gkResp.Reason,
			SenderType: "system",
			SenderID:   "keeper",
			SenderName: "Keeper",
			Priority:   "high",
			Blocking:   true,
			Payload: map[string]interface{}{
				"request_id":      reqID,
				"request_type":    "access",
				"agent_id":        body.RequestingAgentID,
				"agent_name":      agentName,
				"credential_id":   body.CredentialID,
				"credential_name": credName,
				"security_level":  secLevel,
				"intent":          body.Intent,
				"reason":          gkResp.Reason,
				"risk_score":      gkResp.RiskScore,
			},
		}); err == nil {
			inboxWritten = true
		}
	}

	// High-risk DENY notify (#1001 M0): opt-in per workspace. A DENY is
	// already enforced — the item is informational (non-blocking), it
	// exists so the admin *hears about* an agent probing past its fence
	// instead of discovering it in the log next week.
	if gov.Enabled &&
		gkResp.Decision == string(keeper.DecisionDeny) && gkResp.RiskScore >= gov.DenyNotifyMinRisk {
		if err := inbox.Insert(r.Context(), h.db, h.logger, inbox.Item{
			WorkspaceID:  body.WorkspaceID,
			Kind:         inbox.KindEscalation,
			SourceID:     reqID,
			TargetUserID: gov.SecurityContactUserID,
			// ADMIN, not MANAGER. Inbox visibility is HIERARCHICAL and the resolve
			// route is roleManage, so addressing this to MANAGER — as it did — showed
			// every MANAGER and above "ACCESS REQUEST, decide this" about a
			// production credential they could not decide. Exposure without
			// authority: the reader learns the credential exists, who asked, with
			// what justification and at what risk, and has no part in the ruling.
			// Pinned against the route's tier by TestInboxTargetRoleMatchesDecider,
			// which is why this is a literal and not a shared constant — that test
			// reads the source.
			TargetRole: "ADMIN",
			Title:      fmt.Sprintf("Keeper high-risk DENY: %s requested %s (risk %d)", agentName, credName, gkResp.RiskScore),
			BodyMD:     gkResp.Reason,
			SenderType: "system",
			SenderID:   "keeper",
			SenderName: "Keeper",
			Priority:   "high",
			Blocking:   false,
			Payload: map[string]interface{}{
				"request_id":      reqID,
				"request_type":    "access",
				"agent_id":        body.RequestingAgentID,
				"agent_name":      agentName,
				"credential_id":   body.CredentialID,
				"credential_name": credName,
				"security_level":  secLevel,
				"intent":          body.Intent,
				"reason":          gkResp.Reason,
				"risk_score":      gkResp.RiskScore,
			},
		}); err == nil {
			inboxWritten = true
		}
	}

	// Realtime push (#1001 M0): Keeper was the only inbox producer that
	// didn't broadcast inbox.updated — findings appeared only on manual
	// refresh. Push the workspace invalidation so the bell badge updates
	// live; a configured contact is surfaced via the item's TargetUserID.
	if inboxWritten && h.broadcaster != nil {
		h.broadcaster.BroadcastInboxUpdated(body.WorkspaceID, "keeper")
	}

	h.logger.Info("keeper: decision",
		"request_id", reqID,
		"agent", agentName,
		"credential", credName,
		"level", secLevel,
		"decision", gkResp.Decision,
		"risk", gkResp.RiskScore)

	if h.broadcaster != nil {
		h.broadcaster.BroadcastKeeperEvent(body.WorkspaceID, map[string]any{
			"request_id":      reqID,
			"request_type":    "access",
			"agent_name":      agentName,
			"credential_name": credName,
			"decision":        gkResp.Decision,
			"risk_score":      gkResp.RiskScore,
			"decided_at":      now,
		})
	}

	if runUnavailable {
		replyError(w, http.StatusForbidden, "keeper calling run unavailable")
		return
	}

	result := keeper.RequestResult{
		RequestID: reqID,
		Decision:  keeper.Decision(gkResp.Decision),
		Reason:    gkResp.Reason,
		RiskScore: gkResp.RiskScore,
	}
	if approvedVia != nil {
		result.Reason = keeperApprovalReason(approvedVia, body.RequestingRunID)
	}
	writeJSON(w, http.StatusOK, result)
}

// keeperExecuteBody is the body forwarded by the sidecar for /keeper/execute requests.
// container_id and requesting_agent_id are always set by the sidecar (from IPC config),
// never taken from the agent's original request body.
