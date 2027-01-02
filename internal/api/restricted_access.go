package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/access"
)

// restrictedRule is one entry of the restricted-member allowlist.
//
// A rule with a nil check is a blanket pass: the handler behind the pattern
// enforces the exact resource authority itself. A rule with a check passes
// only when check returns nil; access.ErrDenied and sql.ErrNoRows deny with
// 404 (403 for session-only pairing), any other error is a 500.
type restrictedRule struct {
	check func(m *AuthMiddleware, store access.Store, r *http.Request, userID string) error
	// Session-only pairing preserves its handler's 403 for bearer callers.
	denyStatus int
}

// restrictedPass is the rule for patterns whose handlers enforce their own authority.
var restrictedPass = restrictedRule{}

// Only a verified interactive session can bootstrap a Guest CLI token. A
// bearer token must not mint an unscoped successor that widens its scopes.
var restrictedSessionTokenCreation = restrictedRule{check: func(m *AuthMiddleware, store access.Store, r *http.Request, userID string) error {
	user := UserFromContext(r.Context())
	if AuthKindFromContext(r.Context()) != AuthKindSession || user == nil || user.ID != userID || user.SessionID == "" {
		return access.ErrDenied
	}
	return nil
}}

// Pairing uses the same verified-session ceiling as CLI token bootstrap,
// while keeping the pairing API's explicit browser-session-required response.
var restrictedSessionPairing = restrictedRule{
	check:      restrictedSessionTokenCreation.check,
	denyStatus: http.StatusForbidden,
}

// restrictedAgentChatGrant requires a current agent/chat grant on {agentId}, checked
// in the (live) agent's own workspace.
var restrictedAgentChatGrant = restrictedRule{check: func(m *AuthMiddleware, store access.Store, r *http.Request, userID string) error {
	var workspace string
	err := m.db.QueryRowContext(r.Context(), `SELECT workspace_id FROM agents WHERE id=? AND deleted_at IS NULL`, r.PathValue("agentId")).Scan(&workspace)
	if err != nil {
		return err
	}
	return store.Check(r.Context(), userID, workspace, access.Right{Kind: "agent", ID: r.PathValue("agentId"), Operation: "chat"})
}}

// restrictedRoutes is the allowlist of integrated entrypoints for restricted
// members, keyed by the exact registered pattern (METHOD + path) that
// http.Request.Pattern carries. Anything not listed denies. Only add routes
// with an acceptance test, and update restrictedAllowedPatterns in
// restricted_route_table_test.go in the same change.
var restrictedRoutes = map[string]restrictedRule{
	// Exact live private custody only; ordinary Page authority is not widened.
	// Recovery checks exact private custody under its writer fence, after
	// expected identity. Pre-empting that check hides proven revocations.
	"POST /api/v1/pages/{slug}/draft-key":                        restrictedPass,
	"GET /api/v1/pages/{slug}/versions":                          restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/export":                            restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/document":                          restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/document/checkpoints":              restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/document/comments":                 restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/document/checkpoints/{checkpoint}": restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/project":                           restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/project/source":                    restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/project/history":                   restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/project/history/{revision}":        restrictedPrivateCustody,
	"GET /api/v1/pages/{slug}/project/history/{revision}/source": restrictedPrivateCustody,
	// The shared version of an artifact shared with this Guest by name, with
	// its attached files, and nothing else about it: no history, comments, data
	// or library.
	"GET /api/v1/pages/{slug}/artifact":                restrictedSharedArtifact,
	"GET /api/v1/pages/{slug}/artifact/files":          restrictedSharedArtifact,
	"GET /api/v1/pages/{slug}/artifact/files/{sha256}": restrictedSharedArtifact,
	"GET /api/v1/pages/{slug}/artifact/drawing":        restrictedSharedArtifact,
	// Which of those a short address opens; the handler checks the same grant.
	"GET /api/v1/artifact-addresses/{name}": restrictedPass,

	"GET /api/v1/workspaces/{workspaceId}/restricted-issue-projects":                                   restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}":                             restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones":                  restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones/{milestoneId}":    restrictedPass,
	"POST /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones":                 restrictedPass,
	"PUT /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones/{milestoneId}":    restrictedPass,
	"DELETE /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}/milestones/{milestoneId}": restrictedPass,
	"PUT /api/v1/workspaces/{workspaceId}/restricted-projects/{projectId}":                             restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/access/me":                                                   restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-issues":                                           restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}":                                 restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}/comments":                        restrictedPass,
	"POST /api/v1/workspaces/{workspaceId}/restricted-issues":                                          restrictedPass,
	"POST /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}/comments":                       restrictedPass,
	"PATCH /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}":                               restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}/deletion":                        restrictedPass,
	"DELETE /api/v1/workspaces/{workspaceId}/restricted-issues/{issueId}":                              restrictedPass,

	"POST /api/v1/auth/invitation/accept": restrictedPass,
	"POST /api/v1/auth/cli-token":         restrictedSessionTokenCreation,
	"POST /api/v1/auth/pair/start":        restrictedSessionPairing,
	"GET /api/v1/auth/pair/poll":          restrictedSessionPairing,
	// Native private-chat source projection enforces its own exact resource rights.
	"GET /api/v1/chats/{chatId}/project-input-options": restrictedPass,

	// Dedicated project source handler preserves exact grants and write role floor.
	"GET /api/v1/workspaces/{workspaceId}/projects/{projectId}/files":                      restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/projects/{projectId}/files/{versionId}/download": restrictedPass,
	"POST /api/v1/workspaces/{workspaceId}/projects/{projectId}/files":                     restrictedPass,
	"DELETE /api/v1/workspaces/{workspaceId}/projects/{projectId}/files/{fileId}":          restrictedPass,

	// Classified context derives current exact chat authority.
	"GET /api/v1/chats/{chatId}/restricted-context":             restrictedPass,
	"POST /api/v1/chats/{chatId}/restricted-memory":             restrictedPass,
	"DELETE /api/v1/chats/{chatId}/restricted-memory/{entryId}": restrictedPass,

	// Source grants, brief and routine authority are checked in one private reservation.
	"POST /api/v1/workspaces/{workspaceId}/issues/{issueId}/private-preflight": restrictedPass,

	// Classified file handler derives the exact current audience.
	"GET /api/v1/chats/{chatId}/restricted-files":                   restrictedPass,
	"GET /api/v1/chats/{chatId}/restricted-files/{fileId}/download": restrictedPass,

	// Dedicated restricted directory projections expose granted metadata only.
	"GET /api/v1/crews":                    restrictedPass,
	"GET /api/v1/crews/{crewId}":           restrictedPass,
	"GET /api/v1/crews/{crewId}/access/me": restrictedPass,
	"GET /api/v1/agents":                   restrictedPass,
	"GET /api/v1/agents/{agentId}":         restrictedPass,
	"GET /api/v1/workspaces":               restrictedPass,

	// The member's own sessions, CLI tokens and password.
	"GET /api/v1/auth/sessions":                restrictedPass,
	"POST /api/v1/auth/sessions/{id}/revoke":   restrictedPass,
	"GET /api/v1/auth/cli-token/validate":      restrictedPass,
	"GET /api/v1/auth/cli-tokens":              restrictedPass,
	"DELETE /api/v1/auth/cli-tokens/{tokenId}": restrictedPass,
	"POST /api/v1/users/me/password":           restrictedPass,

	// Agent chat list and creation require the agent/chat grant.
	"GET /api/v1/agents/{agentId}/chats":  restrictedAgentChatGrant,
	"POST /api/v1/agents/{agentId}/chats": restrictedAgentChatGrant,

	// Restricted pages, routines and pipeline runs.
	"GET /api/v1/workspaces/{workspaceId}/restricted-pages":                                       restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft":           restrictedPass,
	"PUT /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft":           restrictedPass,
	"POST /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft/validate": restrictedPass,
	"POST /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/draft/publish":  restrictedPass,
	"POST /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/unpublish":      restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-routine-library":                             restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}":                 restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/runs":            restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-routine-library/{routineId}/runs/{runId}":    restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-routines":                                    restrictedPass,
	"GET /api/v1/pages/{slug}/application/actions/{pendingId}":                                    restrictedPass,
	"POST /api/v1/workspaces/{workspaceId}/pipelines/{slug}/run":                                  restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-routine-runs/{runId}":                        restrictedPass,
	"GET /api/v1/workspaces/{workspaceId}/restricted-routine-runs":                                restrictedPass,
	"POST /api/v1/pages/{slug}/panels/{panelId}/actions/{actionId}":                               restrictedPass,
	"POST /api/v1/pages/{slug}/application/actions/{panelId}/{actionId}":                          restrictedPass,

	// Exact audience and server admission are enforced by these handlers.
	"GET /api/v1/agents/{agentId}/run-profile":           restrictedPass,
	"POST /api/v1/agents/{agentId}/restricted-cli-chats": restrictedPass,
	"GET /api/v1/chats/{chatId}/execution-profile":       restrictedPass,
	"POST /api/v1/chats/{chatId}/restricted-run":         restrictedPass,
	"POST /api/v1/chats/{chatId}/restricted-run/stop":    restrictedPass,
	"POST /api/v1/chats/{chatId}/restricted-cli-run":     restrictedPass,
	"GET /api/v1/chats/{chatId}/restricted-attempts":     restrictedPass,

	// ChatMessages applies the common current audience before proxying.
	"GET /api/v1/chats/{chatId}/messages":                             restrictedPass,
	"GET /api/v1/chats/{chatId}/network-requests":                     restrictedPass,
	"POST /api/v1/chats/{chatId}/network-requests/{request}/feedback": restrictedPass,
}

// restrictedRequest applies restrictedRoutes, evaluated AFTER authentication
// and BEFORE any legacy handler/IPC. Unclassified routes deny, including
// global routes with no workspace parameter. A mixed-membership user receives
// this conservative ceiling too; omitting/changing workspace is not a way
// back into the shared runtime.
func (m *AuthMiddleware) restrictedRequest(w http.ResponseWriter, r *http.Request, userID string) bool {
	store := access.Store{DB: m.db}
	restricted, err := store.HasRestrictedMembership(r.Context(), userID)
	if err != nil {
		replyInternalError(w, m.logger, "resolve resource authority", err)
		return false
	}
	if !restricted {
		return true
	}
	rule, ok := restrictedRoutes[r.Pattern]
	if _, privateRead := r.Context().Value(documentPrivateReadKey{}).(documentPrivateReadAdmission); privateRead {
		// Only the service-secret authenticated Docs boundary creates this
		// marker, for its three exact read operations; never infer from Pattern.
		rule, ok = restrictedPrivateCustody, true
	}
	switch {
	case !ok:
		err = access.ErrDenied
	case rule.check != nil:
		err = rule.check(m, store, r, userID)
	}
	if err == nil {
		return true
	}
	if errors.Is(err, access.ErrDenied) || errors.Is(err, sql.ErrNoRows) {
		if r.Pattern == "POST /api/v1/workspaces" {
			replyError(w, http.StatusForbidden, "Restricted accounts cannot create workspaces")
		} else if rule.denyStatus == http.StatusForbidden {
			replyError(w, http.StatusForbidden, "A browser session is required")
		} else {
			noteUploadRefusal(r, uploadRefusedRestricted)
			replyError(w, http.StatusNotFound, "Resource not found")
		}
	} else {
		replyInternalError(w, m.logger, "check resource authority", err)
	}
	return false
}
