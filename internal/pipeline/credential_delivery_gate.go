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
	if e.Reason == reasonGitHubBroker {
		return fmt.Sprintf("credential %q was refused: %s", e.Name, githubBrokerHint)
	}
	return fmt.Sprintf("credential delivery refused: %q (%s) to %s: %s", e.Name, e.CredentialID, e.Consumer, e.Reason)
}

// templatedDestinationHint is the refusal hint for a step whose URL lets a
// template choose the scheme, host or port.
const templatedDestinationHint = "the step's URL takes its host from a template, so a step approval does not cover it: " +
	"bind the credential to the hosts it may go to (a SEALED credential also needs an owner or admin to approve the step), " +
	"or write the scheme and host literally"

// refusalHint tells the person reading a step error what to do about a
// refusal.
func refusalHint(reason string) string {
	const approveStep = "an owner or admin must approve this routine step (save, approve or enable the routine as owner or admin)"
	switch reason {
	case reasonGitHubBroker:
		return githubBrokerHint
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
	// templatedOrigin: the step's URL lets a template choose the origin, so
	// the step approval counts only together with the host approval.
	templatedOrigin bool
}

// stepDestinationApproval decides what approves sending credential
// credentialID to target, the rendered request of a routine http step.
//
//   - host: the credential is bound to approved hosts and the request's host
//     is one of them (checked by the resolver before this).
//   - step: an OWNER/ADMIN approved this saved routine's step with this exact
//     credential definition (URL as written, type, injection) and this
//     credential (fourth security review, #4: a different credential of the
//     same type needs its own approval), AND the destination is the one the
//     admin saw: the origin the step's URL names literally. When a template
//     chooses the scheme, host or port (#3), the step approval counts only if
//     the rendered host is also one of the credential's approved hosts, so a
//     run input or a webhook payload never picks where a SEALED credential
//     goes.
func stepDestinationApproval(ctx context.Context, db *sql.DB, workspaceID, credentialID string, target *credentialTarget) (destinationApproval, error) {
	literal, isLiteral := target.step.LiteralOrigin()
	a := destinationApproval{host: target.bound, templatedOrigin: !isLiteral}
	row, err := routineStepApproved(ctx, db, workspaceID, target.pipelineID, credentialID, target.step)
	if err != nil || !row {
		return a, err
	}
	if isLiteral {
		a.step = literal == target.origin
	} else {
		a.step = target.bound
	}
	return a, nil
}

// routineStepApproved reports whether an OWNER/ADMIN approved the saved
// routine pipelineID's http step with credential definition step, sending
// the credential credentialID. An unsaved draft (pipelineID "") has no
// approval.
func routineStepApproved(ctx context.Context, db *sql.DB, workspaceID, pipelineID, credentialID string, step HTTPCredentialStep) (bool, error) {
	if pipelineID == "" || credentialID == "" {
		return false, nil
	}
	var one int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM routine_http_credential_approvals
		WHERE pipeline_id = ? AND workspace_id = ? AND credential_id = ? AND credential_type = ? AND url_template = ?
		  AND inject_as = ? AND header_name = ? AND query_name = ? LIMIT 1`,
		pipelineID, workspaceID, credentialID, step.CredentialType, step.URLTemplate,
		step.InjectAs, step.HeaderName, step.QueryName).Scan(&one)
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
	if refusedByGitHubBroker(m) {
		if fn := credentialDecisionAuditor.Load(); fn != nil && db != nil && m.id != "" {
			(*fn)(ctx, db, m.id, map[string]any{"outcome": "refused", "reason": reasonGitHubBroker, "consumer": string(consumer), "purpose": "routine_step", "enforced": true})
		}
		return &CredentialDeliveryRefusedError{CredentialID: m.id, Name: m.name, Consumer: consumer, Reason: reasonGitHubBroker}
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
			"outcome":               outcome,
			"mode":                  string(d.Mode),
			"reason":                d.Reason,
			"part":                  string(creddelivery.PartValue),
			"consumer":              string(consumer),
			"purpose":               "routine_step",
			"enforced":              enforced,
			"deliveryV2":            v2,
			"templated_destination": approval.templatedOrigin,
		})
	}
	if !enforced {
		slog.Default().Warn("credential delivery would be refused under credentials.delivery_v2; delivered for compatibility",
			"credential_id", m.id, "consumer", string(consumer), "reason", d.Reason)
		return nil
	}
	return &CredentialDeliveryRefusedError{CredentialID: m.id, Name: m.name, Consumer: consumer, Reason: d.Reason}
}
