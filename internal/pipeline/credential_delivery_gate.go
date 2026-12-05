package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// credentialDeliveryV2 is credentials.delivery_v2 for the routine vault
// resolver. The pipeline package cannot see the server config, so the API
// router sets it once at startup (api.applyCredentialsConfig).
var credentialDeliveryV2 atomic.Bool

// SetCredentialDeliveryV2 arms (or disarms) enforcement of every
// creddelivery refusal for routine credentials. SEALED and handle_only
// refusals are enforced either way.
func SetCredentialDeliveryV2(on bool) { credentialDeliveryV2.Store(on) }

// CredentialDeliveryV2 reports the current setting.
func CredentialDeliveryV2() bool { return credentialDeliveryV2.Load() }

// CredentialDecisionAuditor records a refused or warned routine credential
// decision in the credential's audit timeline (DELIVERY_DECISION). The audit
// writer lives in internal/api, which this package must not import, so the
// API router installs it (SetCredentialDecisionAuditor). Metadata never
// carries a value.
type CredentialDecisionAuditor func(ctx context.Context, db *sql.DB, credentialID string, metadata map[string]any)

var credentialDecisionAuditor atomic.Pointer[CredentialDecisionAuditor]

// SetCredentialDecisionAuditor installs the audit writer; nil removes it.
func SetCredentialDecisionAuditor(fn CredentialDecisionAuditor) {
	if fn == nil {
		credentialDecisionAuditor.Store(nil)
		return
	}
	credentialDecisionAuditor.Store(&fn)
}

// CredentialDeliveryRefusedError is a routine credential refused before
// decryption. It names the credential and the reason, never the value.
type CredentialDeliveryRefusedError struct {
	CredentialID, Name string
	Consumer           creddelivery.Consumer
	Reason             string
}

func (e *CredentialDeliveryRefusedError) Error() string {
	return fmt.Sprintf("credential delivery refused: %q (%s) to %s: %s", e.Name, e.CredentialID, e.Consumer, e.Reason)
}

// refusalHint tells the person reading a step error what to do about a
// refusal.
func refusalHint(reason string) string {
	const approveStep = "an owner or admin must approve this routine step (save, approve or enable the routine as owner or admin)"
	switch reason {
	case creddelivery.ReasonSealedUnapprovedDestination:
		return approveStep
	case creddelivery.ReasonUnapprovedDestination:
		return approveStep + ", or bind the credential to this host"
	}
	if msg := creddelivery.ReasonMessage(reason); msg != "" {
		return msg
	}
	return "the credential cannot be used by this routine step"
}

type vaultCredentialMeta struct {
	id, name, credType, provider, sensitivity, agentDelivery string
	handleOnly                                               bool
}

// destinationApproval is what an OWNER/ADMIN approved about an http step's
// destination: the routine step itself (routine_http_credential_approvals),
// or the request's host for this credential (credentials.allowed_hosts).
type destinationApproval struct {
	step, host bool
}

// routineStepApproved reports whether an OWNER/ADMIN approved the saved
// routine pipelineID's http step that sends credential type credType to
// urlTemplate (the URL as written, before rendering). An unsaved draft
// (pipelineID "") has no approval.
func routineStepApproved(ctx context.Context, db *sql.DB, workspaceID, pipelineID, credType, urlTemplate string) (bool, error) {
	if pipelineID == "" {
		return false, nil
	}
	var one int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM routine_http_credential_approvals
		WHERE pipeline_id = ? AND workspace_id = ? AND credential_type = ? AND url_template = ? LIMIT 1`,
		pipelineID, workspaceID, RoutineApprovalCredentialType(credType), urlTemplate).Scan(&one)
	// A test schema without the table (pipeline tests use a minimal one)
	// approves nothing, like a missing row.
	if errors.Is(err, sql.ErrNoRows) || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return false, nil
	}
	return err == nil, err
}

// RoutineApprovalCredentialType is the credential_ref type as approvals store
// it: trimmed and lower-cased, as the resolver matches it case-insensitively.
func RoutineApprovalCredentialType(t string) string {
	return strings.ToLower(strings.TrimSpace(t))
}

// decidePipelineDelivery runs creddelivery.Decide for a routine credential
// before it is decrypted. A step with a real target host (http step) sends the
// value from crewshipd to that host (outbound HTTP): only to a destination an
// OWNER/ADMIN approved (third security review, #5). Anything else (secret
// templates in code/script/notify steps) hands the value to routine code.
//
// A refusal that is not yet enforced (delivery_v2 off) is logged, audited and
// the value is delivered as before. The error names the credential, never its
// value.
func decidePipelineDelivery(ctx context.Context, db *sql.DB, m vaultCredentialMeta, approval destinationApproval) error {
	consumer := creddelivery.ConsumerPipeline
	if _, ok := credentialTargetFrom(ctx); ok {
		consumer = creddelivery.ConsumerOutboundHTTP
	}
	d := creddelivery.Decide(creddelivery.Input{
		CredentialID:        m.id,
		Type:                m.credType,
		Provider:            m.provider,
		Sensitivity:         m.sensitivity,
		HandleOnly:          m.handleOnly,
		Part:                creddelivery.PartValue,
		Consumer:            consumer,
		Purpose:             "routine_step",
		ExceptionApproved:   m.agentDelivery == "exception",
		RoutineStepApproved: approval.step,
		HostApproved:        approval.host,
	})
	if d.Allow {
		return nil
	}
	v2 := credentialDeliveryV2.Load()
	enforced := d.Enforced(v2)
	outcome := "refused"
	if !enforced {
		outcome = "warned"
	}
	if fn := credentialDecisionAuditor.Load(); fn != nil && db != nil && m.id != "" {
		(*fn)(ctx, db, m.id, map[string]any{
			"outcome":    outcome,
			"mode":       string(d.Mode),
			"reason":     d.Reason,
			"part":       string(creddelivery.PartValue),
			"consumer":   string(consumer),
			"purpose":    "routine_step",
			"enforced":   enforced,
			"deliveryV2": v2,
		})
	}
	if !enforced {
		slog.Default().Warn("credential delivery would be refused under credentials.delivery_v2; delivered for compatibility",
			"credential_id", m.id, "consumer", string(consumer), "reason", d.Reason)
		return nil
	}
	return &CredentialDeliveryRefusedError{CredentialID: m.id, Name: m.name, Consumer: consumer, Reason: d.Reason}
}
