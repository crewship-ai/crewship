package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Routine cost estimate (Chat v5 K5): what one run of a routine is likely to
// cost, for the routine proposal card. Only recorded spend feeds it, never a
// token guess:
//
//   - recent_runs: the average cost of the routine's last finished runs
//     (real and test runs), when it has any with a recorded cost.
//   - agent_history: otherwise, the sum over the routine's agent_run steps of
//     the average cost of each step agent's last finished runs. Steps that
//     call no model (http, code, wait, transform, notify, script, query,
//     crewship) add nothing.
//   - no_model_steps: the routine has no step that calls a model; 0.
//   - unknown: anything else — a step agent without recorded runs, a foreach
//     (item count unknown) or call_pipeline step. estimate_usd is null.
//
// estimate_usd is a cost field: owners and admins see it, every other role
// gets the response without it (costvis).

const (
	costEstimateRoutineRuns = 5
	costEstimateAgentRuns   = 10
)

type routineCostEstimate struct {
	EstimateUSD *float64 `json:"estimate_usd"`
	Method      string   `json:"method"`
	SampleRuns  int      `json:"sample_runs"`
	Basis       string   `json:"basis"`
	// UnknownSteps names the steps that made the estimate unknown.
	UnknownSteps []string `json:"unknown_steps,omitempty"`
}

// RoutineCostEstimate serves GET /api/v1/workspaces/{workspaceId}/pipelines/{slug}/cost-estimate.
func (h *PipelineHandler) RoutineCostEstimate(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "create") {
		return
	}
	est, err := h.estimateRoutineCost(r.Context(), WorkspaceIDFromContext(r.Context()), r.PathValue("slug"))
	if err != nil {
		replyInternalError(w, h.logger, "routine cost estimate", err)
		return
	}
	writeCostAwareJSON(w, r, http.StatusOK, est)
}

func roundCents4(v float64) *float64 {
	v = math.Round(v*10000) / 10000
	return &v
}

func (h *PipelineHandler) estimateRoutineCost(ctx context.Context, workspaceID, slug string) (routineCostEstimate, error) {
	unknown := routineCostEstimate{Method: "unknown", Basis: "No recorded runs to estimate from yet."}
	var avg sql.NullFloat64
	var n int
	err := h.db.QueryRowContext(ctx, `SELECT AVG(cost_usd), COUNT(*) FROM (
		SELECT cost_usd FROM pipeline_runs
		WHERE workspace_id = ? AND pipeline_slug = ? AND status = 'completed' AND mode IN ('run','test_run') AND cost_usd > 0
		ORDER BY started_at DESC LIMIT ?)`, workspaceID, slug, costEstimateRoutineRuns).Scan(&avg, &n)
	if err != nil {
		return unknown, fmt.Errorf("recent routine runs: %w", err)
	}
	if n > 0 && avg.Valid {
		return routineCostEstimate{EstimateUSD: roundCents4(avg.Float64), Method: "recent_runs", SampleRuns: n,
			Basis: recentRunsBasis(n)}, nil
	}

	definition, authorCrew, err := h.routineDefinitionForEstimate(ctx, workspaceID, slug)
	if err != nil || len(definition) == 0 {
		return unknown, err
	}
	var dsl struct {
		Steps []struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			AgentSlug string `json:"agent_slug"`
		} `json:"steps"`
	}
	if json.Unmarshal(definition, &dsl) != nil || len(dsl.Steps) == 0 {
		return unknown, nil
	}
	total, samples, modelSteps := 0.0, 0, 0
	var unknownSteps []string
	for _, s := range dsl.Steps {
		switch pipeline.StepType(s.Type) {
		case pipeline.StepAgentRun:
			modelSteps++
			cost, runs, err := h.agentAverageRunCost(ctx, workspaceID, authorCrew, s.AgentSlug)
			if err != nil {
				return unknown, err
			}
			if runs == 0 {
				unknownSteps = append(unknownSteps, s.ID)
				continue
			}
			total += cost
			samples += runs
		case pipeline.StepForeach, pipeline.StepCallPipeline:
			modelSteps++
			unknownSteps = append(unknownSteps, s.ID)
		}
	}
	if len(unknownSteps) > 0 {
		unknown.UnknownSteps = unknownSteps
		unknown.Basis = "Some steps have no recorded runs to estimate from."
		return unknown, nil
	}
	if modelSteps == 0 {
		zero := 0.0
		return routineCostEstimate{EstimateUSD: &zero, Method: "no_model_steps", Basis: "No step in this routine calls a model."}, nil
	}
	return routineCostEstimate{EstimateUSD: roundCents4(total), Method: "agent_history", SampleRuns: samples,
		Basis: agentHistoryBasis(modelSteps)}, nil
}

// recentRunsBasis is the "recent_runs" basis sentence, singular for one run.
func recentRunsBasis(runs int) string {
	if runs == 1 {
		return "The cost of this routine's last finished run."
	}
	return fmt.Sprintf("The average cost of this routine's last %d finished runs.", runs)
}

// agentHistoryBasis is the "agent_history" basis sentence, singular for one
// agent step.
func agentHistoryBasis(steps int) string {
	if steps == 1 {
		return "The usual cost of the routine's agent step, from that agent's recent runs."
	}
	return fmt.Sprintf("The usual cost of the routine's %d agent steps added together, each from its agent's recent runs.", steps)
}

// routineDefinitionForEstimate is the draft's definition when there is one,
// else the published definition.
func (h *PipelineHandler) routineDefinitionForEstimate(ctx context.Context, workspaceID, slug string) (json.RawMessage, string, error) {
	if d, err := h.store.GetDraft(ctx, workspaceID, slug); err == nil && d != nil && len(d.Document) > 0 {
		var doc struct {
			Definition   json.RawMessage `json:"definition"`
			AuthorCrewID string          `json:"author_crew_id"`
		}
		if json.Unmarshal(d.Document, &doc) == nil && len(doc.Definition) > 0 {
			return doc.Definition, doc.AuthorCrewID, nil
		}
	} else if err != nil {
		return nil, "", fmt.Errorf("load draft: %w", err)
	}
	p, err := h.store.GetBySlug(ctx, workspaceID, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("load routine: %w", err)
	}
	return json.RawMessage(p.DefinitionJSON), p.AuthorCrewID, nil
}

// agentAverageRunCost is the average CLI-reported cost of an agent's last
// finished runs. A slug used in several crews resolves to the author crew's
// agent first, as the executor does.
func (h *PipelineHandler) agentAverageRunCost(ctx context.Context, workspaceID, authorCrew, agentSlug string) (float64, int, error) {
	if agentSlug == "" {
		return 0, 0, nil
	}
	var agentID string
	err := h.db.QueryRowContext(ctx, `SELECT id FROM agents WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL
		ORDER BY (crew_id = ?) DESC, created_at LIMIT 1`, workspaceID, agentSlug, authorCrew).Scan(&agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("resolve step agent: %w", err)
	}
	var avg sql.NullFloat64
	var n int
	err = h.db.QueryRowContext(ctx, `SELECT AVG(c), COUNT(*) FROM (
		SELECT CAST(json_extract(payload, '$.metadata.total_cost_usd') AS REAL) AS c FROM journal_entries
		WHERE workspace_id = ? AND agent_id = ? AND entry_type = 'run.completed'
		  AND CAST(json_extract(payload, '$.metadata.total_cost_usd') AS REAL) > 0
		ORDER BY ts DESC LIMIT ?)`, workspaceID, agentID, costEstimateAgentRuns).Scan(&avg, &n)
	if err != nil {
		return 0, 0, fmt.Errorf("agent run costs: %w", err)
	}
	if n == 0 || !avg.Valid {
		return 0, 0, nil
	}
	return avg.Float64, n, nil
}
