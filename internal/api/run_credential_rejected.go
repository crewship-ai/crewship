package api

// A run the model provider answered with 401 says something about the
// agent's model credential that only a `crewship credential test` said
// before: the provider does not accept its current value. The chat bridge
// names that credential by id in the failed run's metadata
// (reason model_credential_rejected); this file notes the refusal against
// the credential, so readiness and the doctor report it like a failed test.
//
// It errs toward saying nothing. The refusal is noted only when the run
// update comes from the host (the master token the chat bridge uses), only
// when the named credential is one the run's agent is delivered, and only
// when its stored value has not changed since the run started (a rotation or
// refresh in between means the refused value is no longer the stored one).

import (
	"context"
	"net/http"
	"strings"
	"time"
)

const runCredentialRejectedReason = "model_credential_rejected"

func (h *InternalHandler) noteRunCredentialRejection(ctx context.Context, agentID, runID, startedTS string, md map[string]any) {
	if md == nil || md["reason"] != runCredentialRejectedReason || agentID == "" {
		return
	}
	// Only the host's chat bridge classifies a 401 and names the credential.
	// A workspace- or crew-bound token (a sidecar, a container) can finish
	// its own run as FAILED, but must not mark a credential other crews
	// share as refused, so its note is ignored.
	if InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		h.logger.Debug("run credential rejection from a bound token ignored", "run_id", runID)
		return
	}
	credID, _ := md["credential_id"].(string)
	if credID == "" {
		return
	}
	started, ok := parseStoredTime(startedTS)
	if !ok {
		return
	}
	delivered, _, err := loadDeliveredCredentials(ctx, h.db, agentID)
	if err != nil {
		h.logger.Warn("run credential rejection: delivered credentials not read", "run_id", runID, "error", err)
		return
	}
	found := false
	for _, d := range delivered {
		if d.ID == credID {
			found = true
			break
		}
	}
	if !found {
		return
	}
	var updatedAt, enc string
	if err := h.db.QueryRowContext(ctx, `SELECT COALESCE(updated_at,''), COALESCE(encrypted_value,'')
		FROM credentials WHERE id = ? AND deleted_at IS NULL`, credID).Scan(&updatedAt, &enc); err != nil {
		return
	}
	updated, ok := parseStoredTime(updatedAt)
	// Stored times may carry whole seconds only: a write in the second the
	// run started counts as after it.
	if !ok || !updated.Before(started.Truncate(time.Second)) {
		return
	}
	recordCredentialEventBestEffort(ctx, h.db, h.logger, credID, AuditEventRunRejected, agentID, "", map[string]any{
		"run_id":        runID,
		"status":        http.StatusUnauthorized,
		"value_version": credentialValueVersion(enc),
	})
}

// parseStoredTime reads the timestamp layouts credentials.updated_at holds:
// RFC 3339 from Go writers and SQLite's datetime('now'). journal_entries.ts
// uses the same ones.
func parseStoredTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
