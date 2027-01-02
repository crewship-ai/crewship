package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatbridge"
)

// A call that got no answer is repeated. The task is started once, also when a
// new server answers the repeat, when both calls run at once and when the run is
// at its limit of sub-tasks.
func TestRepeatedAssignmentStartsTheTaskOnce(t *testing.T) {
	f := newChatIssueFixture(t)
	execOrFatal(t, f.h.db, `UPDATE crews SET max_concurrent_agents=1 WHERE id=?`, f.crew)
	execOrFatal(t, f.h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,status) VALUES('repeat-worker',?,?,'Worker','repeat-worker','IDLE')`, f.workspace, f.crew)
	execOrFatal(t, f.h.db, `INSERT INTO app_settings(key,value) VALUES(?,'1')`, SettingDelegationMaxFanout)
	server := func() *AssignmentHandler {
		h := NewAssignmentHandler(f.h.db, nil, nil, "host", newTestLogger())
		lock := chatbridge.NewAgentRunLock()
		lock.TryStart("repeat-worker")
		h.SetAgentRunLock(lock)
		t.Cleanup(h.WaitDispatches)
		return h
	}
	type answer struct {
		ID       string `json:"assignment_id"`
		Replayed bool   `json:"replayed"`
	}
	call := func(h *AssignmentHandler, task, key string) (int, answer) {
		body := map[string]any{"workspace_id": f.workspace, "crew_id": f.crew, "chat_id": f.chat, "actor_agent_id": f.agent,
			"target_slug": "repeat-worker", "task": task, "source_run_id": f.run, "operation_key": key}
		rr := httptest.NewRecorder()
		h.Create(rr, httptest.NewRequest(http.MethodPost, "/", jsonBody(body)))
		h.WaitDispatches()
		var out answer
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}
	h := server()
	answers := make([]answer, 4)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, answers[i] = call(h, "delegate work", "first-task")
		}()
	}
	wg.Wait()
	id := ""
	for _, a := range answers {
		if a.ID != "" {
			id = a.ID
		}
	}
	code, repeated := call(server(), "delegate work", "first-task")
	if code != http.StatusOK || !repeated.Replayed || repeated.ID != id || id == "" {
		t.Fatalf("repeat %d %+v, first %+v", code, repeated, answers)
	}
	var rows, accepted int
	if err := f.h.db.QueryRow(`SELECT (SELECT COUNT(*) FROM assignments WHERE assigned_to_id='repeat-worker'),
		(SELECT COUNT(*) FROM work_items WHERE source='assignment')`).Scan(&rows, &accepted); err != nil || rows != 1 || accepted != 1 {
		t.Fatalf("%d assignments, %d accepted, %v", rows, accepted, err)
	}
	if code, _ := call(h, "other work", "first-task"); code != http.StatusConflict {
		t.Errorf("a used key for other work got %d", code)
	}
	if code, _ := call(h, "other work", "second-task"); code != http.StatusForbidden {
		t.Errorf("new work over the limit got %d", code)
	}
}
