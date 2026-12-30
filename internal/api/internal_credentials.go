package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// sidecarUseDebounce throttles sidecar-driven USE events so the audit
// timeline doesn't fill with one row per poll cycle. The sidecar fetches
// credentials whenever an agent is about to consume them; a 60s window
// is long enough to merge bursts (one agent run usually fetches each
// credential once at start, maybe again on rotate) and short enough to
// catch independent runs.
const sidecarUseDebounce = 60 * time.Second

// maybeRecordSidecarUse emits an AuditEventUse for credID iff the most
// recent USE event for the same credential is older than
// sidecarUseDebounce. Errors are logged but never bubbled — audit
// failure must not block the credential fetch the sidecar is doing.
//
// Closes the gap noted in F-3 of the credentials/scrubber pentest agent:
// the audit timeline previously showed only manual Test/Rotate/Revoke,
// not the actual sidecar-driven USE that's what an incident responder
// most cares about ("when was this credential last touched?").
//
// The debounce check is implemented as an atomic compare-and-swap
// against the credentials.last_used_at column rather than a read-then-
// decide pattern. Pre-fix two parallel sidecar polls within the
// debounce window could both read the stale timestamp, both decide to
// record, and emit two audit rows for what should have been one event.
// CodeRabbit caught the race on the first review pass. The CAS
// guarantees exactly one goroutine wins per debounce window — the
// loser's UPDATE matches zero rows and bails before recording.
// crewID is the crew whose sidecar asked. It is the only identity this layer
// has — a sidecar serves a whole container, so there is no agent to name — and
// recording it is the difference between a timeline that says "system read this
// 50 times" and one that says which crew's container did.
func maybeRecordSidecarUse(ctx context.Context, db *sql.DB, logger *slog.Logger, credID string, ip string, crewID string) {
	if credID == "" {
		return
	}

	// CAS step: bump last_used_at iff the stored value is older than
	// (now - debounce) — or NULL (never used). A successful UPDATE means
	// we own the right to record. Concurrent callers see RowsAffected == 0
	// and bail.
	now := time.Now().UTC()
	threshold := now.Add(-sidecarUseDebounce).Format(time.RFC3339)
	nowRFC := now.Format(time.RFC3339)

	res, err := db.ExecContext(ctx, `
		UPDATE credentials
		   SET last_used_at = ?
		 WHERE id = ?
		   AND (last_used_at IS NULL OR last_used_at < ?)`,
		nowRFC, credID, threshold)
	if err != nil {
		// CAS failure (DB error, etc.) shouldn't block the fetch — log
		// and skip. Worst case the audit row is missed for this poll;
		// the next poll past the debounce will catch it.
		if logger != nil {
			logger.Debug("sidecar use audit: CAS update failed", "credential_id", credID, "error", err)
		}
		return
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		// Lost the race (another goroutine just bumped it) or the row
		// doesn't exist at all (already deleted). Either way: skip.
		return
	}

	// USE debounce stays best-effort by design: an audit hiccup must
	// never fail (or slow) the sidecar credential fetch. The drop
	// counter + stable log event replace the old silent Warn.
	meta := map[string]any{"source": "sidecar_fetch"}
	if crewID != "" {
		meta["crew_id"] = crewID
	}
	recordCredentialEventBestEffort(ctx, db, logger, credID, AuditEventUse, "" /* a sidecar serves a crew, not one agent */, ip, meta)
}

// ListCredentials returns active credentials for the sidecar.
// GET /api/v1/internal/credentials — called by sidecar to discover what's available.
//
// By default the response contains ONLY metadata (id, name, type, provider,
// status). Plaintext `access_token` / `refresh_token` are emitted ONLY when the
// caller passes `?include_values=true` AND the request arrived over a loopback
// connection (the in-process LLM proxy hairpin in internal/llmproxy uses this).
//
// Why the split: previously this endpoint always returned decrypted tokens,
// which meant any process inside an agent container could pull plaintext LLM
// credentials by calling the sidecar's `/credentials` proxy — the sidecar
// attaches X-Internal-Token automatically, so the agent rode the sidecar's
// trust straight to plaintext sk-ant-* / sk-* values. The sidecar already has
// the credentials it needs from its stdin boot payload (see
// orchestrator/exec_sidecar.go), so LEAD agents discovering credentials only
// need metadata. The opt-in keeps the LLM proxy's TokenSyncer working
// unchanged on the same endpoint.
func (h *InternalHandler) ListCredentials(w http.ResponseWriter, r *http.Request) {
	workspaceID := r.URL.Query().Get("workspace_id")
	provider := r.URL.Query().Get("provider")

	// A workspace- or crew-bound token is a sidecar's. Its address proves
	// nothing (some container runtimes present host-bound traffic as loopback),
	// so plaintext also needs the server's own unbound token.
	boundToken := InternalTokenWorkspaceFromContext(r.Context()) != ""
	includeValues := r.URL.Query().Get("include_values") == "true"
	if includeValues && (boundToken || !requestIsLoopback(r)) {
		h.logger.Warn("internal credentials: include_values=true rejected from container-side caller",
			"remote_addr", r.RemoteAddr, "workspace_id", workspaceID)
		includeValues = false
	}

	// Status gate. The metadata-only path (default sidecar/LEAD discovery) keeps
	// returning EXPIRED/ERROR so the management view can surface unhealthy
	// credentials. But the include_values path decrypts and hands back plaintext
	// tokens — that path is runtime credential INJECTION (the in-process LLM
	// proxy TokenSyncer), so a non-ACTIVE credential there is a revoked secret
	// being handed to an agent. When include_values is in effect we hard-filter
	// to status = 'ACTIVE' so an EXPIRED/ERROR/REVOKED token is never decrypted
	// and injected. The gate rides the exact same condition that already
	// controls value exposure, so the management view is unaffected.
	// RATE_LIMITED is included in the metadata set: the sidecar's credential
	// reaper reaps any boot-time credential NOT returned here, so excluding a
	// transiently RATE_LIMITED key would permanently evict a still-valid key
	// (until container restart). Only genuinely-gone credentials (REVOKED /
	// deleted_at) must be absent so the reaper drops exactly those.
	statusClause := "status IN ('ACTIVE', 'EXPIRED', 'ERROR', 'RATE_LIMITED')"
	if includeValues {
		statusClause = "status = 'ACTIVE'"
	}

	// Provider logins are delivered through the per-agent path. Include their
	// IDs for reaping, without adding them to the global plaintext token pool.
	typeClause := "(type IN ('AI_CLI_TOKEN', 'API_KEY', 'PROVIDER_LOGIN') AND provider != 'NONE' OR type = 'ENDPOINT_URL')"
	if includeValues {
		typeClause = "(type IN ('AI_CLI_TOKEN', 'API_KEY') AND provider != 'NONE')"
	} else if r.URL.Query().Get("include_cli_tokens") == "true" {
		// A sidecar that holds GitHub tokens asks which of them still exist.
		typeClause = "(" + typeClause + " OR type = 'CLI_TOKEN')"
	}

	// rotation_grace_until (#1882): the end of this credential's open
	// rotation window, or NULL. The crew sidecar's reaper reads it to drop
	// its boot-time copy of the previous value once the operator ends the
	// window early — the boot-delivered deadline covers expiry, this covers
	// cancellation. Metadata only: the value itself never travels here.
	query := `SELECT id, workspace_id, name, type, provider, encrypted_value,
		encrypted_refresh_token, token_expires_at, account_label, account_email, status,
		(SELECT cr.expires_at FROM credential_rotations cr
		  WHERE cr.credential_id = credentials.id AND cr.status = 'ACTIVE'
		    AND cr.expires_at > ? AND cr.old_value != ''
		  ORDER BY cr.rotated_at DESC LIMIT 1) AS rotation_grace_until,
		(SELECT json_group_array(cr.id) FROM credential_rotations cr
		  WHERE cr.credential_id = credentials.id AND cr.status = 'ACTIVE'
		    AND cr.expires_at > ? AND cr.old_value != '') AS rotation_grace_ids
		FROM credentials
		WHERE ` + statusClause + ` AND deleted_at IS NULL
		AND ` + typeClause

	now := leaseComparisonNow()
	args := []any{now, now}
	if workspaceID != "" {
		query += " AND workspace_id = ?"
		args = append(args, workspaceID)
	}
	if provider != "" {
		query += " AND provider = ?"
		args = append(args, provider)
	}
	// Binding-only credentials must remain visible to the metadata reaper.
	// Actual use is separately constrained by the effective per-agent snapshot.
	// #1031: when the caller identifies its crew, scope the metadata listing to
	// credentials that crew can actually use — assigned to one of the crew's
	// agents (agent_credentials), directly crew-scoped (credential_crews), or
	// workspace-scoped — so a compromised agent container can't enumerate every
	// peer credential's existence/provider through its sidecar. crew_id is
	// supplied server-side by the sidecar from its bound IPC config (the agent
	// can't forge it); an empty crew_id keeps the workspace-wide behaviour the
	// in-process TokenSyncer (include_values, loopback) and crew-less callers
	// rely on.
	//
	// scope = 'WORKSPACE' MUST be included in the OR: those credentials have
	// no agent_credentials/credential_crews row by definition (that's what
	// "workspace-wide" means — see credentialVisibilityFilter, the same idiom
	// on the public API), so without it a scope=WORKSPACE credential with no
	// assignment yet — e.g. one an agent just created via sidecar self-service
	// (default scope=WORKSPACE, no crew_ids) — would be invisible in its own
	// very next crew-scoped listing. A CREW-scoped credential belonging to a
	// DIFFERENT crew is still excluded (the actual #1031 leak this scoping
	// closes): it has neither an agent_credentials row pointing at THIS crew's
	// agents, nor a credential_crews row naming THIS crew, nor scope=WORKSPACE.
	// #1159: a crew-bound internal token pins the crew cryptographically —
	// prefer it over the forgeable ?crew_id query. When present it is
	// authoritative: a compromised agent can neither omit crew_id to get the
	// workspace-wide view nor forge a sibling crew's id (requireInternal
	// already 403s an explicit mismatch; this makes the context crew win even
	// for an omitted query). A crew-less caller (workspace token / master /
	// in-process TokenSyncer over loopback) has no bound crew and keeps the
	// query-driven behaviour below.
	crewID := r.URL.Query().Get("crew_id")
	if boundCrew := InternalTokenCrewFromContext(r.Context()); boundCrew != "" {
		crewID = boundCrew
	}
	if crewID != "" {
		// #1373: an agent_credentials grant may carry a short-lived LEASE
		// (ac.expires_at). Boot-delivery flows through THIS listing: the
		// orchestrator's boot payload and the crew sidecar's credential reaper
		// both consume it, so an expired lease must drop out here or a leased
		// provider key (API_KEY / AI_CLI_TOKEN, e.g. the Anthropic key) would
		// be handed to the container at boot and never evicted for the
		// container's whole life — defeating the TTL. Mirror the exact gate the
		// L3/L4 injection point (/keeper/execute) already enforces:
		// (expires_at IS NULL OR expires_at > now). NULL = standing grant,
		// unchanged. leaseNow is the fixed-width RFC3339 UTC comparison value —
		// every lease timestamp is written in that same form (see AddCredential
		// / keeper_execute), so the TEXT comparison orders correctly.
		// credential_crews grants have no lease column and are unaffected; only
		// the per-agent grant is lease-gated.
		leaseNow := time.Now().UTC().Format(time.RFC3339)
		query += ` AND (
			(credentials.type != 'PROVIDER_LOGIN' AND credentials.scope = 'WORKSPACE')
			OR EXISTS (SELECT 1 FROM agent_credentials ac
			        JOIN agents a ON a.id = ac.agent_id
			        WHERE ac.credential_id = credentials.id
			          AND a.crew_id = ? AND a.deleted_at IS NULL
			          AND (ac.expires_at IS NULL OR ac.expires_at > ?))
			OR (credentials.type != 'PROVIDER_LOGIN' AND EXISTS (
                SELECT 1 FROM credential_crews cc
                WHERE cc.credential_id = credentials.id AND cc.crew_id = ?))
            OR (EXISTS (
                SELECT 1 FROM credential_bindings cb
                WHERE cb.credential_id = credentials.id
                  AND cb.workspace_id = credentials.workspace_id
                  AND (cb.scope = 'WORKSPACE'
                    OR (cb.scope = 'CREW' AND cb.crew_id = ?)
                    OR (cb.scope = 'AGENT' AND EXISTS (
                        SELECT 1 FROM agents a WHERE a.id = cb.agent_id
                        AND a.workspace_id = credentials.workspace_id
                        AND a.crew_id = ? AND a.deleted_at IS NULL)))))
        )`
		args = append(args, crewID, leaseNow, crewID, crewID, crewID)
	} else if !requestIsLoopback(r) {
		// This branch used to carry a "fail-open, needs crew-bound internal
		// tokens" tombstone. That blocker is RESOLVED and the closure shipped:
		// crew-bound tokens (crwv1.<ws>.<crew>.<mac>) are issued to every crew
		// run's sidecar (orchestrator.sidecarIPCToken), requireInternal
		// verifies the MAC and pins the crew in the request context, and the
		// branch above takes that context crew in preference to the query — so
		// a crew caller can neither omit crew_id to widen the listing nor
		// forge a sibling's. Pinned end-to-end (real derived token →
		// middleware → handler) in
		// internal_credentials_crew_token_closure_sec_test.go.
		//
		// What still reaches HERE is a genuinely CREW-LESS caller: a
		// workspace-bound token, whose only issuer is sidecarIPCToken for a
		// run with no crew. Workspace-wide IS that token's true scope
		// (requireInternal injected the bound workspace_id), so this is not an
		// omission the caller chose and not a scope it can escape — it cannot
		// mint a workspace token or downgrade its crew one without the master
		// secret, which never enters a container. The master token cannot
		// reach here from a container at all (non-loopback master calls are
		// refused unless CREWSHIP_INTERNAL_ALLOW_ANY=true).
		//
		// Deliberately NOT tightened to an empty listing: this endpoint is
		// what the sidecar's credential reaper reconciles against
		// (internal/sidecar/credstore_reap.go), and a 200 with an empty body
		// makes it drop EVERY provider key the container booted with. Trading
		// metadata-only visibility for an availability break in the credential
		// lifeline of running agents is the wrong trade — see the sentinel
		// TestSecCredsWorkspaceToken_CrewlessListingStaysWorkspaceWide before
		// changing this.
		//
		// The WARN stays: on a crew RUN it means a sidecar somehow lost its
		// crew binding (stale container from before #1159, or a run whose
		// crew_id never got threaded through), which is worth an operator's
		// attention. token_binding distinguishes the expected crew-less
		// sidecar (workspace) from an ALLOW_ANY master call arriving over the
		// network (master) — very different levels of alarm.
		binding := "master"
		if InternalTokenWorkspaceFromContext(r.Context()) != "" {
			binding = "workspace"
		}
		h.logger.Warn("internal credentials: workspace-wide listing (no crew_id) from non-loopback caller",
			"remote_addr", r.RemoteAddr, "workspace_id", workspaceID, "token_binding", binding)
	}
	// An agent that asks sees what is assigned to it: a grant of its own that
	// still runs, its crew's credentials, or a binding that covers it. The
	// sidecar's own cleanup names no agent and keeps the list of its crew.
	if caller := provenCallerFromContext(r.Context()); caller.AgentID != "" {
		query += ` AND EXISTS (SELECT 1 FROM agents asking WHERE asking.id = ? AND asking.workspace_id = credentials.workspace_id AND asking.deleted_at IS NULL AND (
			EXISTS (SELECT 1 FROM agent_credentials ac WHERE ac.credential_id = credentials.id AND ac.agent_id = asking.id AND (ac.expires_at IS NULL OR ac.expires_at > ?))
			OR (credentials.type != 'PROVIDER_LOGIN' AND EXISTS (SELECT 1 FROM credential_crews cc WHERE cc.credential_id = credentials.id AND cc.crew_id = asking.crew_id))
			OR EXISTS (SELECT 1 FROM credential_bindings cb WHERE cb.credential_id = credentials.id AND cb.workspace_id = credentials.workspace_id
				AND (cb.scope = 'WORKSPACE' OR (cb.scope = 'CREW' AND cb.crew_id = asking.crew_id) OR (cb.scope = 'AGENT' AND cb.agent_id = asking.id)))))`
		args = append(args, caller.AgentID, now)
	}
	query += " ORDER BY type ASC, created_at ASC"

	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		replyInternalError(w, h.logger, "internal list credentials", err)
		return
	}
	defer rows.Close()

	// Pointer fields so the JSON encoder omits them entirely when the caller
	// is not entitled to plaintext (default sidecar path). Empty-string would
	// still surface the key and risk a JS consumer treating "" as "present
	// but empty" instead of "withheld".
	type credResult struct {
		ID           string  `json:"id"`
		WorkspaceID  string  `json:"workspace_id"`
		Name         string  `json:"name"`
		Type         string  `json:"type"`
		Provider     string  `json:"provider"`
		AccessToken  *string `json:"access_token,omitempty"`
		RefreshToken *string `json:"refresh_token,omitempty"`
		TokenExpires *string `json:"token_expires_at"`
		AccountLabel *string `json:"account_label"`
		Status       string  `json:"status"`
		// RotationGraceUntil is set only while an ACTIVE rotation's window
		// is open (#1882); omitted otherwise so an older sidecar sees the
		// row it always saw.
		RotationGraceUntil *string `json:"rotation_grace_until,omitempty"`
		// Exact active rotations, so cancelling one cannot be masked by another.
		RotationGraceIDs []string `json:"rotation_grace_ids,omitempty"`
	}

	var result []credResult
	for rows.Next() {
		var c credResult
		var encValue, graceIDs string
		var encRefresh, accountEmail, graceUntil sql.NullString
		if err := rows.Scan(&c.ID, &c.WorkspaceID, &c.Name, &c.Type, &c.Provider,
			&encValue, &encRefresh, &c.TokenExpires, &c.AccountLabel, &accountEmail, &c.Status, &graceUntil, &graceIDs); err != nil {
			replyInternalError(w, h.logger, "scan internal credential", err)
			return
		}
		if boundToken {
			c.AccountLabel = nil // whose account it is stays outside the crew
		}
		if err := json.Unmarshal([]byte(graceIDs), &c.RotationGraceIDs); err != nil {
			replyInternalError(w, h.logger, "decode active credential rotations", err)
			return
		}
		if graceUntil.Valid && graceUntil.String != "" {
			c.RotationGraceUntil = &graceUntil.String
		}
		if includeValues {
			decrypted, derr := encryption.Decrypt(encValue)
			if derr != nil {
				h.logger.Error("decrypt credential", "id", c.ID, "error", derr)
				continue
			}
			c.AccessToken = &decrypted
			if encRefresh.Valid {
				rt, rerr := encryption.Decrypt(encRefresh.String)
				if rerr != nil {
					h.logger.Debug("decrypt refresh token", "id", c.ID, "error", rerr)
				} else {
					c.RefreshToken = &rt
				}
			}
		}
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (internal credentials)", err)
		return
	}
	rows.Close()
	if includeValues {
		// Best-effort USE audit, after the cursor gave its connection back.
		// Empty IP is fine — internal callers are the sidecar (loopback) and
		// the IP would always be 127.0.0.1 which is no signal. Debounced to
		// one row per credential per minute so a busy sidecar doesn't flood
		// the timeline.
		for _, c := range result {
			maybeRecordSidecarUse(r.Context(), h.db, h.logger, c.ID, "", crewID)
		}
	}
	// #5045: this listing is what the crew sidecar's reaper reconciles its
	// in-memory copy against, so a host-bound credential the crew no longer
	// satisfies (hosts tightened, allowlist narrowed, network mode changed) is
	// left out and the sidecar drops it on its next sweep. A check that cannot
	// be answered fails the request: the reaper then keeps what it has rather
	// than reaping everything.
	if crewID != "" && !includeValues && len(result) > 0 {
		ids := make([]string, len(result))
		for i, c := range result {
			ids[i] = c.ID
		}
		withheld, werr := credhostgate.WithholdsForCrew(r.Context(), h.db, crewID, ids)
		if werr != nil {
			replyInternalError(w, h.logger, "internal credentials: host-bound check", werr)
			return
		}
		if len(withheld) > 0 {
			kept := result[:0]
			for _, c := range result {
				if _, drop := withheld[c.ID]; !drop {
					kept = append(kept, c)
				}
			}
			result = kept
		}
	}
	if result == nil {
		result = []credResult{}
	}
	writeJSON(w, http.StatusOK, result)
}

// requestIsLoopback returns true when the request arrived from 127.0.0.0/8
// or ::1. Used by ListCredentials to gate the `include_values=true` opt-in to
// in-process callers (the LLM proxy TokenSyncer) only. Non-loopback callers
// (a sidecar reaching crewshipd via host.docker.internal, for example) get
// metadata-only regardless of the flag.
func requestIsLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// UpdateCredentialStatus updates the health status of a credential after the sidecar validates it.
// PATCH /api/v1/internal/credentials/{credentialId}/status
func (h *InternalHandler) UpdateCredentialStatus(w http.ResponseWriter, r *http.Request) {
	credID := r.PathValue("credentialId")
	workspaceID := r.URL.Query().Get("workspace_id") // optional for backwards compat

	// Only the server's own health monitor writes here, with the unbound
	// token. A sidecar's bound token has no use for it and must not be able to
	// replace a value or reactivate a revoked credential. Neither answer depends
	// on whether the credential exists.
	if InternalTokenCrewFromContext(r.Context()) != "" {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if InternalTokenWorkspaceFromContext(r.Context()) != "" {
		replyError(w, http.StatusNotFound, "Credential not found")
		return
	}

	var body struct {
		Status       string  `json:"status"`
		LastError    *string `json:"last_error"`
		AccessToken  *string `json:"access_token"`
		RefreshToken *string `json:"refresh_token"`
		TokenExpires *string `json:"token_expires_at"`
	}
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}

	validStatuses := map[string]bool{
		"ACTIVE": true, "EXPIRED": true, "RATE_LIMITED": true, "REVOKED": true, "ERROR": true,
	}
	if !validStatuses[body.Status] {
		replyError(w, http.StatusBadRequest, "Invalid status")
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)

	// Build WHERE clause — workspace_id is optional (internal callers may not send it).
	// deleted_at IS NULL (#1061): a status write (e.g. the OAuth refresh worker)
	// must not mutate a soft-deleted credential — without this it would flip a
	// dead row's status back to ACTIVE and bump updated_at, returning 200. Every
	// other credential mutation filters deleted_at; the n==0→404 below then
	// correctly rejects deleted credentials. Reused by the last_error / token
	// updates in this handler.
	where := "id = ? AND deleted_at IS NULL"
	whereArgs := []any{credID}
	if workspaceID != "" {
		where += " AND workspace_id = ?"
		whereArgs = append(whereArgs, workspaceID)
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer tx.Rollback()

	// This route serves the health and OAuth workers. Neither has a reason to
	// put a new value into the governance model credential or to move it out of
	// REVOKED or an unapproved state; both decide where the workspace judge
	// connects (#5024).
	bound, err := credentialGovernanceBound(r.Context(), tx, credID)
	if err != nil {
		replyInternalError(w, h.logger, "check governance credential binding", err)
		return
	}
	if bound {
		var current string
		if err := tx.QueryRowContext(r.Context(), "SELECT status FROM credentials WHERE "+where, whereArgs...).Scan(&current); err != nil && !errors.Is(err, sql.ErrNoRows) {
			replyInternalError(w, h.logger, "load credential status", err)
			return
		}
		if body.AccessToken != nil || body.RefreshToken != nil || (body.Status != current && (current == "REVOKED" || current == "PENDING_APPROVAL" || current == credentialStatusRequested)) {
			replyError(w, http.StatusForbidden, msgGovernanceCredential)
			return
		}
	}

	result, err := tx.ExecContext(r.Context(),
		"UPDATE credentials SET status = ?, last_checked_at = ?, updated_at = ? WHERE "+where,
		append([]any{body.Status, now, now}, whereArgs...)...)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	n, err := result.RowsAffected()
	if err != nil {
		replyInternalError(w, h.logger, "update credential rows affected", err)
		return
	}
	if n == 0 {
		replyError(w, http.StatusNotFound, "Credential not found")
		return
	}

	if body.LastError != nil {
		if _, err := tx.ExecContext(r.Context(), "UPDATE credentials SET last_error = ? WHERE "+where, append([]any{*body.LastError}, whereArgs...)...); err != nil {
			replyInternalError(w, h.logger, "update credential last_error", err)
			return
		}
	}
	if body.AccessToken != nil {
		enc, err := encryption.Encrypt(*body.AccessToken)
		if err != nil {
			h.logger.Error("encrypt access token", "error", err)
			replyError(w, http.StatusInternalServerError, "Failed to encrypt token")
			return
		}
		if _, err := tx.ExecContext(r.Context(), "UPDATE credentials SET encrypted_value = ? WHERE "+where, append([]any{enc}, whereArgs...)...); err != nil {
			replyInternalError(w, h.logger, "update credential access token", err)
			return
		}
	}
	if body.RefreshToken != nil {
		enc, err := encryption.Encrypt(*body.RefreshToken)
		if err != nil {
			h.logger.Error("encrypt refresh token", "error", err)
			replyError(w, http.StatusInternalServerError, "Failed to encrypt token")
			return
		}
		if _, err := tx.ExecContext(r.Context(), "UPDATE credentials SET encrypted_refresh_token = ? WHERE "+where, append([]any{enc}, whereArgs...)...); err != nil {
			replyInternalError(w, h.logger, "update credential refresh token", err)
			return
		}
	}
	if body.TokenExpires != nil {
		if _, err := tx.ExecContext(r.Context(), "UPDATE credentials SET token_expires_at = ? WHERE "+where, append([]any{*body.TokenExpires}, whereArgs...)...); err != nil {
			replyInternalError(w, h.logger, "update credential token_expires_at", err)
			return
		}
	}

	if body.Status == "REVOKED" {
		if err := recordPolicyRemovals(r.Context(), tx, credID, workspaceID, nil); err != nil {
			replyInternalError(w, h.logger, "record credential removals", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		replyError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	// A REVOKED transition must remove the credential's materialized
	// /secrets file(s) from running crew containers, exactly like the public
	// DELETE handler — otherwise a sidecar-detected revocation leaves the
	// cleartext file readable until the next run. The answer waits for the
	// removal, under the same hard deadline as DELETE (below the caller's own
	// client timeout), so "revoked" is not confirmed while a copy may still be
	// readable: an unproven removal answers 503 with revoked=true, and sending
	// REVOKED again runs the removal again (the credential's links are still in
	// place, so the list of files is read afresh).
	if body.Status == "REVOKED" {
		err := afterInFlightDeliveries(r.Context(), credID, func(rctx context.Context) error {
			_, err := runCredentialRemovals(rctx, h.db, h.logger, h.container, credID)
			return err
		})
		if err != nil {
			h.logger.Warn("revoke credential: removal from running containers unfinished", "credential_id", credID, "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error":         "The credential is revoked, but removing it from running agents did not finish. Send the revocation again to retry.",
				"code":          codeCredentialCleanupUnfinished,
				"id":            credID,
				"status":        body.Status,
				"revoked":       true,
				"files_removed": false,
			})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"id": credID, "status": body.Status, "last_checked_at": now})
}

// NOTE: the internal GET .../agents/{agentId}/webhook-secret endpoint was
// REMOVED (#999). It returned the webhook signing secret in plaintext JSON
// to any internal-token caller; its only consumer was the webhook trigger
// handler's IPC resolver hop, and that handler now reads the secret from
// its local DB (crew-scoped) without the secret ever leaving the process.
// Obtaining a secret is rotation-only: POST /api/v1/agents/{agentId}/
// webhook-secret/rotate returns the newly minted value exactly once.
