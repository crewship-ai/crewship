package api

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Routine http steps and where their credential goes (credentials v2, third
// security review #5).
//
// An http step's credential_ref selects a vault credential by type and
// crewshipd sends it to the step's URL. Saving, importing and running a
// routine is open to MANAGERs, so the step decides where a secret goes. The
// runtime (pipeline.decidePipelineDelivery, consumer outbound_http) sends it
// only to a destination an OWNER/ADMIN approved:
//
//   - the routine step: a routine_http_credential_approvals row for this
//     saved routine, the credential type and the step's URL as written. It
//     is recorded here whenever an OWNER/ADMIN (a human with a user id) saves,
//     imports, approves, enables or rolls back the routine, so a routine an
//     admin authored or accepted keeps working; or
//   - the request's host, when the credential is bound to approved hosts
//     (credentials.allowed_hosts, roleManage) — not for a SEALED credential,
//     which needs the routine step approval.
//
// A non-admin edit that changes a step's URL or credential type makes a key
// no admin approved, so that step is refused at run time (SEALED: always;
// otherwise with credentials.delivery_v2, a warning in the credential's audit
// timeline until then) with a reason naming what to do.

// recordRoutineHTTPCredentialApprovals records the caller's approval of every
// http credential step in definitionJSON for the saved routine pipelineID,
// when the caller is an OWNER/ADMIN. Anyone else approves nothing. A failure
// is logged, not returned: the routine is saved either way, and an
// unrecorded approval only means its steps are refused until an admin saves
// it again.
func recordRoutineHTTPCredentialApprovals(r *http.Request, db *sql.DB, logger *slog.Logger, workspaceID, pipelineID, definitionJSON, action string) {
	if db == nil || pipelineID == "" || !mcpBindingCallerApproves(r) {
		return
	}
	dsl, err := pipeline.Parse([]byte(definitionJSON))
	if err != nil {
		return
	}
	steps := pipeline.HTTPCredentialSteps(dsl)
	if len(steps) == 0 {
		return
	}
	approver := UserFromContext(r.Context()).ID
	if err := insertRoutineHTTPCredentialApprovals(r.Context(), db, workspaceID, pipelineID, approver, steps); err != nil {
		if logger != nil {
			logger.Error("record routine http credential approvals", "pipeline_id", pipelineID, "error", err)
		}
		return
	}
	approved := make([]map[string]string, 0, len(steps))
	for _, s := range steps {
		approved = append(approved, map[string]string{"step_id": s.StepID, "credential_type": s.CredentialType, "url": s.URLTemplate})
	}
	auditFromRequest(r, db, "routine.http_credential_approved", "PIPELINE", pipelineID, map[string]interface{}{
		"action": action, "steps": approved,
	})
}

func insertRoutineHTTPCredentialApprovals(ctx context.Context, db *sql.DB, workspaceID, pipelineID, approver string, steps []pipeline.HTTPCredentialStep) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, s := range steps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO routine_http_credential_approvals
			(pipeline_id, workspace_id, credential_type, url_template, step_id, approved_by, approved_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (pipeline_id, credential_type, url_template) DO UPDATE SET
				step_id = excluded.step_id, approved_by = excluded.approved_by, approved_at = excluded.approved_at`,
			pipelineID, workspaceID, s.CredentialType, s.URLTemplate, s.StepID, approver, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// auditRoutineCredentialDecision is the pipeline package's audit writer for a
// refused or warned routine credential (pipeline.SetCredentialDecisionAuditor).
func auditRoutineCredentialDecision(ctx context.Context, db *sql.DB, credentialID string, metadata map[string]any) {
	recordCredentialEventBestEffort(ctx, db, slog.Default(), credentialID, AuditEventDeliveryDecision, "", "", metadata)
}
