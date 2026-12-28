package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// Everybody sees that a run failed. The reason may repeat the chat, so it is
// read with the chat, in every list and in the detail.
func TestRunErrorReaders(t *testing.T) {
	m := newJournalReaders(t)
	managers := []string{"admin", "manager", "test-user-id"}
	author := append([]string{"author"}, managers...)
	everybody := append([]string{"participant", "member", "viewer", "guest"}, author...)
	want := map[string][]string{
		"private": author, "group": append([]string{"participant"}, author...), "cron": everybody, "gone": managers, "": managers,
		"step-routine": everybody, "step-routine-written-scheduled": everybody, "step-routine-private": author,
		"step-routine-blank": managers, "step-routine-unknown": managers, "step-routine-unknown-child": managers,
	}
	for chat := range want {
		run := "failed-" + chat
		m.entry("start-"+run, "run.started", run, "started", map[string]any{"chat_id": chat, "trigger_type": "USER"}, nil)
		m.entry("end-"+run, "run.failed", run, "failed", map[string]any{"exit_code": 1, "error_message": journalMark + "-" + chat}, nil)
	}
	for run, readers := range map[string][]string{"routine-private": author, "routine-written-manual": everybody} {
		want[run] = readers
		about := map[string]any{"pipeline_id": "p", "run_id": run, "error_message": journalMark + "-" + run, "failed_at_step": "s"}
		m.entry("began-"+run, "pipeline.run.started", "", "started", map[string]any{"pipeline_id": "p", "run_id": run}, nil)
		m.entry("ended-"+run, "pipeline.run.failed", "", "failed", about, nil)
	}
	m.exec(`UPDATE journal_entries SET agent_id='jr-agent', actor_id=CASE WHEN entry_type LIKE 'pipeline.%' THEN json_extract(payload,'$.run_id') ELSE actor_id END`)
	runs, agents := NewRunHandler(m.h.db, newTestLogger()), &AgentHandler{db: m.h.db, logger: newTestLogger()}
	ask := func(user, run string, serve http.HandlerFunc) string {
		req := m.request(t.Context(), user, "/?limit=100")
		req.SetPathValue("agentId", "jr-agent")
		req.SetPathValue("id", run)
		rr := httptest.NewRecorder()
		serve(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", user, run, rr.Code, rr.Body)
		}
		return rr.Body.String()
	}
	for user := range m.roles {
		if user == "outsider" {
			continue
		}
		list, ofAgent := ask(user, "", runs.List), ask(user, "", agents.ListRuns)
		for source, readers := range want {
			run, reads, mark := source, slices.Contains(readers, user), `"`+journalMark+"-"+source+`"`
			if !strings.HasPrefix(source, "routine") {
				run = "failed-" + source
				if got := strings.Contains(ofAgent, mark); got != reads || !strings.Contains(ofAgent, `"`+run+`"`) {
					t.Errorf("%s: the runs of the agent show the error of %q %v", user, source, got)
				}
			}
			if got := strings.Contains(list, mark); got != reads || !strings.Contains(list, `"`+run+`"`) {
				t.Errorf("%s: the runs show the error of %q %v, run listed %v", user, source, got, strings.Contains(list, `"`+run+`"`))
			}
			if got := strings.Contains(ask(user, run, runs.Get), mark); got != reads {
				t.Errorf("%s: the detail shows the error of %q %v", user, source, got)
			}
		}
	}
}
