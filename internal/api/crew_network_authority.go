package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/egressallow"
)

type networkExpansionScope int

const (
	networkUnchangedOrNarrower networkExpansionScope = iota
	networkSpecificHost
	networkBroadAccess
)

func networkExpansion(beforeMode string, before []string, afterMode string, after []string) networkExpansionScope {
	if beforeMode == "free" {
		return networkUnchangedOrNarrower
	}
	if afterMode == "free" {
		return networkBroadAccess
	}
	previous := egressallow.NewDomainAllowlist(before)
	scope := networkUnchangedOrNarrower
	for _, host := range after {
		if previous.IsAllowed(host) {
			continue
		}
		if strings.HasPrefix(host, "*.") {
			return networkBroadAccess
		}
		scope = networkSpecificHost
	}
	return scope
}

// Read the actor and grant on the mutation's writer, including changes made
// by audit hooks. The caller rolls back the entire patch on denial.
func (h *CrewHandler) authorizeNetworkExpansion(r *http.Request, tx *sql.Tx, crewID string, scope networkExpansionScope) error {
	ctx := r.Context()
	u := UserFromContext(ctx)
	if u == nil || InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return access.ErrDenied
	}
	workspace := WorkspaceIDFromContext(ctx)
	var role string
	err := tx.QueryRowContext(ctx, `SELECT wm.role FROM workspace_members wm
JOIN users u ON u.id=wm.user_id AND u.suspended_at IS NULL
JOIN workspaces w ON w.id=wm.workspace_id AND w.deleted_at IS NULL
JOIN crews c ON c.workspace_id=w.id AND c.id=? AND c.deleted_at IS NULL
WHERE wm.workspace_id=? AND wm.user_id=? AND NOT EXISTS
(SELECT 1 FROM workspace_members guest WHERE guest.user_id=u.id AND guest.access_mode='restricted')`, crewID, workspace, u.ID).Scan(&role)
	if err != nil || canRole(role, "manage") {
		return err
	}
	if role == "MANAGER" && scope == networkSpecificHost {
		return (access.Store{DB: h.db}).CrewManageIn(ctx, tx, u.ID, workspace, crewID)
	}
	return access.ErrDenied
}

func (h *CrewHandler) requireNetworkExpansion(w http.ResponseWriter, r *http.Request, tx *sql.Tx, crewID string, scope networkExpansionScope) bool {
	err := h.authorizeNetworkExpansion(r, tx, crewID, scope)
	switch {
	case err == nil:
		return true
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, access.ErrDenied):
		replyError(w, http.StatusForbidden, "Insufficient permission to expand this crew's network")
	default:
		replyInternalError(w, h.logger, "authorize network expansion", err)
	}
	return false
}

// A restricted agent allowlist does not establish that its service containers
// are isolated. Only the provider can confirm their actual network topology.
func (h *CrewHandler) requireServiceNetworkAuthority(w http.ResponseWriter, r *http.Request, tx *sql.Tx, crewID, previousSlug, slug string) bool {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if previousSlug != "" {
		if inspector, ok := h.container.(interface {
			ServiceNetworkUnchangedOnRename(context.Context, string, string, string) bool
		}); ok && inspector.ServiceNetworkUnchangedOnRename(ctx, crewID, previousSlug, slug) {
			return true
		}
	}
	if inspector, ok := h.container.(interface {
		ServiceNetworkInternal(context.Context, string, string) bool
	}); ok {
		if inspector.ServiceNetworkInternal(ctx, crewID, slug) {
			return true
		}
	}
	return h.requireNetworkExpansion(w, r, tx, crewID, networkBroadAccess)
}
