package api

import (
	"context"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatentities"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// K3 "Always allow in <place>" on a chat decision card.
//
// The only standing approval rule Crewship has is a routine gate's trust
// grant (pipeline_trust.go, waitpoint_trust_grants): one gate of one routine,
// pinned to the routine definition it was granted for, consumed when the gate
// next asks. A chat waitpoint card offers it under the same conditions the
// Inbox card's trust_offer does (pipeline.OfferStandingTrust), and only to a
// viewer whose role may record it (MANAGER+, the trust route's roleCreate).
// Run approvals and escalations have no such rule, so they never offer it.

// withAlwaysAllow adds the offer to a pending waitpoint card when it holds.
func (r *Router) withAlwaysAllow(ctx context.Context, a chataudience.Receipt, s waitpointDecisionSource, p ChatCardProjection) ChatCardProjection {
	d := p.Ref.Decision
	if d == nil || d.Status != "pending" || len(d.AllowedActions) < 2 || s.Form != "" {
		return p
	}
	var role string
	if err := r.db.QueryRowContext(ctx, `SELECT role FROM workspace_members WHERE id=? AND access_mode='trusted'`, a.MemberID).Scan(&role); err != nil || !canRole(role, "create") {
		return p
	}
	offer := pipeline.OfferStandingTrust(ctx, r.db, a.WorkspaceID, s.PipelineRun, s.StepID, false)
	if !offer.Eligible {
		return p
	}
	var name, slug string
	if err := r.db.QueryRowContext(ctx, `SELECT name, slug FROM pipelines WHERE id=? AND workspace_id=?`, offer.PipelineID, a.WorkspaceID).Scan(&name, &slug); err != nil || slug == "" {
		return p
	}
	label := inbox.CleanTitle(inbox.RedactSecrets(strings.TrimSpace(name)), 120, slug)
	card := *d
	card.CanAlwaysAllow = true
	card.AlwaysAllow = &chatentities.DecisionAlwaysAllow{Kind: "routine_gate", ScopeLabel: label, PipelineSlug: slug, StepID: offer.StepID, DefinitionHash: offer.DefinitionHash, PriorApprovals: offer.PriorApprovals}
	p.Ref.Decision = &card
	return p
}
