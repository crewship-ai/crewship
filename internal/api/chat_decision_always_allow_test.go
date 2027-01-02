package api

import (
	"fmt"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// seedPriorGateApprovals records n approved runs of the rig's gate on the same
// routine definition, the history the Inbox's trust offer also requires.
func seedPriorGateApprovals(t *testing.T, d waitpointCardRig, n int) {
	t.Helper()
	store := pipeline.NewSQLWaitpointStore(d.f.h.db)
	t.Cleanup(store.Close)
	for i := range n {
		run := fmt.Sprintf("prior-run-%d", i)
		execOrFatal(t, d.f.h.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,definition_hash) VALUES(?,?,'card-recipe','card-recipe','succeeded','2026-10-15T08:00:00Z','h2')`, run, d.f.workspace)
		token, err := store.CreateApproval(t.Context(), pipeline.WaitpointApprovalRequest{WorkspaceID: d.f.workspace, PipelineRunID: run, StepID: "review", Prompt: "When should this run?", TimeoutSec: 3600})
		if err != nil {
			t.Fatal(err)
		}
		execOrFatal(t, d.f.h.db, `UPDATE pipeline_waitpoints SET status='approved' WHERE token=?`, token)
	}
}

func TestChatDecisionAlwaysAllowOfferedOnlyWhenTheRuleAllows(t *testing.T) {
	d := newWaitpointCardRig(t, nil)
	execOrFatal(t, d.f.h.db, `UPDATE pipeline_runs SET definition_hash='h2' WHERE id='card-pipeline-run'`)
	if card := d.read(t).Decision; card.CanAlwaysAllow || card.AlwaysAllow != nil {
		t.Fatalf("offered before the gate was approved %d times: %+v", pipeline.TrustOfferThreshold, card)
	}
	seedPriorGateApprovals(t, d, pipeline.TrustOfferThreshold)
	card := d.read(t).Decision
	if !card.CanAlwaysAllow || card.AlwaysAllow == nil {
		t.Fatalf("no offer after %d approvals: %+v", pipeline.TrustOfferThreshold, card)
	}
	if got := *card.AlwaysAllow; got.Kind != "routine_gate" || got.ScopeLabel != "card-recipe" || got.PipelineSlug != "card-recipe" || got.StepID != "review" || got.DefinitionHash != "h2" || got.PriorApprovals != pipeline.TrustOfferThreshold {
		t.Fatalf("offer %+v", got)
	}

	// A role that may not record a standing approval is not offered one.
	execOrFatal(t, d.f.h.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, d.f.workspace, d.f.user)
	d.a = recaptureAudience(t, d)
	if card := d.read(t).Decision; card.CanAlwaysAllow || card.AlwaysAllow != nil {
		t.Fatalf("a MEMBER is offered a standing approval: %+v", card)
	}
}

func TestChatDecisionAlwaysAllowNeverForFormsOrHeldActions(t *testing.T) {
	form := newWaitpointCardRig(t, waitpointCardForm())
	execOrFatal(t, form.f.h.db, `UPDATE pipeline_runs SET definition_hash='h2' WHERE id='card-pipeline-run'`)
	seedPriorGateApprovals(t, form, pipeline.TrustOfferThreshold)
	if card := form.read(t).Decision; card.CanAlwaysAllow {
		t.Fatalf("a decision form offered a standing approval: %+v", card)
	}
	held := pipeline.CrewshipApprovalStepKey("create", pipeline.CrewshipApprovalBinding("op", "issue.create", map[string]any{"title": "x"}))
	if offer := pipeline.OfferStandingTrust(t.Context(), form.f.h.db, form.f.workspace, "card-pipeline-run", held, false); offer.Eligible {
		t.Fatalf("a held action is offered a standing approval: %+v", offer)
	}
}
