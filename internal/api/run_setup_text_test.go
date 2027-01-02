package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// Runs of earlier versions stored the setup command of a crew and its output as
// their error. Nobody is shown it, an owner included, and a search does not tell
// whether a guess is right. Errors of the steps themselves stay.
func TestOldRunErrorsDoNotShowTheSetupOfACrew(t *testing.T) {
	const (
		mark  = "zzcommandmark"
		other = "zzstepmark"
	)
	m := newJournalReaders(t)
	h := NewPipelineHandler(m.h.db, newTestLogger(), &stubRunner{output: "unused"}, nil)
	runs := pipeline.NewRunStore(m.h.db)
	h.SetRunStore(runs)
	box := NewInboxHandler(m.h.db, newTestLogger(), nil)

	// The mark is in the command and in what it printed.
	stored := map[string]string{
		"routine":            "ensure container: provisioning crew jr-crew failed: postCreateCommand \"login --credential " + mark + "\" exited with code 7: " + mark + " permission denied",
		"routine-from-issue": "script runner: ensure container: start crew sidecar services for crew jr-crew: postgres: PASSWORD=" + mark,
		"routine-wake":       "exit code 2: " + other,
	}
	shown := map[string]string{
		"routine":            "ensure container: provisioning crew jr-crew failed: environment setup failed: " + setupfail.KindText(setupfail.Denied),
		"routine-from-issue": "script runner: ensure container: start crew sidecar services for crew jr-crew: " + setupfail.KindText(setupfail.Unknown),
		"routine-wake":       stored["routine-wake"],
	}
	m.exec(`UPDATE pipeline_runs SET mode='run'`)
	for run, text := range stored {
		m.exec(`UPDATE pipeline_runs SET status='failed', outcome='FAILED', error_message=?, error_fingerprint=?, failed_at_step='s', started_at='2026-02-01T00:00:00Z', warnings_json=? WHERE id=?`,
			text, "print-"+run, jsonText(t, []pipeline.RunWarning{{Stage: "on_failure", Message: text}}), run)
		m.exec(`INSERT INTO pipeline_step_executions(id,run_id,step_id,execution_path,attempt,kind,status,started_at,output,error) VALUES(?,?,'s','s',1,'agent_run','failed','2026-01-01T00:00:00Z','',?)`, "ex-"+run, run, text)
		m.entry("ended-"+run, "pipeline.run.failed", "", "Pipeline p failed at step s", map[string]any{"pipeline_id": "p", "run_id": run, "failed_at_step": "s", "error_message": text, "status": "FAILED"}, nil)
		m.entry("step-"+run, "pipeline.step.failed", "", "Pipeline p step s failed", map[string]any{"pipeline_id": "p", "run_id": run, "step_id": "s", "error_message_preview": text}, nil)
		if err := inbox.Insert(t.Context(), m.h.db, newTestLogger(), inbox.Item{WorkspaceID: m.ws, Kind: inbox.KindFailedRun, SourceID: run, TargetRole: "MANAGER",
			Title: "Scheduled routine failed: p", BodyMD: "Schedule **Nightly** fired `p` and it failed — " + text + ".", SenderType: "pipeline", SenderName: "Nightly",
			Payload: map[string]interface{}{"pipeline_id": "p", "run_id": run}}); err != nil {
			t.Fatal(err)
		}
	}
	// The newest run is the one the check-up reads.
	m.exec(`UPDATE pipeline_runs SET started_at='2026-03-01T00:00:00Z' WHERE id='routine'`)

	ask := func(user, path, run string, serve http.HandlerFunc) string {
		t.Helper()
		req := m.request(t.Context(), user, path)
		req.SetPathValue("slug", "p")
		req.SetPathValue("runId", run)
		req.SetPathValue("id", run)
		rr := httptest.NewRecorder()
		serve(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", path, run, rr.Code, rr.Body)
		}
		if strings.Contains(rr.Body.String(), mark) {
			t.Errorf("%s shows the setup of a crew at %s (%s): %s", user, path, run, rr.Body)
		}
		return rr.Body.String()
	}
	quoted := func(text string) string { return strings.Trim(jsonText(t, text), `"`) }

	const reader = "test-user-id" // the owner
	for name, p := range map[string]struct {
		path  string
		serve http.HandlerFunc
	}{
		"runs": {"/?limit=200", h.ListWorkspaceRuns}, "records": {"/?limit=200", h.ListRunRecords}, "entries": {"/?limit=500&include_steps=1", h.ListRuns},
		"errors": {"/?limit=200", h.ListErrorGroups}, "journal": {"/api/v1/journal?limit=500", m.h.List}, "inbox": {"/?limit=100", box.List},
	} {
		body := ask(reader, p.path, "", p.serve)
		for run, text := range shown {
			if name == "records" { // a list cuts long errors
				text = truncateErrorForList(text)
			}
			if !strings.Contains(body, quoted(text)) {
				t.Errorf("%s does not say why %s failed (%q): %s", name, run, text, body)
			}
		}
	}
	for run, text := range shown {
		for name, serve := range map[string]http.HandlerFunc{"detail": h.GetRun, "logs": h.RunLogs, "executions": h.RunExecutions, "tree": h.GetRunTree} {
			body := ask(reader, "/", run, serve)
			if (name == "detail" || name == "executions") && !strings.Contains(body, quoted(text)) {
				t.Errorf("%s of %s: %s", name, run, body)
			}
		}
		rec, err := runs.Get(t.Context(), run)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := h.agentRunState(t.Context(), rec); err != nil || res.ErrorMessage != text {
			t.Errorf("an agent is told %+v %v", res, err)
		}
		var item string
		if err := m.h.db.QueryRow(`SELECT id FROM inbox_items WHERE source_id=? AND kind='failed_run'`, run).Scan(&item); err != nil {
			t.Fatal(err)
		}
		if body := ask(reader, "/", item, box.Get); !strings.Contains(body, quoted(text)) {
			t.Errorf("the card of %s: %s", run, body)
		}
	}
	// The word credential stood only in the command, so nothing is said about one.
	if body := ask(reader, "/", "", h.GetCheckup); !strings.Contains(body, "failures-in-a-row") || strings.Contains(body, "missing-credential") {
		t.Errorf("the check-up: %s", body)
	}

	for word, want := range map[string]int{mark: 0, other: 1, "Nightly": 3} {
		var page struct {
			Rows []json.RawMessage `json:"rows"`
		}
		body := ask(reader, "/?q="+url.QueryEscape(word), "", box.List)
		if err := json.Unmarshal([]byte(body), &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Rows) != want {
			t.Errorf("the Inbox finds %d items for %q, want %d", len(page.Rows), word, want)
		}
	}
	for word, want := range map[string]int{mark: 0, other: 2} {
		if got, _ := m.list(reader, "/api/v1/journal?q="+word); len(got) != want {
			t.Errorf("the journal finds %v for %q, want %d", got, word, want)
		}
	}
	// What is stored did not change.
	var kept string
	if err := m.h.db.QueryRow(`SELECT error_message FROM pipeline_runs WHERE id='routine'`).Scan(&kept); err != nil || kept != stored["routine"] {
		t.Errorf("the stored error was rewritten: %q %v", kept, err)
	}
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
