package api

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

var errCodexPreparation = errors.New("Remove the legacy global sandbox override before preparing a tool-enabled Codex agent. Keep isolation enabled.")

func codexSupport(consent bool) error {
	if err := managedlaunch.CodexHostError(); err != nil {
		return err
	}
	if !consent && orchestrator.LegacyCodexOverride() {
		return errCodexPreparation
	}
	return nil
}

func checkFreshCodexCrew(adapter, profile string) error {
	if managedlaunch.WithTools(adapter, profile) {
		return codexSupport(false)
	}
	return nil
}

func codexReport(consent bool) *managedlaunch.Readiness {
	if err := codexSupport(consent); err != nil {
		return &managedlaunch.Readiness{State: managedlaunch.Blocked, Reasons: []string{err.Error()}, RequiresConsent: errors.Is(err, errCodexPreparation)}
	}
	return &managedlaunch.Readiness{State: "unknown", RequiresConsent: orchestrator.LegacyCodexOverride()}
}

// Check the final selection in the same writer transaction as the agent.
func allowCodexSelection(w http.ResponseWriter, r *http.Request, tx *sql.Tx, workspace, crew, adapter, profile string) bool {
	if !managedlaunch.WithTools(adapter, profile) {
		return true
	}
	var consent bool
	if crew != "" {
		if err := tx.QueryRowContext(r.Context(), `SELECT allow_codex_outer_sandbox FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, crew, workspace).Scan(&consent); err != nil {
			replyError(w, http.StatusConflict, "Cannot verify Codex isolation. Reload the crew before retrying.")
			return false
		}
	}
	if report := codexReport(consent); report.State == managedlaunch.Blocked {
		writeJSON(w, http.StatusConflict, map[string]any{"code": "codex_shell_blocked", "error": report.Summary(), "codex_readiness": report})
		return false
	}
	return true
}
