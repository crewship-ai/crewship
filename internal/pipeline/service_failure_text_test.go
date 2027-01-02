package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/crewstart"
	"github.com/crewship-ai/crewship/internal/provider"
)

type markedServiceProvider struct{ brokenSidecarProvider }

func (*markedServiceProvider) EnsureCrewServices(context.Context, provider.CrewConfig) (map[string]string, error) {
	return nil, errors.New("pull access denied for registry/MARK-IMAGE: token MARK-VALUE")
}

// startsCrew is a step that ends with whatever the crew's start returned.
type startsCrew struct{ r *OrchestratorRunner }

func (s startsCrew) RunStep(ctx context.Context, req AgentStepRequest) (AgentStepResult, error) {
	_, _, err := s.r.startCrew(ctx, provider.CrewConfig{ID: "crew_p"}, req.WorkspaceID)
	return AgentStepResult{}, err
}

// A routine whose crew did not start keeps the reason in its run and sends it to
// the Inbox and from there to notifications. None of them repeats the runtime.
func TestRoutineDoesNotRepeatWhyACrewDidNotStart(t *testing.T) {
	r := newPinningRig(t)
	starter, _ := brokenSidecarRunner(t, &markedServiceProvider{})
	r.deps.Runner = startsCrew{starter}
	r.scheduler = NewPipelineScheduler(r.store, r.deps.Store, NewWiredExecutor(r.deps), starter.logger)
	seedPipelineDef(t, r.db, "pipe_start", "starts-crew", `{"dsl_version":"1.0","name":"starts-crew","steps":[{"id":"s","type":"agent_run","agent_slug":"viktor","prompt":"go"}]}`)
	sched := r.saveScheduleWithMax(t, "pipe_start", 3)
	occ := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	sched.NextRunAt = &occ
	r.scheduler.fireOne(context.Background(), sched)
	var inbox, run string
	if err := r.db.QueryRow(`SELECT title||' '||COALESCE(body_md,'')||' '||COALESCE(payload_json,'') FROM inbox_items WHERE kind='failed_run'`).Scan(&inbox); err != nil {
		t.Fatal(err)
	}
	if err := r.db.QueryRow(`SELECT COALESCE(error_message,'')||' '||COALESCE(step_outputs_json,'') FROM pipeline_runs`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(inbox, "MARK-") || !strings.Contains(inbox, "failed") {
		t.Errorf("the Inbox says %q", inbox)
	}
	if strings.Contains(run, "MARK-") || !strings.Contains(run, crewstart.ErrSidecarStart.Error()) || !strings.Contains(run, "access was denied") {
		t.Errorf("the run says %q", run)
	}
}
