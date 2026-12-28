package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// crewIntegrationsWildcard is the sentinel key resolveCrewIntegrations
// inserts when the workspace runs the Composio "default connector" — under
// that mode agents inherit access to ALL of the workspace's connected apps
// without a per-app MCP server row, so we cannot enumerate them cheaply on
// the run hot path. The gate treats the wildcard as "every integration is
// available" and lets the run through.
const crewIntegrationsWildcard = pipeline.AllIntegrations

// gateMissingIntegrations enforces a routine's declared
// integrations_required against the integrations its author crew has
// actually connected. It returns true — having ALREADY written a 422
// Problem Details with a machine-readable `missing_integrations` array —
// when the run MUST be blocked; the caller returns immediately.
//
// Semantics:
//   - empty `required` → fast path, returns false (no DB work, no overhead).
//   - crewID == "" (no author crew to resolve against) → not decided here.
//     The approval check at the start of the run asks again and treats an
//     integration nobody has connected as a risk.
//   - resolver error → nothing starts. The approval check reads the same
//     integrations and refuses the same way, so both answer alike: 503 while
//     the database is busy, 500 otherwise (writeStartCheckFailed).
func (h *PipelineHandler) gateMissingIntegrations(w http.ResponseWriter, r *http.Request, workspaceID, crewID, crewName string, required []string) bool {
	missing, err := h.findMissingIntegrations(r.Context(), workspaceID, crewID, required)
	if err != nil {
		h.logger.Error("integration gate: could not read the crew's integrations", "workspace_id", workspaceID, "crew_id", crewID, "error", err)
		if !writeStartCheckFailed(w, err) {
			replyError(w, http.StatusInternalServerError, "Failed to start pipeline run")
		}
		return true
	}
	if len(missing) == 0 {
		return false
	}

	if crewName == "" {
		crewName = lookupCrewName(r.Context(), h.db, workspaceID, crewID)
	}
	if crewName == "" {
		crewName = crewID
	}
	detail := missingIntegrationsDetail(missing, crewName)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":                 "about:blank",
		"title":                http.StatusText(http.StatusUnprocessableEntity),
		"status":               http.StatusUnprocessableEntity,
		"detail":               detail,
		"instance":             r.URL.Path,
		"missing_integrations": missing,
	})
	return true
}

// findMissingIntegrations is the gate's DECISION, with no HTTP in it: which of
// the routine's declared integrations the author crew has not connected.
// Extracted so the in-process dispatch path (pipeline.RunPreflight) reaches
// the same answer as the HTTP path instead of re-deriving it — one gate with
// two renderings, not two gates.
//
// An error means that nobody can tell; both callers then refuse.
func (h *PipelineHandler) findMissingIntegrations(ctx context.Context, workspaceID, crewID string, required []string) ([]string, error) {
	if len(required) == 0 {
		return nil, nil // no-op fast path
	}
	if h.db == nil || crewID == "" {
		h.logger.Debug("integration gate: no crew to resolve against, left to the approval check",
			"workspace_id", workspaceID, "crew_id", crewID)
		return nil, nil
	}
	available, err := resolveCrewIntegrations(ctx, h.db, workspaceID, crewID)
	if err != nil {
		return nil, pipeline.NewStartCheckFailed(err)
	}
	if available[crewIntegrationsWildcard] {
		return nil, nil
	}
	var missing []string
	for _, want := range required {
		if !available[want] {
			missing = append(missing, want)
		}
	}
	return missing, nil
}

// missingIntegrationsDetail is the human sentence both renderings use, so the
// 422 body and the in-process step error say the same thing.
func missingIntegrationsDetail(missing []string, crewName string) string {
	if len(missing) > 1 {
		return fmt.Sprintf("routine requires %d integrations not connected for crew %q: %s",
			len(missing), crewName, strings.Join(missing, ", "))
	}
	return fmt.Sprintf("routine requires integration %q not connected for crew %q", missing[0], crewName)
}

func resolveCrewIntegrations(ctx context.Context, db *sql.DB, workspaceID, crewID string) (map[string]bool, error) {
	return pipeline.CrewIntegrations(ctx, db, workspaceID, crewID)
}

// lookupCrewName resolves a crew's display name for the gate's human
// `detail` message. Best-effort: any error (missing crew, DB down) yields ""
// and the caller falls back to the crew id.
func lookupCrewName(ctx context.Context, db *sql.DB, workspaceID, crewID string) string {
	var name string
	if err := db.QueryRowContext(ctx,
		`SELECT name FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
		crewID, workspaceID).Scan(&name); err != nil {
		return ""
	}
	return name
}
