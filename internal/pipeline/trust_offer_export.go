package pipeline

import (
	"context"
	"database/sql"
)

// StandingTrustOffer is the "Always allow" offer for one pending approval
// gate, computed exactly as the Inbox card's trust_offer is (trustOffer):
// never for a held action (NoStandingTrust), a gate with a decision form, a
// run without a pinned routine definition or a strict crew, and only once the
// same gate on the same definition was approved TrustOfferThreshold times.
type StandingTrustOffer struct {
	Eligible       bool
	PipelineID     string
	StepID         string
	DefinitionHash string
	PriorApprovals int
	Threshold      int
}

// OfferStandingTrust answers whether a standing grant may be offered for the
// gate stepID of pipelineRunID. It only reads; the grant itself is recorded
// by the routine trust endpoint (POST .../pipelines/{slug}/trust).
func OfferStandingTrust(ctx context.Context, db *sql.DB, workspaceID, pipelineRunID, stepID string, hasDecisionForm bool) StandingTrustOffer {
	// A read-only view of the store: no listeners, no sweeper.
	s := &SQLWaitpointStore{db: db, trust: NewTrustGrantStore(db)}
	req := WaitpointApprovalRequest{WorkspaceID: workspaceID, PipelineRunID: pipelineRunID, StepID: stepID, NoStandingTrust: IsCrewshipApprovalStepKey(stepID)}
	if hasDecisionForm {
		req.DecisionForm = &DecisionForm{}
	}
	offer := s.trustOffer(ctx, req, s.routineTrust(ctx, req))
	out := StandingTrustOffer{StepID: stepID}
	out.Eligible, _ = offer["eligible"].(bool)
	out.PriorApprovals, _ = offer["prior_approvals"].(int)
	if !out.Eligible {
		return StandingTrustOffer{StepID: stepID, PriorApprovals: out.PriorApprovals}
	}
	out.PipelineID, _ = offer["pipeline_id"].(string)
	out.DefinitionHash, _ = offer["definition_hash"].(string)
	out.Threshold, _ = offer["threshold"].(int)
	return out
}
