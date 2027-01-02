package api

// RBAC plumbing — effective-role lookups that consider per-crew
// overrides, scope-based gates for CLI tokens, and the canEdit*
// helpers per-resource handlers call before mutating.
//
// Why a dedicated file: the pre-Patch-M canRole / RoleFromContext
// pair lived next to other helpers because there was nothing else
// to say. v99 introduces three new dimensions (per-crew role,
// per-agent owner, token scopes) and a uniform place to look for
// "does this caller pass the gate?" makes the patchwork of inline
// checks across ~40 handlers easier to evolve.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// CrewRoleFromDB returns the workspace_role of the user for the
// workspace owning the crew, and the per-crew role override if
// any. Empty strings when the user isn't a member of the crew or
// the crew doesn't exist. A NULL crew_members.role column (the
// post-v99 default for legacy rows + the workspace-only mode for
// new memberships) returns "" so effectiveRole falls back to the
// workspace role.
//
// Returns the effective role (max of workspace + crew) directly
// so handlers don't have to repeat the rank comparison. Pre-
// existing code paths that only know workspace role can keep
// using RoleFromContext — RBAC is opt-in per-handler.
func CrewRoleFromDB(ctx context.Context, db *sql.DB, userID, crewID string) (string, error) {
	if db == nil {
		return "", nil
	}
	return crewRoleIn(ctx, db, userID, crewID)
}

// crewRoleIn is CrewRoleFromDB on any querier, so a writer transaction can
// read the role as of its own snapshot.
func crewRoleIn(ctx context.Context, db rowQuerier, userID, crewID string) (string, error) {
	if userID == "" || crewID == "" {
		return "", nil
	}
	var workspaceRole string
	var crewRole sql.NullString
	err := db.QueryRowContext(ctx, `
		SELECT wm.role, cm.role
		FROM crews c
		JOIN workspace_members wm
		  ON wm.workspace_id = c.workspace_id AND wm.user_id = ?
		LEFT JOIN crew_members cm
		  ON cm.crew_id = c.id AND cm.user_id = ?
		WHERE c.id = ? AND c.deleted_at IS NULL
	`, userID, userID, crewID).Scan(&workspaceRole, &crewRole)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil // not a member; gate downstream returns false
		}
		return "", err
	}
	override := ""
	if crewRole.Valid {
		override = crewRole.String
	}
	return effectiveRole(workspaceRole, override), nil
}

// (canRoleForCrew helper deferred — was drafted as a wrapper around
// CrewRoleFromDB + canRole but no in-tree handler calls it yet, so
// landing it now would trip `unused` linter. canEditAgent already
// uses CrewRoleFromDB directly; the next per-crew handler that
// needs the same pattern will introduce the helper for real.)

// TokenScopesFromContext returns the scope list attached to the
// caller's CLI token, if any. Empty slice means "no scope
// restriction" — the token carries the full user role and any
// canRole(...) check is sufficient. A non-empty slice means the
// caller's token was issued with a specific scope set; canScope
// MUST be satisfied IN ADDITION TO canRole.
//
// Context key is set by AuthMiddleware after successful CLI token
// validation. JWT-authed callers never have scopes set; their
// session represents the full user role.
func TokenScopesFromContext(ctx context.Context) []string {
	v, _ := ctx.Value(ctxTokenScopes).(stringSet)
	if v == nil {
		return nil
	}
	out := make([]string, 0, len(v))
	for s := range v {
		out = append(out, s)
	}
	return out
}

// canScope reports whether the caller's CLI token (if any) carries
// permission for the given scope. Returns true when:
//
//   - The caller authenticated via JWT (no scope restriction in
//     play; full role applies).
//   - The caller's CLI token has no scope list (pre-Patch-M2
//     tokens, unrestricted).
//   - The caller's CLI token scope list contains the requested
//     scope, OR the wildcard "*", OR a parent scope that subsumes
//     the requested one (e.g. token holds "agents:*" and the
//     handler asked for "agents:write").
//
// Scopes use the shape "<resource>:<action>" with a flat
// resource namespace. Wildcards are recognised at the action level
// ("agents:*") and at the top ("*"). No nested resource wildcards
// — "agents:*" matches "agents:write" but not "agents.foo:write"
// (we don't have nested resources, but the rule is explicit so a
// future change is a deliberate decision).
func canScope(ctx context.Context, requested string) bool {
	scopes := ctx.Value(ctxTokenScopes)
	if scopes == nil {
		return true // JWT-authed or pre-v100 token — no restriction
	}
	set, ok := scopes.(stringSet)
	if !ok || len(set) == 0 {
		// Empty stringSet means "explicitly no scopes" which we
		// treat as "no permission" — distinct from "key not set
		// at all" above. Refuses by default for safety.
		return false
	}
	if _, hasWildcard := set["*"]; hasWildcard {
		return true
	}
	if _, exact := set[requested]; exact {
		return true
	}
	// Resource-level wildcard: "agents:*" matches "agents:write".
	if colon := strings.IndexByte(requested, ':'); colon > 0 {
		resourceWildcard := requested[:colon] + ":*"
		if _, ok := set[resourceWildcard]; ok {
			return true
		}
	}
	return false
}

// canEditAgent gates write operations on a specific agent. The
// pre-Patch-M3 rule was just canRole(role, "create") which let any
// workspace MANAGER edit any agent — fine when the workspace had
// one human but accident-prone the moment two MANAGERs share a
// fleet. The post-v99 rule:
//
//   - OWNER / ADMIN: edit everything (unchanged).
//   - MANAGER: edit agents they created OR agents where they have
//     ADMIN/OWNER role on the crew (per-crew elevation).
//   - MEMBER / VIEWER: refused outright.
//
// callerUserID is the authenticated user. agentID is the target.
// The function loads the agent once to read its workspace_id and
// created_by_user_id; callers that already have those values can
// inline the logic instead.
func canEditAgent(ctx context.Context, db *sql.DB, callerUserID, callerRole, agentID string) (bool, error) {
	return canEditAgentIn(ctx, db, callerUserID, callerRole, agentID)
}

// canEditAgentIn is canEditAgent on any querier (a writer transaction).
func canEditAgentIn(ctx context.Context, db rowQuerier, callerUserID, callerRole, agentID string) (bool, error) {
	if callerRole == "OWNER" || callerRole == "ADMIN" {
		return true, nil
	}
	if !canRole(callerRole, "create") {
		return false, nil // MEMBER / VIEWER never edit
	}
	// MANAGER: ownership check.
	var agentWS, agentCrew sql.NullString
	var createdBy sql.NullString
	err := db.QueryRowContext(ctx, `
		SELECT workspace_id, crew_id, created_by_user_id
		FROM agents
		WHERE id = ? AND deleted_at IS NULL
	`, agentID).Scan(&agentWS, &agentCrew, &createdBy)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if createdBy.Valid && createdBy.String == callerUserID {
		return true, nil
	}
	// Per-crew elevation: if this MANAGER is ADMIN/OWNER on the
	// crew the agent belongs to, they get edit rights.
	if agentCrew.Valid {
		crewRole, err := crewRoleIn(ctx, db, callerUserID, agentCrew.String)
		if err != nil {
			return false, err
		}
		if crewRole == "OWNER" || crewRole == "ADMIN" {
			return true, nil
		}
	}
	return false, nil
}

// requireAgentEditor answers whether the caller may edit the agent in the path
// and writes the refusal when they may not.
func (r *Router) requireAgentEditor(w http.ResponseWriter, req *http.Request) bool {
	userID, role, agentID := "", RoleFromContext(req.Context()), req.PathValue("agentId")
	if user := UserFromContext(req.Context()); user != nil {
		userID = user.ID
	}
	ok, err := canEditAgent(req.Context(), r.db, userID, role, agentID)
	if err != nil {
		replyInternalError(w, r.logger, "agent edit gate", err)
		return false
	}
	if !ok {
		replyForbidden(w, r.logger, userID, role, "agent.update", "agent:"+agentID)
	}
	return ok
}

var errSkillInUse = errors.New("you may not replace this skill; import it under another name, or ask an administrator")

// mayRewriteSkill lets a person replace the text of a skill only when they may
// edit every agent that holds it: the text is part of what those agents are
// told. A skill no agent holds has nobody to ask about.
func mayRewriteSkill(userID, role string) func(context.Context, *sql.Tx, string) error {
	return func(ctx context.Context, tx *sql.Tx, skillID string) error {
		// The role speaks for this workspace only, so a holder outside the
		// skill's own workspace is never the caller's to edit.
		var elsewhere bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_skills h JOIN skills s ON s.id = h.skill_id
			LEFT JOIN agents a ON a.id = h.agent_id
			WHERE h.skill_id = ? AND a.deleted_at IS NULL AND a.workspace_id IS NOT s.workspace_id)`, skillID).Scan(&elsewhere); err != nil {
			return fmt.Errorf("agents holding the skill: %w", err)
		}
		if elsewhere {
			return errSkillInUse
		}
		rows, err := tx.QueryContext(ctx, `SELECT a.id FROM agent_skills h JOIN agents a ON a.id = h.agent_id
			WHERE h.skill_id = ? AND a.deleted_at IS NULL`, skillID)
		if err != nil {
			return fmt.Errorf("agents holding the skill: %w", err)
		}
		var agents []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			agents = append(agents, id)
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("agents holding the skill: %w", err)
		}
		for _, id := range agents {
			ok, err := canEditAgentIn(ctx, tx, userID, role, id)
			if err != nil {
				return fmt.Errorf("agents holding the skill: %w", err)
			}
			if !ok {
				return errSkillInUse
			}
		}
		return nil
	}
}

// onlyCrewReach lets through whoever reaches the crew in the path. The role
// floor is the route's.
func (r *Router) onlyCrewReach(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		crewID := req.PathValue("crewId")
		ok, err := callerReachesCrew(req, r.db, crewID)
		if err != nil {
			replyInternalError(w, r.logger, "crew reach gate", err)
			return
		}
		if !ok {
			userID := ""
			if user := UserFromContext(req.Context()); user != nil {
				userID = user.ID
			}
			replyForbidden(w, r.logger, userID, RoleFromContext(req.Context()), "crew.update", "crew:"+crewID)
			return
		}
		next(w, req)
	}
}

// stringSet is a tiny generic-free set used for scope lookups so
// canScope can do O(1) membership tests without importing a third-
// party slices package or paying for the slice-walk on every call.
type stringSet map[string]struct{}

// parseScopes parses a JSON array string from the cli_tokens.scopes
// column into a normalised stringSet. Empty input (NULL column),
// invalid JSON, or non-array shapes all return nil — the caller
// then treats the token as "unrestricted" (pre-v100 behaviour). The
// shape is validated at issue time, so a value that fails to parse
// at validation time indicates DB corruption, not an attack — but
// returning nil here keeps the auth path moving so a corrupt scope
// list can't lock a user out entirely.
func parseScopes(jsonValue string) stringSet {
	jsonValue = strings.TrimSpace(jsonValue)
	if jsonValue == "" {
		return nil
	}
	var arr []string
	if err := json.Unmarshal([]byte(jsonValue), &arr); err != nil {
		return nil
	}
	if len(arr) == 0 {
		return nil
	}
	set := make(stringSet, len(arr))
	for _, s := range arr {
		s = strings.TrimSpace(s)
		if s != "" {
			set[s] = struct{}{}
		}
	}
	// Empty after trim (input was ["", " "] etc.) — return nil so
	// canScope treats the token as pre-v100 unrestricted instead of
	// "explicitly no scopes = deny everything". Matches the
	// jsonValue=="[]" early-return above and keeps the fail-safe
	// behaviour consistent across both no-entries paths.
	if len(set) == 0 {
		return nil
	}
	return set
}

// ctxTokenScopes is the context key under which AuthMiddleware
// stashes the caller's CLI token scope set. Distinct contextKey
// type so we don't collide with other packages stashing strings
// under "scopes".
var ctxTokenScopes = contextKey("token_scopes")

// replyForbidden is the structured 403 helper used by all RBAC
// gates post-Patch-M4. Emits a single audit-friendly journal-style
// log line so an operator chasing a 403 can answer "what did this
// user actually try, with what role" without grep'ing a wall of
// generic 403s. The wire body stays minimal — the caller only
// needs to know the request was refused; the reason audit lives
// server-side.
//
// Pre-M4 deny paths used a mix of `replyError(w, 403, "Forbidden")`
// and inline logger.Warn calls with inconsistent field names. M4
// standardises on the (subject_user_id, role, action, resource)
// quartet so log queries / SIEM rules can rely on a single shape
// across every RBAC gate in the codebase.
func replyForbidden(w http.ResponseWriter, logger interface {
	Warn(msg string, args ...any)
}, callerUserID, callerRole, action, resource string) {
	if logger != nil {
		logger.Warn("rbac: access denied",
			"user_id", callerUserID,
			"role", callerRole,
			"action", action,
			"resource", resource,
		)
	}
	replyError(w, http.StatusForbidden, "Forbidden")
}

// requireRoleOrForbid is a convenience wrapper that combines the
// pre-M4 canRole gate with the M4 audit emit. Saves the four-line
// boilerplate every handler used to write:
//
//	if !canRole(role, "create") {
//	    replyError(w, http.StatusForbidden, "Forbidden")
//	    return
//	}
//
// becomes:
//
//	if !requireRoleOrForbid(w, h.logger, callerID, role, "create", "agent.update", "agent:"+id) {
//	    return
//	}
//
// Returns true on success so the caller can early-return on false.
// Picks the FIRST failing action for the audit so the line names
// the concrete missing privilege rather than a vague "or".
func requireRoleOrForbid(w http.ResponseWriter, logger interface {
	Warn(msg string, args ...any)
}, callerUserID, callerRole, action, resource string, requiredActions ...string) bool {
	if canRole(callerRole, requiredActions...) {
		return true
	}
	replyForbidden(w, logger, callerUserID, callerRole, action, resource)
	return false
}

// callerReachesCrew answers whether the signed-in caller may use a crew's
// files: a workspace OWNER or ADMIN, or a person enrolled in that crew
// (crew_members). The crew's files hold every chat attachment its agents were
// given, private chats included, so workspace membership alone is not enough.
// Restricted (guest) callers never reach these routes; their grants are
// checked by the restricted file routes.
func callerReachesCrew(r *http.Request, db rowQuerier, crewID string) (bool, error) {
	role := strings.ToUpper(RoleFromContext(r.Context()))
	if role == "OWNER" || role == "ADMIN" {
		return true, nil
	}
	user := UserFromContext(r.Context())
	if user == nil || user.ID == "" || crewID == "" {
		return false, nil
	}
	var one int
	err := db.QueryRowContext(r.Context(),
		"SELECT 1 FROM crew_members WHERE crew_id = ? AND user_id = ? LIMIT 1", crewID, user.ID).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// crewMembersOnlyMessage is the refusal people outside a crew see. The crew
// itself is no secret (every member of the workspace can list crews), so the
// answer says why instead of pretending it is missing.
const crewMembersOnlyMessage = "Only members of this crew can open its files."

// requireCrewReach writes the refusal and returns false when the caller may
// not use the crew's files.
func requireCrewReach(w http.ResponseWriter, r *http.Request, db rowQuerier, crewID string) bool {
	ok, err := callerReachesCrew(r, db, crewID)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Failed to check crew access")
		return false
	}
	if !ok {
		noteUploadRefusal(r, uploadRefusedCrewMembers)
		replyCode(w, http.StatusForbidden, "crew_members_only", crewMembersOnlyMessage)
		return false
	}
	return true
}

// chatFileShareCrews answers, for the crew of any agent, whether the caller may
// share a chat file with it: the role that uploads attachments plus
// callerReachesCrew, read once for a whole list. The upload checks again; this
// only tells the composer what to offer.
func chatFileShareCrews(r *http.Request, db *sql.DB) (func(crewID *string) bool, error) {
	none := func(*string) bool { return false }
	role := strings.ToUpper(RoleFromContext(r.Context()))
	if !canRole(role, "create") {
		return none, nil
	}
	if role == "OWNER" || role == "ADMIN" {
		return func(crewID *string) bool { return crewID != nil && *crewID != "" }, nil
	}
	user := UserFromContext(r.Context())
	if user == nil || user.ID == "" {
		return none, nil
	}
	rows, err := db.QueryContext(r.Context(), "SELECT crew_id FROM crew_members WHERE user_id = ?", user.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	mine := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		mine[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return func(crewID *string) bool { return crewID != nil && mine[*crewID] }, nil
}
