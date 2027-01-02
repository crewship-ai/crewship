package api

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func costEstimateFor(t *testing.T, h *PipelineHandler, user, ws, slug, role string) (int, routineCostEstimate, string) {
	t.Helper()
	r := withAuthCtx(withWorkspaceCtx(httptest.NewRequest("GET", "/x", nil), ws), user, role)
	r.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	h.RoutineCostEstimate(w, r)
	var out routineCostEstimate
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Body.String()
}

func saveDraftFor(t *testing.T, h *PipelineHandler, user, ws, slug, def string) {
	t.Helper()
	r := withAuthCtx(withWorkspaceCtx(httptest.NewRequest("POST", "/x", strings.NewReader(
		`{"slug":"`+slug+`","document":{"slug":"`+slug+`","name":"N","definition":`+def+`}}`)), ws), user, "MANAGER")
	w := httptest.NewRecorder()
	h.SaveDraft(w, r)
	if w.Code != 200 {
		t.Fatalf("save draft: %d %s", w.Code, w.Body)
	}
}

// K5: a new draft is estimated from its step agents' recorded runs; a step
// agent with no recorded run makes it unknown (null), never a guess.
func TestRoutineCostEstimate_DraftFromAgentHistory(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	execOrFatal(t, h.db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('ce-crew', ?, 'C', 'ce-crew')`, ws)
	execOrFatal(t, h.db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('ce-a', ?, 'ce-crew', 'A', 'writer'), ('ce-b', ?, 'ce-crew', 'B', 'fresh')`, ws, ws)
	for i, cost := range []string{"0.10", "0.30"} {
		execOrFatal(t, h.db, `INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, ts, entry_type, actor_type, summary, payload)
			VALUES (?, ?, 'ce-crew', 'ce-a', ?, 'run.completed', 'orchestrator', 'done', ?)`,
			"ce-j"+cost, ws, "2026-12-0"+string(rune('1'+i))+"T10:00:00.000Z", `{"metadata":{"total_cost_usd":`+cost+`}}`)
	}

	saveDraftFor(t, h, user, ws, "digest", `{"name":"digest","steps":[{"id":"fetch","type":"http","http":{"url":"https://example.test"}},{"id":"write","type":"agent_run","agent_slug":"writer","prompt":"x"}]}`)
	code, est, body := costEstimateFor(t, h, user, ws, "digest", "OWNER")
	if code != 200 || est.Method != "agent_history" || est.EstimateUSD == nil || *est.EstimateUSD != 0.2 || est.SampleRuns != 2 {
		t.Fatalf("agent history estimate %d %s", code, body)
	}
	if est.Basis != "The usual cost of the routine's agent step, from that agent's recent runs." {
		t.Fatalf("one agent step basis %q", est.Basis)
	}

	saveDraftFor(t, h, user, ws, "two", `{"name":"two","steps":[{"id":"write","type":"agent_run","agent_slug":"writer","prompt":"x"},{"id":"new","type":"agent_run","agent_slug":"fresh","prompt":"y"}]}`)
	_, est, body = costEstimateFor(t, h, user, ws, "two", "OWNER")
	if est.Method != "unknown" || est.EstimateUSD != nil || len(est.UnknownSteps) != 1 || est.UnknownSteps[0] != "new" || !strings.Contains(body, `"estimate_usd":null`) {
		t.Fatalf("unknown estimate %s", body)
	}

	saveDraftFor(t, h, user, ws, "plain", `{"name":"plain","steps":[{"id":"fetch","type":"http","http":{"url":"https://example.test"}}]}`)
	_, est, body = costEstimateFor(t, h, user, ws, "plain", "OWNER")
	if est.Method != "no_model_steps" || est.EstimateUSD == nil || *est.EstimateUSD != 0 {
		t.Fatalf("no model steps %s", body)
	}

	// Below admin the figure is left out; the method still says how.
	code, _, body = costEstimateFor(t, h, user, ws, "digest", "MANAGER")
	if code != 200 || strings.Contains(body, "estimate_usd") || !strings.Contains(body, `"method":"agent_history"`) {
		t.Fatalf("manager response %d %s", code, body)
	}
}

// With recorded runs of the routine itself, those win.
func TestRoutineCostEstimate_RecentRoutineRuns(t *testing.T) {
	h, user, ws := newPipelineHandlerForCRUDTest(t)
	execOrFatal(t, h.db, `INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash, created_at, updated_at)
		VALUES ('ce-p', ?, 'weekly', 'weekly', '{"name":"weekly","steps":[]}', 'h', datetime('now'), datetime('now'))`, ws)
	for i, cost := range []float64{1, 2, 3} {
		execOrFatal(t, h.db, `INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, pipeline_slug, status, mode, started_at, step_outputs_json, cost_usd, duration_ms, triggered_via, inputs_json)
			VALUES (?, ?, 'ce-p', 'weekly', 'completed', 'run', datetime('now'), '{}', ?, 1, 'manual', '{}')`, "ce-r"+string(rune('a'+i)), ws, cost)
	}
	execOrFatal(t, h.db, `INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, pipeline_slug, status, mode, started_at, step_outputs_json, cost_usd, duration_ms, triggered_via, inputs_json)
		VALUES ('ce-fail', ?, 'ce-p', 'weekly', 'failed', 'run', datetime('now'), '{}', 50, 1, 'manual', '{}')`, ws)
	_, est, body := costEstimateFor(t, h, user, ws, "weekly", "ADMIN")
	if est.Method != "recent_runs" || est.EstimateUSD == nil || *est.EstimateUSD != 2 || est.SampleRuns != 3 {
		t.Fatalf("recent runs %s", body)
	}
	if est.Basis != "The average cost of this routine's last 3 finished runs." {
		t.Fatalf("recent runs basis %q", est.Basis)
	}
}

// The basis sentence is read as a tooltip: singular for one, natural wording.
func TestRoutineCostEstimate_BasisWording(t *testing.T) {
	for _, tc := range []struct{ got, want string }{
		{recentRunsBasis(1), "The cost of this routine's last finished run."},
		{recentRunsBasis(5), "The average cost of this routine's last 5 finished runs."},
		{agentHistoryBasis(1), "The usual cost of the routine's agent step, from that agent's recent runs."},
		{agentHistoryBasis(3), "The usual cost of the routine's 3 agent steps added together, each from its agent's recent runs."},
	} {
		if tc.got != tc.want {
			t.Errorf("basis %q, want %q", tc.got, tc.want)
		}
		if strings.Contains(tc.got, "Sum over") || strings.Contains(tc.got, " 1 ") {
			t.Errorf("clunky basis %q", tc.got)
		}
	}
}
