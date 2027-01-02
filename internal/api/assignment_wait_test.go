package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
)

// A call with wait_seconds answers when the work ends, over a listener whose
// read deadline is shorter than the wait.
func TestAssignmentResultWaitsForTheWork(t *testing.T) {
	db := setupTestDB(t)
	ws := seedTestWorkspace(t, db, seedTestUser(t, db))
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('aw-author','aw-author@example.com')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('aw-member',?,'aw-author','MEMBER')`, ws)
	seedCrewRow(t, db, "aw-crew", ws, "Crew", "aw-crew")
	for _, a := range []string{"aw-lead", "aw-worker"} {
		execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES(?,?,'aw-crew',?,?)`, a, ws, a, a)
	}
	seedCrewRow(t, db, "aw-elsewhere", ws, "Elsewhere", "aw-elsewhere")
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('aw-other',?,'aw-elsewhere','Other','aw-other')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('aw-chat',?,'aw-lead','aw-author')`, ws)
	receipt, err := chataudience.CaptureTrusted(t.Context(), db, "aw-chat", "aw-author", nil)
	if err != nil {
		t.Fatal(err)
	}
	start, _ := json.Marshal(map[string]any{"trigger_type": "USER", "chat_id": "aw-chat", "trigger_message_id": "aw-message", "human_authority": receipt})

	handler := NewAssignmentHandler(db, nil, nil, hybridTestMaster, newTestLogger())
	guard := NewInternalHandler(db, hybridTestMaster, newTestLogger())
	mux := http.NewServeMux()
	returned := make(chan struct{}, 1)
	mux.Handle("GET /api/v1/internal/assignments/{assignmentId}", guard.requireInternal(withHostChatOrigin(guard.agentRead(func(w http.ResponseWriter, r *http.Request) {
		handler.Get(w, r)
		select {
		case returned <- struct{}{}:
		default:
		}
	}))))
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	defer srv.Close()

	type answer struct {
		code         int
		body         string
		Status, Next string
		Summary      string `json:"result_summary"`
		took         time.Duration
	}
	ask := func(ctx context.Context, id, wait string) (a answer, err error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/internal/assignments/"+id+"?workspace_id="+ws+wait, nil)
		if err != nil {
			return a, err
		}
		req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(hybridTestMaster, ws, "aw-crew"))
		req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(hybridTestMaster, ws, "aw-crew"), ws, "aw-lead", "run-"+id))
		began := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return a, err
		}
		defer resp.Body.Close()
		var raw json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
			return a, err
		}
		a.code, a.body, a.took = resp.StatusCode, string(raw), time.Since(began)
		return a, json.Unmarshal(raw, &a)
	}
	// begin hands out work in a run of its own and starts n calls that wait.
	begin := func(t *testing.T, ctx context.Context, id, wait string, n int) <-chan answer {
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES(?,?,'aw-lead',?,'run.started','orchestrator','started',?)`, "start-"+id, ws, "run-"+id, string(start))
		execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES(?,?,'aw-chat','aw-lead','aw-worker','task','RUNNING')`, id, ws)
		out := make(chan answer, n)
		for range n {
			go func() {
				a, err := ask(ctx, id, wait)
				if err != nil {
					a.body = err.Error()
				}
				out <- a
			}()
		}
		// Longer than the read deadline, so the calls are seen to outlive it.
		select {
		case a := <-out:
			t.Fatalf("answered before the work ended: %+v", a)
		case <-time.After(700 * time.Millisecond):
		}
		return out
	}
	next := func(t *testing.T, out <-chan answer) answer {
		t.Helper()
		select {
		case a := <-out:
			return a
		case <-time.After(10 * time.Second):
			t.Fatal("still waiting")
			return answer{}
		}
	}
	var journalBefore int

	for _, status := range assignmentEnds {
		t.Run("two calls see "+status, func(t *testing.T) {
			id := "aw-" + strings.ToLower(status)
			out := begin(t, t.Context(), id, "&wait_seconds=20", 2)
			if err := db.QueryRow(`SELECT COUNT(*) FROM journal_entries`).Scan(&journalBefore); err != nil {
				t.Fatal(err)
			}
			execOrFatal(t, db, `UPDATE assignments SET status=?, result_summary='the result' WHERE id=?`, status, id)
			for range 2 {
				if a := next(t, out); a.code != 200 || a.Status != status || a.Summary != "the result" || a.Next != "" || a.took > 8*time.Second {
					t.Errorf("%+v", a)
				}
			}
			var after int
			if err := db.QueryRow(`SELECT COUNT(*) FROM journal_entries`).Scan(&after); err != nil || after != journalBefore {
				t.Errorf("waiting wrote %d journal entries, %v", after-journalBefore, err)
			}
		})
	}
	t.Run("time is up", func(t *testing.T) {
		a := next(t, begin(t, t.Context(), "aw-long", "&wait_seconds=1", 1))
		if a.code != 200 || a.Status != "RUNNING" || a.Next != assignmentStillRuns {
			t.Errorf("%+v", a)
		}
	})
	t.Run("without a wait it answers at once", func(t *testing.T) {
		if a, err := ask(t.Context(), "aw-long", ""); err != nil || a.Status != "RUNNING" || a.Next != "" {
			t.Errorf("%+v, %v", a, err)
		}
		if a, err := ask(t.Context(), "aw-long", "&wait_seconds=soon"); err != nil || a.code != 400 {
			t.Errorf("%+v, %v", a, err)
		}
	})
	// The crew has one place, and the run that asks holds it.
	t.Run("there is no place for the work", func(t *testing.T) {
		execOrFatal(t, db, `UPDATE assignments SET status='COMPLETED'`)
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES('start-aw-full',?,'aw-lead','run-aw-full','run.started','orchestrator','started',?)`, ws, string(start))
		execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES('aw-full',?,'aw-chat','aw-lead','aw-worker','task','PENDING')`, ws)
		item := `INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,agent_id,crew_id,class,input_json,state,generation,eligible_at,created_at,updated_at)
 VALUES(?,?,?,?,?,?,'aw-crew',?,'{}',?,1,datetime('now'),datetime('now'),datetime('now'))`
		execOrFatal(t, db, item, "aw-work", ws, "assignment", "assignment", "aw-full", "aw-worker", "background", "queued")
		execOrFatal(t, db, item, "aw-turn", ws, "chat", "chat", "aw-chat", "aw-lead", "chat", "running")
		execOrFatal(t, db, `UPDATE crews SET max_concurrent_agents=1 WHERE id='aw-crew'`)
		a, err := ask(t.Context(), "aw-full", "&wait_seconds=20")
		if err != nil || a.code != 200 || a.Status != "PENDING" || a.Next != assignmentLacksPlace || a.took > 3*time.Second {
			t.Errorf("%+v, %v", a, err)
		}
		// With a second place the work starts by itself, so the call waits.
		execOrFatal(t, db, `UPDATE crews SET max_concurrent_agents=2 WHERE id='aw-crew'`)
		a, err = ask(t.Context(), "aw-full", "&wait_seconds=1")
		if err != nil || a.Next != assignmentStillRuns || a.took < 900*time.Millisecond {
			t.Errorf("%+v, %v", a, err)
		}
		execOrFatal(t, db, `UPDATE assignments SET status='QUEUED', queued_reason='crew_budget' WHERE id='aw-full'`)
		if a, err = ask(t.Context(), "aw-full", "&wait_seconds=20"); err != nil || a.Next != assignmentLacksPlace {
			t.Errorf("%+v, %v", a, err)
		}
	})
	// aw-lead runs work that others gave it and asks for the work it gave
	// aw-worker, which is busy. It is told at once only when aw-worker waits for it.
	t.Run("agents wait for each other", func(t *testing.T) {
		execOrFatal(t, db, `UPDATE crews SET max_concurrent_agents=3 WHERE id='aw-crew'`)
		execOrFatal(t, db, `DELETE FROM work_items`)
		execOrFatal(t, db, `UPDATE assignments SET status='COMPLETED'`)
		execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('aw-third',?,'aw-crew','Third','aw-third')`, ws)
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES('start-aw-ring',?,'aw-lead','run-aw-ring','run.started','orchestrator','started',?)`, ws, string(start))
		give := func(id, from, to, status string) {
			execOrFatal(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES(?,?,'aw-chat',?,?,'task',?)`, id, ws, from, to, status)
		}
		item := func(id, assignment, agent, state string) {
			execOrFatal(t, db, `INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,agent_id,crew_id,class,input_json,state,generation,eligible_at,created_at,updated_at)
 VALUES(?,?,'assignment','assignment',?,?,'aw-crew','background','{}',?,1,datetime('now'),datetime('now'),datetime('now'))`, id, ws, assignment, agent, state)
		}
		give("aw-ring", "aw-lead", "aw-worker", "PENDING")
		item("aw-ring-work", "aw-ring", "aw-worker", "queued")
		give("aw-busy", "aw-third", "aw-worker", "RUNNING")
		item("aw-busy-work", "aw-busy", "aw-worker", "running")
		waits := func(name string) {
			t.Helper()
			if a, err := ask(t.Context(), "aw-ring", "&wait_seconds=1"); err != nil || a.Next != assignmentStillRuns || a.took < 900*time.Millisecond {
				t.Errorf("%s: %+v, %v", name, a, err)
			}
		}
		circle := func(name string) {
			t.Helper()
			if a, err := ask(t.Context(), "aw-ring", "&wait_seconds=20"); err != nil || a.code != 200 || a.Next != assignmentInCircle || a.took > 3*time.Second {
				t.Errorf("%s: %+v, %v", name, a, err)
			}
		}
		waits("the other agent is only busy")
		give("aw-back", "aw-worker", "aw-lead", "RUNNING")
		circle("the work went back to the agent that gave it")
		execOrFatal(t, db, `UPDATE assignments SET status='QUEUED', queued_reason='agent_busy' WHERE id='aw-ring'`)
		execOrFatal(t, db, `DELETE FROM work_items WHERE id='aw-ring-work'`)
		circle("work from before the ledger")
		item("aw-ring-work", "aw-ring", "aw-worker", "queued")
		execOrFatal(t, db, `UPDATE assignments SET status='COMPLETED' WHERE id='aw-back'`)
		waits("the work given back has ended")
		give("aw-over", "aw-worker", "aw-third", "RUNNING")
		waits("the third agent waits for nobody")
		give("aw-round", "aw-third", "aw-lead", "PENDING")
		circle("the circle goes over a third agent")
	})
	t.Run("the caller goes away", func(t *testing.T) {
		for len(returned) > 0 {
			<-returned
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		out := begin(t, ctx, "aw-gone", "&wait_seconds=20", 1)
		stop()
		next(t, out)
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Error("the server still waits for a caller that has gone")
		}
		var status string
		if err := db.QueryRow(`SELECT status FROM assignments WHERE id='aw-gone'`).Scan(&status); err != nil || status != "RUNNING" {
			t.Errorf("the work is %s, %v", status, err)
		}
	})
	t.Run("the run that asks ends", func(t *testing.T) {
		out := begin(t, t.Context(), "aw-ended", "&wait_seconds=20", 1)
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES('aw-end',?,'aw-lead','run-aw-ended','run.cancelled','orchestrator','ended','{}')`, ws)
		if a := next(t, out); a.took > 8*time.Second || strings.Contains(a.body, "task") {
			t.Errorf("%+v", a)
		}
	})
	t.Run("the work is taken away", func(t *testing.T) {
		out := begin(t, t.Context(), "aw-moved", "&wait_seconds=20", 1)
		execOrFatal(t, db, `UPDATE assignments SET assigned_by_id='aw-other', assigned_to_id='aw-other', status='COMPLETED', result_summary='not for you' WHERE id='aw-moved'`)
		if a := next(t, out); a.code != 404 || strings.Contains(a.body, "not for you") {
			t.Errorf("%+v", a)
		}
	})
	t.Run("the person loses the workspace", func(t *testing.T) {
		out := begin(t, t.Context(), "aw-revoked", "&wait_seconds=20", 1)
		execOrFatal(t, db, `DELETE FROM workspace_members WHERE id='aw-member'`)
		execOrFatal(t, db, `UPDATE assignments SET status='COMPLETED', result_summary='not for you' WHERE id='aw-revoked'`)
		if a := next(t, out); a.code != 404 || strings.Contains(a.body, "not for you") {
			t.Errorf("%+v", a)
		}
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('aw-member',?,'aw-author','MEMBER')`, ws)
	})
	t.Run("the server stops", func(t *testing.T) {
		out := begin(t, t.Context(), "aw-stop", "&wait_seconds=20", 1)
		handler.StopWaiting()
		handler.StopWaiting()
		if a := next(t, out); a.took > 8*time.Second || a.Next != assignmentStillRuns {
			t.Errorf("%+v", a)
		}
	})
}
