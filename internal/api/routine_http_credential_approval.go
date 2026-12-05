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
// and fourth security reviews).
//
// An http step's credential_ref selects a vault credential by type and
// crewshipd sends it to the step's URL. Saving, importing and running a
// routine is open to MANAGERs, so the step decides where a secret goes. The
// runtime (pipeline.decidePipelineDelivery, consumer outbound_http) sends it
// only to a destination an OWNER/ADMIN approved:
//
//   - the routine step: a routine_http_credential_approvals row for this
//     saved routine, the step's credential definition (URL as written,
//     credential type, injection) and the credential the step resolved to
//     when the admin approved it; and the request goes to the origin the
//     URL names literally. It is recorded here whenever an OWNER/ADMIN (a
//     human with a user id) saves, imports or rolls back the routine, or
//     approves or enables it with the definition hash they reviewed; or
//   - the request's host, when the credential is bound to approved hosts
//     (credentials.allowed_hosts, roleManage) — not for a SEALED credential
//     on its own. A step whose URL takes its scheme, host or port from a
//     template needs this: the step approval alone does not cover a
//     destination a run input or a webhook payload chooses, and a SEALED
//     credential needs both.
//
// A non-admin edit that changes a step's credential definition, or a
// different credential of the same type (a newer key, another author crew),
// makes a key no admin approved, so that step is refused at run time
// (SEALED: always; otherwise with credentials.delivery_v2, a warning in the
// credential's audit timeline until then) with a reason naming what to do.

// recordRoutineHTTPCredentialApprovals records the caller's approval of every
// http credential step in p's definition, bound to the credential each step
// resolves to now, when the caller is an OWNER/ADMIN. Anyone else approves
// nothing; a step with no credential yet is not approved. A failure is
// logged, not returned: the routine is saved either way, and an unrecorded
// approval only means its steps are refused until an admin saves it again.
func recordRoutineHTTPCredentialApprovals(r *http.Request, db *sql.DB, logger *slog.Logger, workspaceID string, p *pipeline.Pipeline, action string) {
	if db == nil || p == nil || p.ID == "" || !mcpBindingCallerApproves(r) {
		return
	}
	dsl, err := pipeline.Parse([]byte(p.DefinitionJSON))
	if err != nil {
		return
	}
	steps := pipeline.HTTPCredentialSteps(dsl)
	if len(steps) == 0 {
		return
	}
	resolve := pipeline.NewVaultCredentialIDResolver(db)
	scope := pipeline.RunScope{WorkspaceID: workspaceID, AuthorCrewID: p.AuthorCrewID}
	credentialIDs := make([]string, len(steps))
	for i, s := range steps {
		if credentialIDs[i], err = resolve(r.Context(), scope, s.CredentialRef); err != nil {
			if logger != nil {
				logger.Error("record routine http credential approvals: resolve", "pipeline_id", p.ID, "step_id", s.StepID, "error", err)
			}
			return
		}
	}
	approver := UserFromContext(r.Context()).ID
	if err := insertRoutineHTTPCredentialApprovals(r.Context(), db, workspaceID, p, approver, steps, credentialIDs); err != nil {
		if logger != nil {
			logger.Error("record routine http credential approvals", "pipeline_id", p.ID, "error", err)
		}
		return
	}
	approved := make([]map[string]any, 0, len(steps))
	for i, s := range steps {
		_, literal := s.LiteralOrigin()
		approved = append(approved, map[string]any{
			"step_id": s.StepID, "credential_type": s.CredentialType, "url": s.URLTemplate,
			"credential_id": credentialIDs[i], "approved": credentialIDs[i] != "",
			"templated_destination": !literal,
		})
	}
	auditFromRequest(r, db, "routine.http_credential_approved", "PIPELINE", p.ID, map[string]interface{}{
		"action": action, "definition_hash": p.DefinitionHash, "steps": approved,
	})
}

func insertRoutineHTTPCredentialApprovals(ctx context.Context, db *sql.DB, workspaceID string, p *pipeline.Pipeline, approver string, steps []pipeline.HTTPCredentialStep, credentialIDs []string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC().Format(time.RFC3339)
	for i, s := range steps {
		if credentialIDs[i] == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO routine_http_credential_approvals
			(pipeline_id, workspace_id, credential_id, credential_type, url_template, inject_as, header_name, query_name,
			 step_id, definition_hash, approved_by, approved_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (pipeline_id, credential_id, credential_type, url_template, inject_as, header_name, query_name) DO UPDATE SET
				step_id = excluded.step_id, definition_hash = excluded.definition_hash,
				approved_by = excluded.approved_by, approved_at = excluded.approved_at`,
			p.ID, workspaceID, credentialIDs[i], s.CredentialType, s.URLTemplate, s.InjectAs, s.HeaderName, s.QueryName,
			s.StepID, p.DefinitionHash, approver, now); err != nil {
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
