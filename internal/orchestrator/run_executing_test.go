package orchestrator

import (
	"context"
	"testing"
)

func TestRunIsExecutingFollowsEveryTrackedRun(t *testing.T) {
	o := &Orchestrator{}
	req := AgentRunRequest{RunID: "run-a", AgentID: "agent-a", WorkspaceID: "ws", CrewID: "crew"}
	if o.RunIsExecuting("ws", "crew", "run-a") {
		t.Fatal("a run that did not start is executing")
	}
	_, finish, err := o.trackAgentRun(context.Background(), &req)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		ws, crew, run string
		want          bool
	}{{"ws", "crew", "run-a", true}, {"ws", "", "run-a", true}, {"other", "crew", "run-a", false}, {"", "", "run-a", false}, {"ws", "other", "run-a", false}, {"ws", "crew", "run-b", false}} {
		if got := o.RunIsExecuting(c.ws, c.crew, c.run); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
	v, _ := o.agentRuns.Load("run-a")
	v.(*agentRunControl).stopped = true
	if o.RunIsExecuting("ws", "crew", "run-a") {
		t.Error("a run asked to stop is still executing")
	}
	v.(*agentRunControl).stopped = false
	finish()
	if o.RunIsExecuting("ws", "crew", "run-a") {
		t.Error("a finished run is still executing")
	}
}
