package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/runoutput"
)

// An agent whose limit is 0 has none in any of the places that end a run.
func TestNoLimitEndsNoRun(t *testing.T) {
	ctx, cancel := withRunLimit(t.Context(), RunLimit(0))
	defer cancel()
	if at, ok := ctx.Deadline(); ok {
		t.Errorf("the run's own clock ends it at %s", at)
	}
	if left := time.Until(runEndsAt(0)); left < 365*24*time.Hour {
		t.Errorf("the recorded output ends in %s", left)
	}
	cfg, err := buildDurableExecCommand(AgentRunRequest{RunID: "run-1", AgentSlug: "agent", DurableOutputDir: "/persistent/runs"}, []string{"true"}, nil, "/workspace")
	if err != nil {
		t.Fatal("output kept in the container refuses an agent without a limit:", err)
	}
	var spec runoutput.LaunchInput
	if err := json.NewDecoder(cfg.Stdin).Decode(&spec); err != nil {
		t.Fatal(err)
	}
	if time.Until(spec.Deadline) < 365*24*time.Hour {
		t.Errorf("output kept in the container ends the run at %s", spec.Deadline)
	}
}

// A limit an admin set still ends the run, and says that it was the limit.
func TestALimitStillEndsTheRun(t *testing.T) {
	if got := RunLimit(90000); got != 25*time.Hour {
		t.Fatalf("limit %s", got)
	}
	ctx, cancel := withRunLimit(t.Context(), time.Millisecond)
	defer cancel()
	<-ctx.Done()
	if !errors.Is(context.Cause(ctx), errAgentDeadline) {
		t.Fatalf("ended by %v", context.Cause(ctx))
	}
}
