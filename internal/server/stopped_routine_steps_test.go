package server

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// The server died after the stop had cancelled a routine and before it reached
// the agent of the routine's step. That agent used to work on.
func TestRestartStopsTheAgentOfACancelledRoutineStep(t *testing.T) {
	s, _, _ := restartedChatServer(t, "ABSENT", false)
	s.container.(*recoveredProbeContainer).lives = true
	mustExec(t, s.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p','ws','p','P','{}','h')`)
	for id, status := range map[string]string{"cancelled": "cancelled", "other": "running"} {
		mustExec(t, s.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at) VALUES(?,'ws','p','p',?,'run',?)`,
			"run-"+id, status, time.Now().UTC().Format(time.RFC3339))
		agent := "agent-" + id
		mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES(?,'ws',?,?,'RUNNING')`, agent, agent, agent)
		mustExec(t, s.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id,priority)
 VALUES(?,'ws',?,strftime('%Y-%m-%dT%H:%M:%fZ','now'),'run.started','info','sidecar','started',json_object('metadata',json_object('pipeline_run_id',?)),'{}',?,'normal')`,
			"start-"+id, agent, "run-"+id, "step-"+id)
		raw, _ := json.Marshal(orchestrator.RunState{ID: "step-" + id, WorkspaceID: "ws", AgentID: agent, AgentSlug: agent, ContainerID: "runtime", Status: "running", StartedAt: time.Now()})
		if err := s.state.Set(t.Context(), "agent_runs", "step-"+id, raw); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []int{1, 0} { // asking again changes nothing
		if n, err := s.StopStepsOfCancelledRoutines(t.Context()); err != nil || n != want {
			t.Fatalf("marked %d, %v; want %d", n, err, want)
		}
	}
	stored := func(id string) (run orchestrator.RunState) {
		raw, err := s.state.Get(t.Context(), "agent_runs", id)
		if err != nil || json.Unmarshal(raw, &run) != nil {
			t.Fatal(err)
		}
		return run
	}
	for _, id := range []string{"step-other", interruptedRun} {
		if stored(id).StopRequest != nil {
			t.Fatalf("%s is asked to stop", id)
		}
	}
	s.recoverOrphanedRuns(t.Context())
	s.resumeRequestedStops(t.Context()).Wait()

	if run := stored("step-cancelled"); run.Status != "cancelled" || run.StopOrigin != orchestrator.RoutineStopOrigin {
		t.Fatalf("the step's agent run is %+v", run)
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM agents WHERE id='agent-cancelled'`).Scan(&status); err != nil || status != "IDLE" {
		t.Fatalf("its agent is %s, %v", status, err)
	}
	if n := recoveryTerminalCount(t, s, "step-cancelled"); n != 1 {
		t.Fatalf("%d terminal entries", n)
	}
}

// A chat whose routine was cut off in a script does not claim a clean end.
func TestStoppedChatTellsOfAScriptItsRoutineLeft(t *testing.T) {
	s, _, _ := restartedChatServer(t, "ABSENT", false)
	s.container.(*recoveredProbeContainer).lives = true
	setStopRequest(t, s, orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, At: time.Now()})
	mustExec(t, s.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p','ws','p','P','{}','h')`)
	mustExec(t, s.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at,invocation_source_run_id,error_message)
 VALUES('r','ws','p','p','cancelled','run',?,?,'the agent run that started this routine was stopped; the step that was running may still finish, with its effects')`,
		time.Now().UTC().Format(time.RFC3339), interruptedRun)
	s.recoverOrphanedRuns(t.Context())
	s.resumeRequestedStops(t.Context()).Wait()
	msgs, err := s.convStore.Read(t.Context(), "chat", 0, 0)
	if err != nil || len(msgs) != 1 || msgs[0].Content != leftCommandChatMessage {
		t.Fatalf("the chat says %+v, %v", msgs, err)
	}
}

// The agent of a routine called by the cancelled routine is recorded under the
// called routine's own run id, which has no pipeline_runs row.
func TestRestartStopsTheAgentOfACalledRoutine(t *testing.T) {
	s, _, _ := restartedChatServer(t, "ABSENT", false)
	s.container.(*recoveredProbeContainer).lives = true
	mustExec(t, s.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p','ws','p','P','{}','h')`)
	mustExec(t, s.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at) VALUES('run-outer','ws','p','p','cancelled','run',?)`, time.Now().UTC().Format(time.RFC3339))
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('an','ws','an','an','RUNNING')`)
	mustExec(t, s.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id,priority)
 VALUES('st','ws','an',strftime('%Y-%m-%dT%H:%M:%fZ','now'),'run.started','info','sidecar','started',json_object('metadata',json_object('pipeline_run_id','run-child','root_run_id','run-outer')),'{}','step-nested','normal')`)
	raw, _ := json.Marshal(orchestrator.RunState{ID: "step-nested", WorkspaceID: "ws", AgentID: "an", AgentSlug: "an", ContainerID: "runtime", Status: "running", StartedAt: time.Now()})
	if err := s.state.Set(t.Context(), "agent_runs", "step-nested", raw); err != nil {
		t.Fatal(err)
	}
	n, err := s.StopStepsOfCancelledRoutines(t.Context())
	if n != 1 || err != nil {
		t.Fatalf("the called routine's agent works on: %d, %v", n, err)
	}
}
