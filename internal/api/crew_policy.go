package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/policy"
)

// CrewPolicyHandler exposes PR-B F2 per-crew autonomy + behavior_mode
// state over HTTP. CRUD is intentionally minimal — operators set the
// policy once per crew (with rare flips), so the wire surface is GET
// current state + PUT new state + workspace-scoped list. Patches
// land via the same PUT to keep the audit trail (set_by_user_id +
// set_at + reason) atomic with the value change.
// journalPolicyChanged is written to the journal by every successful policy
// PUT. Declared here rather than in internal/journal because that file
// belongs to another slice — the string is the stable wire identifier and
// moving the constant later changes nothing. A typed const (matching the
// shape internal/api/pages_data.go and pages_transfer_owner.go already use)
// rather than a bare literal on the Type field, so
// internal/journalgen.ScanTree can find it: a bare string constant
// assignable to journal.EntryType carries no textual marker at all, and
// scanning for every "Type: <string>" field in the codebase to find the rare
// real one would flag dozens of unrelated fields (WebSocket message kinds,
// credential kinds) for every real hit.
const journalPolicyChanged journal.EntryType = "policy.changed"

type CrewPolicyHandler struct {
	db       *sql.DB
	logger   *slog.Logger
	resolver *policy.Resolver
	journal  journal.Emitter
}

// NewCrewPolicyHandler builds a handler bound to the shared policy
// resolver — invalidating the resolver after a PUT means the next
// Resolve in any subsystem (memory write gate, skill creation HITL,
// etc.) sees the new state without waiting for the 10s TTL.
func NewCrewPolicyHandler(db *sql.DB, resolver *policy.Resolver, logger *slog.Logger) *CrewPolicyHandler {
	return &CrewPolicyHandler{
		db:       db,
		logger:   logger,
		resolver: resolver,
		journal:  noopEmitter{},
	}
}

// SetJournal wires the journal emitter so policy.changed events
// land in the workspace audit feed alongside other crew mutations.
func (h *CrewPolicyHandler) SetJournal(j journal.Emitter) {
	if j == nil {
		h.journal = noopEmitter{}
		return
	}
	h.journal = j
}

// crewPolicyResponse is the wire shape returned by GET and the
// success envelope of PUT.
type crewPolicyResponse struct {
	WholeRunApproval bool   `json:"whole_run_approval"`
	CrewID           string `json:"crew_id"`
	AutonomyLevel    string `json:"autonomy_level"`
	BehaviorMode     string `json:"behavior_mode"`
	SetByUserID      string `json:"set_by_user_id,omitempty"`
	SetAt            string `json:"set_at,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

// crewPolicyUpdateBody is the wire shape accepted by PUT. Reason is
// optional for guided/trusted transitions but mandatory for any
// move to autonomy_level=full (enforced at validation, not
// signature).
type crewPolicyUpdateBody struct {
	WholeRunApproval *bool `json:"whole_run_approval"`
	// A value left out keeps the stored one, so that a client changing one of
	// the two does not write back what another admin has set meanwhile.
	AutonomyLevel *string `json:"autonomy_level"`
	BehaviorMode  *string `json:"behavior_mode"`
	Reason        string  `json:"reason"`
}

// Get returns the current policy for a crew, including its live whole-run opt-in.
func (h *CrewPolicyHandler) Get(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("crewId")
	if crewID == "" {
		replyError(w, http.StatusBadRequest, "crew id required")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())
	found, err := h.crewBelongsToWorkspace(r.Context(), crewID, workspaceID)
	if err != nil {
		h.logger.Error("policy.Get: crew lookup", "crew_id", crewID, "error", err)
		replyError(w, http.StatusInternalServerError, "lookup crew")
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "crew not found")
		return
	}
	p, err := h.resolver.Resolve(r.Context(), crewID)
	if err != nil {
		h.logger.Error("policy.Get: resolve", "crew_id", crewID, "error", err)
		replyError(w, http.StatusInternalServerError, "resolve policy")
		return
	}
	resp := marshalPolicy(p)
	if err := h.db.QueryRowContext(r.Context(), `SELECT whole_run_approval FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, crewID, workspaceID).Scan(&resp.WholeRunApproval); err != nil {
		replyError(w, http.StatusInternalServerError, "resolve whole-run approval policy")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// Put updates the policy for a crew. Validation is the same closed-
// set check the resolver does on load, plus the forbidden
// (full × block) combination, plus the "reason required for full"
// rule documented in PRD §6 F2. On success, invalidates the
// resolver cache so the next Resolve sees the new state immediately.
func (h *CrewPolicyHandler) Put(w http.ResponseWriter, r *http.Request) {
	// Setting the crew autonomy/governance policy (e.g. flipping to full
	// autonomy) is a control-plane mutation — MANAGER+. Was membership-only, so
	// a VIEWER could change a crew's autonomy level.
	if !requireRole(w, r, "update") {
		return
	}
	crewID := r.PathValue("crewId")
	if crewID == "" {
		replyError(w, http.StatusBadRequest, "crew id required")
		return
	}
	workspaceID := WorkspaceIDFromContext(r.Context())

	var body crewPolicyUpdateBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if body.AutonomyLevel == nil && body.BehaviorMode == nil {
		replyError(w, http.StatusBadRequest, "autonomy_level or behavior_mode is required")
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)

	// The stored values are read in the transaction that writes, so the rules
	// below judge exactly the pair that ends up in the row: a change to full
	// and a change to block racing each other cannot both pass.
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		h.logger.Error("policy.Put: begin", "crew_id", crewID, "error", err)
		replyError(w, http.StatusInternalServerError, "update policy")
		return
	}
	defer tx.Rollback()
	var level, mode string
	err = tx.QueryRowContext(r.Context(),
		`SELECT autonomy_level, behavior_mode FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		crewID, workspaceID).Scan(&level, &mode)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "crew not found")
		return
	}
	if err != nil {
		h.logger.Error("policy.Put: read", "crew_id", crewID, "error", err)
		replyError(w, http.StatusInternalServerError, "update policy")
		return
	}
	if body.AutonomyLevel != nil {
		level = strings.TrimSpace(*body.AutonomyLevel)
	}
	if body.BehaviorMode != nil {
		mode = strings.TrimSpace(*body.BehaviorMode)
	}

	newPolicy := policy.Policy{
		CrewID:        crewID,
		AutonomyLevel: policy.AutonomyLevel(level),
		BehaviorMode:  policy.BehaviorMode(mode),
	}
	if err := newPolicy.Validate(); err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	// PRD §6 F2 documents: --reason required for full. Strict
	// transitions also feel important enough to require a reason
	// (operator likely flipping back to prod-safe defaults — record
	// why) but not enforced here so the API stays minimal. It holds for a
	// crew that stays on full too, as it does when both values are sent.
	if newPolicy.AutonomyLevel == policy.AutonomyFull && body.Reason == "" {
		replyError(w, http.StatusBadRequest, "reason is required when setting autonomy_level=full")
		return
	}

	var userID string
	if u := UserFromContext(r.Context()); u != nil {
		userID = u.ID
	}
	now := time.Now().UTC().Format(time.RFC3339)

	// Scope the UPDATE itself to workspace + deleted_at IS NULL so a
	// row deleted (or never owned by this workspace) between a prior
	// check and the write cannot slip through. RETURNING binds the opt-in
	// response and audit value to this exact update, including omitted fields.
	var wholeRunApproval bool
	err = tx.QueryRowContext(r.Context(),
		`UPDATE crews
		    SET autonomy_level = ?,
		        behavior_mode = ?,
		        autonomy_set_by_user_id = ?,
		        autonomy_set_at = ?,
		        autonomy_reason = ?,
		        whole_run_approval = COALESCE(?, whole_run_approval)
		  WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL RETURNING whole_run_approval`,
		level, mode,
		nullIfEmpty(userID), now, nullIfEmpty(body.Reason), body.WholeRunApproval,
		crewID, workspaceID,
	).Scan(&wholeRunApproval)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "crew not found")
		return
	}
	if err != nil {
		h.logger.Error("policy.Put: update", "crew_id", crewID, "error", err)
		replyError(w, http.StatusInternalServerError, "update policy")
		return
	}
	if err := tx.Commit(); err != nil {
		h.logger.Error("policy.Put: commit", "crew_id", crewID, "error", err)
		replyError(w, http.StatusInternalServerError, "update policy")
		return
	}

	// Drop the cache so the next Resolve fetches fresh state —
	// without this, subsystems consulting the resolver would see
	// stale values for up to 10 seconds after a PATCH.
	h.resolver.Invalidate(crewID)

	if _, jerr := h.journal.Emit(r.Context(), journal.Entry{
		WorkspaceID: workspaceID,
		CrewID:      crewID,
		Type:        journalPolicyChanged,
		Severity:    journal.SeverityNotice,
		ActorType:   journal.ActorUser,
		ActorID:     userID,
		Summary:     "crew policy updated: " + level + "/" + mode,
		Payload: map[string]any{
			"whole_run_approval": wholeRunApproval,
			"crew_id":            crewID,
			"autonomy_level":     level,
			"behavior_mode":      mode,
			"reason":             body.Reason,
		},
		Refs: map[string]any{"crew_id": crewID},
	}); jerr != nil {
		h.logger.Warn("policy.Put: journal emit failed", "error", jerr, "crew_id", crewID)
	}

	resp := crewPolicyResponse{
		WholeRunApproval: wholeRunApproval,
		CrewID:           crewID,
		AutonomyLevel:    level,
		BehaviorMode:     mode,
		SetByUserID:      userID,
		SetAt:            now,
		Reason:           body.Reason,
	}
	writeJSON(w, http.StatusOK, resp)
}

// List returns the policy for every crew in the workspace. Used by
// `crewship policy list` to render the overview table.
func (h *CrewPolicyHandler) List(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	rows, err := h.db.QueryContext(r.Context(), `
		SELECT id, autonomy_level, behavior_mode, whole_run_approval,
		       autonomy_set_by_user_id, autonomy_set_at, autonomy_reason
		FROM crews
		WHERE workspace_id = ? AND deleted_at IS NULL
		ORDER BY name COLLATE NOCASE`,
		workspaceID,
	)
	if err != nil {
		h.logger.Error("policy.List: query", "workspace_id", workspaceID, "error", err)
		replyError(w, http.StatusInternalServerError, "list policies")
		return
	}
	defer rows.Close()

	out := []crewPolicyResponse{}
	for rows.Next() {
		var (
			wholeRunApproval     bool
			id, lvl, mode        string
			setBy, setAt, reason sql.NullString
		)
		if err := rows.Scan(&id, &lvl, &mode, &wholeRunApproval, &setBy, &setAt, &reason); err != nil {
			h.logger.Error("policy.List: scan", "error", err)
			replyError(w, http.StatusInternalServerError, "list policies")
			return
		}
		out = append(out, crewPolicyResponse{
			WholeRunApproval: wholeRunApproval,
			CrewID:           id,
			AutonomyLevel:    lvl,
			BehaviorMode:     mode,
			SetByUserID:      setBy.String,
			SetAt:            setAt.String,
			Reason:           reason.String,
		})
	}
	if err := rows.Err(); err != nil {
		h.logger.Error("policy.List: rows.Err", "error", err)
		replyError(w, http.StatusInternalServerError, "list policies")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// crewBelongsToWorkspace returns (true, nil) when the crew exists and
// belongs to workspaceID, (false, nil) for sql.ErrNoRows, and (_, err)
// on any other DB failure. Callers must distinguish the two — folding
// a DB outage into "not found" hides real incidents behind a 404.
func (h *CrewPolicyHandler) crewBelongsToWorkspace(ctx context.Context, crewID, workspaceID string) (bool, error) {
	var got string
	err := h.db.QueryRowContext(ctx,
		`SELECT id FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		crewID, workspaceID).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func marshalPolicy(p policy.Policy) crewPolicyResponse {
	resp := crewPolicyResponse{
		CrewID:        p.CrewID,
		AutonomyLevel: string(p.AutonomyLevel),
		BehaviorMode:  string(p.BehaviorMode),
		SetByUserID:   p.SetByUserID,
		Reason:        p.Reason,
	}
	if !p.SetAt.IsZero() {
		resp.SetAt = p.SetAt.Format(time.RFC3339)
	}
	return resp
}
