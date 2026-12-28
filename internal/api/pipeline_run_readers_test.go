package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Who reads a routine run depends on how it was started. Every place that shows
// its inputs, outputs or errors has to agree.
func TestRoutineRunReaders(t *testing.T) {
	m := newJournalReaders(t)
	reader := m.auditedReader()
	h := NewPipelineHandler(reader.h.db, newTestLogger(), &stubRunner{output: "unused"}, nil)
	h.SetRunStore(pipeline.NewRunStore(reader.h.db))
	proxy := &ProxyHandler{db: reader.h.db, logger: newTestLogger()}

	managers := []string{"admin", "manager", "test-user-id"}
	author := append([]string{"author"}, managers...)
	everybody := append([]string{"participant", "member", "viewer", "guest"}, author...)
	readers := map[string][]string{
		"routine": everybody, "routine-written-scheduled": everybody, "routine-written-manual": everybody, "routine-written-webhook": everybody,
		"routine-written-automation": everybody, "routine-written-issue": everybody, "routine-child": everybody, "routine-replay": everybody, "routine-from-issue": everybody,
		"routine-private": author, "routine-child-private": author, "routine-replay-private": author,
		"routine-called": managers, "routine-replay-lost": managers, "routine-from-channel": managers,
		"routine-wake": everybody, "routine-blank": managers, "routine-unknown": managers, "routine-unknown-issue": managers, "routine-unknown-private": managers,
		"routine-blank-child": managers, "routine-unknown-child": managers, "routine-blank-replay": managers, "routine-unknown-replay": managers, "routine-unknown-child-replay": managers,
		"routine-own": append([]string{"member"}, managers...), "routine-replay-own": author,
	}
	for run, allowed := range journalStartedRuns() {
		readers[run] = allowed
	}
	for _, r := range [][]any{{"routine-own", nil, nil}, {"routine-replay-own", "from-private", "routine-private"}} {
		m.exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,triggered_via,chat_origin_id,replay_of,invoking_user_id,started_at,created_at,updated_at)
			VALUES(?,?,'p','p','failed','run','call_pipeline',?,?,'member','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, r[0], m.ws, r[1], r[2])
	}
	m.exec(`UPDATE pipeline_runs SET status='failed', concurrency_key='', inputs_json='{"note":"'||?||'-'||id||'"}', output=?||'-'||id, error_message=?||'-'||id, error_fingerprint='print-'||id, failed_at_step='s'`, journalMark, journalMark, journalMark)
	for run := range readers {
		mark := journalMark + "-" + run
		m.exec(`INSERT INTO pipeline_step_executions(id,run_id,step_id,execution_path,attempt,kind,status,started_at,output,error) VALUES(?,?,'s','s',1,'agent_run','completed','2026-01-01T00:00:00Z',?,?)`, "ex-"+run, run, mark, mark)
		m.exec(`INSERT INTO pipeline_run_artifacts(id,run_id,step_execution_id,kind,label,state,content,created_at) VALUES(?,?,?,'text',?,'available',?,'2026-01-01T00:00:00Z')`, "art-"+run, run, "ex-"+run, mark, mark)
		m.exec(`INSERT INTO pipeline_waitpoints(token,workspace_id,pipeline_run_id,step_id,kind,prompt,status,timeout_at,created_at) VALUES(?,?,?,'s','approval',?,'pending','2099-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, "wait-"+run, m.ws, run, mark)
		about := func(payload map[string]any) map[string]any {
			payload["pipeline_id"], payload["run_id"] = "p", run
			return payload
		}
		m.entry("began-"+run, "pipeline.run.started", "", "started", about(map[string]any{"inputs_preview": mark}), nil)
		m.entry("step-"+run, "pipeline.step.completed", "", "step", about(map[string]any{"output_preview": mark, "duration_ms": 7}), nil)
		m.entry("graded-"+run, "summary.generated", "", mark, about(map[string]any{}), nil)
		m.entry("span-"+run, "run.agent_span", run, mark, map[string]any{"input": mark}, nil)
		m.entry("script-"+run, "exec.command", run, mark, map[string]any{"kind": "script"}, nil)
	}

	type place struct {
		name, path string
		serve      http.HandlerFunc
	}
	lists := []place{
		{"runs", "/?limit=200", h.ListWorkspaceRuns}, {"records", "/?limit=200", h.ListRunRecords}, {"entries", "/?limit=500&include_steps=1", h.ListRuns},
		{"errors", "/?limit=200", h.ListErrorGroups}, {"waiting", "/", h.ListPendingWaitpoints}, {"journal", "/api/v1/journal?limit=500", reader.h.List},
	}
	details := []place{
		{"detail", "/", h.GetRun}, {"logs", "/", h.RunLogs}, {"executions", "/", h.RunExecutions}, {"output", "/?execution_id=ex-", h.RunExecutions},
		{"artifacts", "/", h.RunArtifacts}, {"artifact", "/?artifact_id=art-", h.RunArtifacts}, {"tree", "/", h.GetRunTree},
	}
	ask := func(user, run string, p place) *httptest.ResponseRecorder {
		path := p.path
		if strings.HasSuffix(path, "-") {
			path += run
		}
		req := m.request(t.Context(), user, path)
		req.SetPathValue("slug", "p")
		req.SetPathValue("runId", run)
		rr := httptest.NewRecorder()
		p.serve(rr, req)
		return rr
	}
	for user := range m.roles {
		if user == "outsider" {
			continue
		}
		for _, p := range lists {
			rr := ask(user, "", p)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s %s: %d %s", user, p.name, rr.Code, rr.Body)
			}
			// The runs table alone does not repeat the marks of its neighbours.
			body := rr.Body.String()
			for run, allowed := range readers {
				if got := strings.Contains(body, journalMark+"-"+run+`"`); got != slices.Contains(allowed, user) {
					t.Errorf("%s: %s shows the text of %s %v", user, p.name, run, got)
				}
			}
		}
		// A list that leaves runs out says so, to those who miss some.
		role := m.roles[user]
		misses := role != "OWNER" && role != "ADMIN" && role != "MANAGER"
		if body := ask(user, "", lists[0]).Body.String(); strings.Contains(body, `"withheld":true`) != misses {
			t.Errorf("%s: the list says that runs are left out %v", user, !misses)
		}
		if got := ask(user, "", lists[1]).Header().Get("X-Runs-Withheld") != ""; got != misses {
			t.Errorf("%s: the records say that runs are left out %v", user, got)
		}
		// What happened stays in the journal and in the waiting decisions.
		if body := ask(user, "", lists[5]).Body.String(); !strings.Contains(body, `"step-routine-private"`) || !strings.Contains(body, `"duration_ms":7`) {
			t.Errorf("%s does not see that a step finished", user)
		}
		if body := ask(user, "", lists[4]).Body.String(); !strings.Contains(body, `"wait-routine-private"`) {
			t.Errorf("%s does not see that a decision waits", user)
		}
		for run, allowed := range readers {
			for _, p := range details {
				rr, want := ask(user, run, p), http.StatusForbidden
				if slices.Contains(allowed, user) {
					want = http.StatusOK
				}
				if rr.Code != want || (want != http.StatusOK && (strings.Contains(rr.Body.String(), journalMark) || !strings.Contains(rr.Body.String(), runWithheldText) || strings.Contains(rr.Body.String(), "conversation"))) {
					t.Errorf("%s: %s of %s answers %d, want %d", user, p.name, run, rr.Code, want)
				}
			}
			for name, serve := range map[string]http.HandlerFunc{"files": proxy.RunFiles, "changes": proxy.RunGitDiff} {
				if rr := ask(user, run, place{name, "/", serve}); !slices.Contains(allowed, user) && rr.Code != http.StatusForbidden && rr.Code != http.StatusNotFound {
					t.Errorf("%s: %s of %s answers %d", user, name, run, rr.Code)
				}
			}
		}
	}
	if rr := ask("member", "no-such-run", details[0]); rr.Code != http.StatusNotFound {
		t.Errorf("an unknown run answers %d", rr.Code)
	}
	var tree struct {
		Nodes []json.RawMessage `json:"nodes"`
	}
	if rr := ask("author", "routine-private", details[6]); json.Unmarshal(rr.Body.Bytes(), &tree) != nil || len(tree.Nodes) == 0 {
		t.Errorf("the author has no tree: %s", rr.Body)
	}
}
