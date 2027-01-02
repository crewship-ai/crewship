package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A run the provider answered with 401 marks the agent's model credential as
// rejected in readiness, as a failed `credential test` does, and only then:
// not for a credential the agent is not delivered, not when the value was
// replaced during the run, not when a crew- or workspace-bound token says
// so, and not for any other failure. A later passing
// check clears it.
func TestRunRejection_MarksTheModelCredential(t *testing.T) {
	db, userID, wsID, crewID, agentID := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-5")
	acrCredential(t, db, wsID, userID, "cr-key", "Model key", "API_KEY", "ANTHROPIC")
	acrCredential(t, db, wsID, userID, "cr-other", "Other key", "API_KEY", "ANTHROPIC")
	execOrFatal(t, db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('g1', ?, 'cr-key', 'ANTHROPIC_API_KEY')`, agentID)
	past := tsformat.Format(time.Now().Add(-time.Hour))
	execOrFatal(t, db, `UPDATE credentials SET updated_at = ?`, past)
	h := &InternalHandler{db: db, logger: newTestLogger(), journal: &emitRecorder{}}

	runAs := func(ctx context.Context, runID string, md map[string]any) {
		t.Helper()
		execOrFatal(t, db, `INSERT INTO journal_entries (id, workspace_id, agent_id, entry_type, severity, actor_type, summary, trace_id, ts)
			VALUES (?, ?, ?, 'run.started', 'info', 'sidecar', 'started', ?, ?)`, "je-"+runID, wsID, agentID, runID, tsformat.Format(time.Now().Add(-time.Minute)))
		body, _ := json.Marshal(map[string]any{"status": "FAILED", "error_message": "401", "metadata": md})
		req := httptest.NewRequest(http.MethodPatch, "/x", bytes.NewReader(body)).WithContext(ctx)
		req.SetPathValue("runId", runID)
		rec := httptest.NewRecorder()
		h.UpdateRun(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("update run %s: %d %s", runID, rec.Code, rec.Body.String())
		}
	}
	run := func(runID string, md map[string]any) { t.Helper(); runAs(context.Background(), runID, md) }
	rejected := func() string {
		t.Helper()
		code, out, body := acrGet(t, db, wsID, agentID, "OWNER")
		if code != http.StatusOK || out.ModelCredential.State != "ready" || out.ModelCredential.CredentialID != "cr-key" {
			t.Fatalf("readiness %d: %s", code, body)
		}
		return out.ModelCredential.Rejected
	}

	run("run-other-failure", map[string]any{"reason": "run_record_incomplete", "credential_id": "cr-key"})
	run("run-not-delivered", map[string]any{"reason": "model_credential_rejected", "credential_id": "cr-other"})
	run("run-foreign", map[string]any{"reason": "model_credential_rejected", "credential_id": "no-such-credential"})
	// A crew-bound token (a container) may finish its own run, but its word
	// that the shared model credential was refused is not taken.
	crewCtx := context.WithValue(context.WithValue(context.Background(), ctxInternalTokenWS, wsID), ctxInternalTokenCrew, crewID)
	runAs(crewCtx, "run-crew-token", map[string]any{"reason": "model_credential_rejected", "credential_id": "cr-key"})
	runAs(context.WithValue(context.Background(), ctxInternalTokenWS, wsID), "run-ws-token", map[string]any{"reason": "model_credential_rejected", "credential_id": "cr-key"})
	if got := rejected(); got != "" {
		t.Fatalf("a refusal was noted that does not concern the agent's credential: %q", got)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM credential_audit WHERE event_type = 'RUN_REJECTED'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("RUN_REJECTED rows = %d, %v", n, err)
	}

	// The value was replaced after the run started: the refused value is gone.
	execOrFatal(t, db, `UPDATE credentials SET updated_at = ? WHERE id = 'cr-key'`, tsformat.Format(time.Now()))
	run("run-rotated", map[string]any{"reason": "model_credential_rejected", "credential_id": "cr-key"})
	if got := rejected(); got != "" {
		t.Fatalf("a refusal of a value replaced during the run was noted: %q", got)
	}

	execOrFatal(t, db, `UPDATE credentials SET updated_at = ? WHERE id = 'cr-key'`, past)
	run("run-401", map[string]any{"reason": "model_credential_rejected", "credential_id": "cr-key"})
	if got := rejected(); got != "401 during run run-401" {
		t.Fatalf("rejected = %q", got)
	}
	var meta string
	if err := db.QueryRow(`SELECT metadata_json FROM credential_audit WHERE event_type = 'RUN_REJECTED'`).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(meta, "value-of-cr-key") || !strings.Contains(meta, `"run_id":"run-401"`) {
		t.Fatalf("audit metadata = %s", meta)
	}

	// A passing check of the same value clears it.
	var enc string
	if err := db.QueryRow(`SELECT encrypted_value FROM credentials WHERE id = 'cr-key'`).Scan(&enc); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, db, `INSERT INTO credential_audit (id, credential_id, workspace_id, event_type, metadata_json, occurred_at)
		VALUES ('au-pass', 'cr-key', ?, 'TEST', ?, ?)`, wsID,
		`{"supported":true,"valid":true,"status":200,"value_version":"`+credentialValueVersion(enc)+`"}`,
		time.Now().UTC().Add(time.Minute).Format(time.RFC3339))
	if got := rejected(); got != "" {
		t.Fatalf("a passing check did not clear the refusal: %q", got)
	}
}
