package api

import (
	"database/sql"
	"log/slog"
	"net/http"
	"slices"
)

const msgAccessChangeNeedsManage = "This credential belongs to crews you are not in. Ask an owner or admin to change who receives it, its type or its security level."

// planCredentialAccessChange compares a PATCH with the stored row and returns
// what it changes about who receives the credential (old and new values, empty
// when nothing does), and whether the caller may do it.
//
// A MANAGER sees the metadata of every ordinary credential but may reveal only
// those of their own crews (revealScopeAllows). Moving a credential between
// crews would let them put any of them in reach, and the type and the security
// level decide how its crews get to use it, so changing any of these on one that
// is out of reach takes OWNER or ADMIN.
func (h *CredentialHandler) planCredentialAccessChange(r *http.Request, tx *sql.Tx, credID string, body map[string]any, crewsSent bool, crewIDs []string) (map[string]any, bool, error) {
	ctx := r.Context()
	var scope, typ string
	var level int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(scope, ''), COALESCE(type, ''), COALESCE(security_level, 1)
		FROM credentials WHERE id = ?`, credID).Scan(&scope, &typ, &level); err != nil {
		return nil, false, err
	}
	change := map[string]any{}
	restricted := false
	if n, ok := body["security_level"].(int); ok && n != level {
		change["from_security_level"], change["to_security_level"] = level, n
		restricted = true
	}
	if s, ok := body["type"].(string); ok && s != typ {
		change["from_type"], change["to_type"] = typ, s
		restricted = true
	}

	if raw, sent := body["scope"]; sent {
		if s, _ := raw.(string); s != scope {
			change["from_scope"], change["to_scope"] = scope, s
			restricted = true
		}
	}
	if crewsSent {
		current, err := credentialCrewIDsTx(ctx, tx, credID)
		if err != nil {
			return nil, false, err
		}
		slices.Sort(current)
		next := slices.Clone(crewIDs)
		slices.Sort(next)
		next = slices.Compact(next)
		if !slices.Equal(current, next) {
			change["from_crew_ids"], change["to_crew_ids"] = current, next
			restricted = true
		}
	}
	if !restricted {
		return change, true, nil
	}
	inReach, err := revealScopeAllows(ctx, tx, RoleFromContext(ctx), UserFromContext(ctx), WorkspaceIDFromContext(ctx), credID)
	return change, inReach, err
}

// auditCredentialAccess records an assignment or binding change that has
// already been made.
func auditCredentialAccess(r *http.Request, db *sql.DB, logger *slog.Logger, credID, agentID string, meta map[string]any) {
	if u := UserFromContext(r.Context()); u != nil {
		meta["changed_by"] = u.ID
	}
	recordCredentialEventBestEffort(r.Context(), db, logger, credID, AuditEventAccessChanged, agentID, clientIP(r), meta)
}
