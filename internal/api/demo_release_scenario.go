package api

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/crewship-ai/crewship/internal/harbormaster"
)

// The only target of these reviews is a local release sample. The approval
// decision and the sample transition commit together in SQLite.
func (r *Router) requestDemoRelease(ctx context.Context, key, owner string, version int) (string, bool, error) {
	ws := r.demoWorkspace
	_, err := r.db.ExecContext(ctx, `INSERT INTO demo_release_samples(workspace_id,scenario,version,approval_id) VALUES(?,?,?,?) ON CONFLICT(workspace_id,scenario,version) DO NOTHING`, ws, key, version, "ap_demo_"+generateCUID())
	if err != nil {
		return "", false, err
	}
	var id, state string
	err = r.db.QueryRowContext(ctx, `SELECT approval_id,state FROM demo_release_samples WHERE workspace_id=? AND scenario=? AND version=?`, ws, key, version).Scan(&id, &state)
	if err != nil {
		return "", false, err
	}
	existing, err := harbormaster.Get(ctx, r.db, ws, id)
	if err != nil {
		return "", false, err
	}
	if existing != nil {
		if string(existing.Kind) != key {
			return "", false, fmt.Errorf("unexpected approval kind")
		}
		if version == 1 && state != "draft" {
			return "", false, nil
		}
		if state == "draft" && (existing.Status != harbormaster.StatusPending || existing.TimeoutAt == nil || !existing.TimeoutAt.After(time.Now())) {
			return "", false, nil
		}
		return id, false, nil
	}
	if state != "draft" {
		return "", false, fmt.Errorf("reviewed sample has no approval")
	}
	evaluator := harbormaster.NewEvaluatorWithDefaults()
	args := map[string]any{}
	tool := "publish_demo_sample"
	switch key {
	case "destructive_op":
		tool = "delete_demo_sample"
	case "cost_threshold":
		args["cost_estimate_usd"] = 11
	case "target_environment":
		args["environment"] = "demo-production-label"
	case "custom":
		evaluator = harbormaster.NewEvaluator(harbormaster.RuleMatcher{Name: "review-demo-sample", ToolPattern: regexp.MustCompile("^publish_demo_sample$"), MapsToKind: harbormaster.KindCustom})
	default:
		return "", false, fmt.Errorf("unknown release scenario")
	}
	// Reward history may promote async to sync. Leave the persisted request
	// available for its normal decision even when this HTTP caller stops waiting.
	gateCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	decision, err := harbormaster.Gate(gateCtx, r.db, r.journal, evaluator, harbormaster.GateInput{Mode: harbormaster.ModeAsync, RequestID: id, Tool: tool, Args: args, WorkspaceID: ws, RequestedBy: owner, Correlation: map[string]any{"demo_sample": id}})
	if err != nil {
		return "", false, err
	}
	if decision.RequestID != id || string(decision.Kind) != key {
		return "", false, fmt.Errorf("sample was not gated")
	}
	return id, true, nil
}
