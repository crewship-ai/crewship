package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// The admin who saves is the one who chose the steps; approve and enable bind
// the credentials the reviewer was shown instead
// (recordReviewedRoutineHTTPCredentialApprovals).
func recordRoutineHTTPCredentialApprovals(r *http.Request, db *sql.DB, logger *slog.Logger, workspaceID string, p *pipeline.Pipeline, action string) {
	if db == nil || p == nil || p.ID == "" || !mcpBindingCallerApproves(r) {
		return
	}
	steps, dests, err := routineCredentialDestinations(r.Context(), db, workspaceID, p)
	if err != nil {
		if logger != nil {
			logger.Error("record routine http credential approvals: resolve", "pipeline_id", p.ID, "error", err)
		}
		return
	}
	if len(steps) == 0 {
		return
	}
	recordReviewedRoutineHTTPCredentialApprovals(r, db, logger, workspaceID, p, action, steps, destinationCredentialIDs(dests))
}

// recordReviewedRoutineHTTPCredentialApprovals records the caller's approval
// of steps, each bound to credentialIDs[i] (the credential the approver saw;
// "" approves nothing for that step), and audits it.
func recordReviewedRoutineHTTPCredentialApprovals(r *http.Request, db *sql.DB, logger *slog.Logger, workspaceID string, p *pipeline.Pipeline, action string, steps []pipeline.HTTPCredentialStep, credentialIDs []string) {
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

// routineCredentialDestination is one http credential step of a routine as
// an approver is shown it (security review 5, finding 4): where the request
// goes and which credential it would send if approved now.
type routineCredentialDestination struct {
	StepID string `json:"step_id"`
	// URL is the step's URL as written, templates included.
	URL string `json:"url"`
	// Origin is the scheme, host and port the URL names literally; empty
	// when a template chooses any of them (TemplatedOrigin).
	Origin          string `json:"origin,omitempty"`
	TemplatedOrigin bool   `json:"templated_origin"`
	CredentialType  string `json:"credential_type"`
	InjectAs        string `json:"inject_as,omitempty"`
	// CredentialID and CredentialName are the credential the step resolves
	// to now; empty when none does (the step is then not approved).
	CredentialID   string `json:"credential_id"`
	CredentialName string `json:"credential_name,omitempty"`
}

// routineCredentialDestinations lists p's http credential steps and what each
// would send where, resolving the credential exactly as the runtime does.
func routineCredentialDestinations(ctx context.Context, db *sql.DB, workspaceID string, p *pipeline.Pipeline) ([]pipeline.HTTPCredentialStep, []routineCredentialDestination, error) {
	dsl, err := pipeline.Parse([]byte(p.DefinitionJSON))
	if err != nil {
		return nil, nil, nil
	}
	steps := pipeline.HTTPCredentialSteps(dsl)
	if len(steps) == 0 {
		return nil, nil, nil
	}
	resolve := pipeline.NewVaultCredentialIDResolver(db)
	scope := pipeline.RunScope{WorkspaceID: workspaceID, AuthorCrewID: p.AuthorCrewID}
	dests := make([]routineCredentialDestination, len(steps))
	for i, s := range steps {
		origin, literal := s.LiteralOrigin()
		d := routineCredentialDestination{
			StepID: s.StepID, URL: s.URLTemplate, Origin: origin, TemplatedOrigin: !literal,
			CredentialType: s.CredentialType, InjectAs: s.InjectAs,
		}
		if d.CredentialID, err = resolve(ctx, scope, s.CredentialRef); err != nil {
			return nil, nil, fmt.Errorf("resolve step %s: %w", s.StepID, err)
		}
		if d.CredentialID != "" {
			if err := db.QueryRowContext(ctx, `SELECT COALESCE(name,'') FROM credentials WHERE id = ? AND workspace_id = ?`,
				d.CredentialID, workspaceID).Scan(&d.CredentialName); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, nil, err
			}
		}
		dests[i] = d
	}
	return steps, dests, nil
}

func destinationCredentialIDs(dests []routineCredentialDestination) []string {
	ids := make([]string, len(dests))
	for i, d := range dests {
		ids[i] = d.CredentialID
	}
	return ids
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
