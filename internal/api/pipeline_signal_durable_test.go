package api

// Durable wait:event delivery through the HTTP signal endpoint (#1409).
//
// SignalRun used to deliver ONLY through the in-memory SignalRegistry —
// nothing durable, so a signal aimed at a run that had already parked
// (no live goroutine registered) or a process restart between park and
// delivery would 404 or vanish silently. This test drives the real
// endpoint end-to-end: a top-level wait:event step parks the run, the
// HTTP signal call durably delivers + un-parks it via
// Executor.ResumeAfterSignal, and the run completes with the delivered
// payload as the step's output.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const signalEventWaitDSL = `{
  "dsl_version": "1.0",
  "name": "event-wait",
  "steps": [
    {"id": "gate", "type": "wait", "wait": {"kind": "event", "event_type": "approve"}, "timeout_seconds": 3600}
  ]
}`

func TestSignalRun_DeliversDurably_ResumesParkedRun(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	logger := testLogger()
	h := NewPipelineHandler(db, logger, nil, nil)
	h.SetRunner(&stubRunner{output: "unused"})
	h.SetRunStore(pipeline.NewRunStore(db))
	h.SetSignalRegistry(pipeline.NewSignalRegistry())

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`
		INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash, created_at, updated_at, last_test_run_at)
		VALUES ('pln_evt', ?, 'event-wait', 'event-wait', ?, 'hash', ?, ?, ?)`,
		wsID, signalEventWaitDSL, now, now, now); err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}

	res, err := h.newExecutor().Run(context.Background(), pipeline.RunInput{
		PipelineID:  "pln_evt",
		WorkspaceID: wsID,
		Mode:        pipeline.ModeRun,
		// Only a run of a known start may be signalled.
		TriggeredVia: pipeline.TriggeredViaManual, InvokingUserID: userID,
	})
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	if res.Status != "WAITING" {
		t.Fatalf("status = %q, want WAITING (top-level wait:event must park)", res.Status)
	}

	body := `{"event_type":"approve","payload":"approved-by-test"}`
	req := httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/pipeline-runs/"+res.RunID+"/signal", strings.NewReader(body))
	req.SetPathValue("runId", res.RunID)
	req = withWorkspaceCtx(req, wsID)
	rr := httptest.NewRecorder()
	h.SignalRun(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["delivered"] != true {
		t.Errorf("delivered = %v, want true", resp["delivered"])
	}

	runStore := pipeline.NewRunStore(db)
	deadline := time.Now().Add(3 * time.Second)
	var rec *pipeline.RunRecord
	for time.Now().Before(deadline) {
		rec, err = runStore.Get(context.Background(), res.RunID)
		if err != nil {
			t.Fatalf("get run: %v", err)
		}
		if rec.Status == "completed" || rec.Status == "failed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rec.Status != "completed" {
		t.Fatalf("final run status = %q (error=%q), want completed", rec.Status, rec.ErrorMessage)
	}
	// Step outputs live in the normalized pipeline_run_step_outputs table
	// (#1411), read via GetStepOutputs — the same source resume restores from;
	// the legacy step_outputs_json blob is no longer written on the hot path.
	outputs, err := runStore.GetStepOutputs(context.Background(), res.RunID)
	if err != nil {
		t.Fatalf("get step outputs: %v", err)
	}
	if outputs["gate"] != "approved-by-test" {
		t.Errorf("gate step output = %q, want approved-by-test", outputs["gate"])
	}
}

// TestSignalRun_NoWaitingRun_Returns404 pins the existing "nothing to
// deliver to" contract: durable Deliver reports armed=false (no pending
// wait row), the in-memory registry also has nothing live, so the
// endpoint still 404s exactly as before #1409.
func TestSignalRun_NoWaitingRun_Returns404(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	logger := testLogger()
	h := NewPipelineHandler(db, logger, nil, nil)
	h.SetRunStore(pipeline.NewRunStore(db))
	h.SetSignalRegistry(pipeline.NewSignalRegistry())

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.Exec(`
		INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash, created_at, updated_at, last_test_run_at)
		VALUES ('pln_x', ?, 'x', 'x', '{"name":"x","steps":[]}', 'hash', ?, ?, ?)`,
		wsID, now, now, now); err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, pipeline_slug, status, mode, started_at, step_outputs_json, inputs_json, triggered_via, invoking_user_id, created_at, updated_at)
		VALUES ('run_idle', ?, 'pln_x', 'x', 'running', 'run', ?, '{}', '{}', 'manual', ?, ?, ?)`,
		wsID, now, userID, now, now); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	body := `{"event_type":"approve","payload":"x"}`
	req := httptest.NewRequest("POST", "/api/v1/workspaces/"+wsID+"/pipeline-runs/run_idle/signal", strings.NewReader(body))
	req.SetPathValue("runId", "run_idle")
	req = withWorkspaceCtx(req, wsID)
	rr := httptest.NewRecorder()
	h.SignalRun(rr, req)

	if rr.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404; body=%s", rr.Code, rr.Body.String())
	}
}

func TestSignalRun_ExpiredEventWaitRejectsDelivery(t *testing.T) {
	h, wsID := newTopicSignalHandler(t)
	seedTopicPipeline(t, h, "pln_expired_signal", wsID)
	runID := parkRun(t, h, "pln_expired_signal", wsID)
	if _, err := h.db.Exec(`UPDATE pipeline_runs SET triggered_via='manual',invoking_user_id=(SELECT user_id FROM workspace_members WHERE workspace_id=?) WHERE id=?`, wsID, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`UPDATE pipeline_signal_waits SET timeout_at=? WHERE run_id=?`, tsformat.Format(time.Now().Add(-time.Minute)), runID); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/signal", strings.NewReader(`{"event_type":"mission.status_change","payload":"too-late"}`))
	req.SetPathValue("runId", runID)
	req = withWorkspaceCtx(req, wsID)
	rr := httptest.NewRecorder()
	h.SignalRun(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expired delivery HTTP %d: %s", rr.Code, rr.Body.String())
	}
	rr = postTopicSignal(t, h, wsID, `{"event_type":"mission.status_change","payload":"too-late"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("topic HTTP %d: %s", rr.Code, rr.Body.String())
	}
	var result struct {
		Delivered int `json:"delivered"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil || result.Delivered != 0 {
		t.Fatalf("expired topic result=%+v err=%v", result, err)
	}
	stop := pipeline.StartEventWaitSweeper(context.Background(), h.db, h.newExecutor(), nil, h.logger, 10*time.Millisecond)
	defer stop()
	if rec := awaitRunStatus(t, h.runStore, runID); rec.Status != pipeline.RunStatusFailed || !strings.Contains(rec.ErrorMessage, "timed out") {
		t.Fatalf("expired run: %+v", rec)
	}
}
