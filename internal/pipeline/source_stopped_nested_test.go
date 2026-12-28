package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/stretchr/testify/require"
)

type rootStep struct {
	got  []AgentStepRequest
	meta []map[string]any
}

func (z *rootStep) RunStep(ctx context.Context, r AgentStepRequest) (AgentStepResult, error) {
	z.got, z.meta = append(z.got, r), append(z.meta, childRunMetadata(ctx, r))
	return AgentStepResult{Output: "ok"}, nil
}

const callingRoutine = `{"dsl_version":"1.0","name":"outer","steps":[{"id":"first","type":"call_pipeline","pipeline_slug":"inner"}]}`

func callingSetup(t *testing.T, inner string, z *rootStep) (ExecutorDeps, *Pipeline) {
	db := testutil.MigratedDB(t)
	_, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws_test','Test','test')`)
	require.NoError(t, err)
	deps := fullExecutorDeps(t, db.DB, newMockRunner())
	deps.Runner, deps.RunVerdict = z, nil
	var p *Pipeline
	for _, d := range [][2]string{{"inner", inner}, {"outer", callingRoutine}} {
		in := validSaveInput(d[0])
		in.Author, in.DefinitionJSON = AuthorMeta{Via: AuthoredViaUser}, d[1]
		p, err = deps.Store.Save(t.Context(), in)
		require.NoError(t, err)
	}
	return deps, p
}

// The agent of a called routine must be found when the run that a person sees
// was cancelled.
func TestCalledRoutineStepNamesTheRunAPersonSees(t *testing.T) {
	z := &rootStep{}
	deps, outer := callingSetup(t, `{"dsl_version":"1.0","name":"inner","steps":[{"id":"a","type":"agent_run","agent_slug":"two","prompt":"go"}]}`, z)
	res, err := NewWiredExecutor(deps).Run(t.Context(), RunInput{PipelineID: outer.ID, WorkspaceID: "ws_test", Mode: ModeRun})
	require.NoError(t, err)
	require.Equal(t, "COMPLETED", res.Status, res.ErrorMessage)
	require.Len(t, z.got, 1)
	require.NotEqual(t, res.RunID, z.got[0].PipelineRunID, "fixture: the called routine has an id of its own")
	require.Equal(t, res.RunID, z.meta[0][RootRunKey])
	_, err = deps.RunStore.Get(t.Context(), res.RunID)
	require.NoError(t, err)
}

// The called routine was in a script when the server went away.
func TestScriptOfACalledRoutineIsAdmitted(t *testing.T) {
	deps, outer := callingSetup(t, `{"dsl_version":"1.0","name":"inner","steps":[{"id":"s","type":"script","script":{"path":"one.sh"}}]}`, &rootStep{})
	insertInFlightRun(t, deps.RunStore, &RunRecord{ID: "calling_run", WorkspaceID: "ws_test", PipelineID: outer.ID, PipelineSlug: outer.Slug,
		DefinitionHash: outer.DefinitionHash, CurrentStepID: "first", StartedAt: time.Now().Add(-time.Minute), InvocationSourceRunID: "src"})
	deps.RunStore.SetSourceStopped(func(context.Context, string) (bool, error) { return true, nil })
	_, err := deps.RunStore.CancelRunsOfStoppedAgents(t.Context())
	require.NoError(t, err)
	rec, err := deps.RunStore.Get(t.Context(), "calling_run")
	require.NoError(t, err)
	require.Equal(t, sourceStoppedScriptMessage, rec.ErrorMessage)
}

// A parked run runs none of its hooks.
const withHook = `,"hooks":{"after_all":{"id":"after","type":"http","http":{"method":"POST","url":"https://hook.example.test/x"}}}`

// One branch waits for a decision while a script runs in another.
func TestScriptBesideAWaitIsAdmitted(t *testing.T) {
	for name, want := range map[string]string{
		`,"needs":[]`: sourceStoppedMessage, `,"needs":["a"]`: sourceStoppedScriptMessage, withHook: sourceStoppedMessage,
	} {
		needs, hooks := name, ""
		if name == withHook {
			needs, hooks = "", name
		}
		deps, outer := callingSetup(t, `{"dsl_version":"1.0","name":"inner","steps":[{"id":"a","type":"agent_run","agent_slug":"two","prompt":"go"},{"id":"s","type":"script","script":{"path":"one.sh"}`+needs+`},{"id":"w","type":"wait","wait":{"kind":"approval","approval_prompt":"ok?"}`+needs+`}]`+hooks+`}`, &rootStep{})
		inner, err := deps.Store.GetBySlug(t.Context(), "ws_test", "inner")
		require.NoError(t, err)
		require.NotEqual(t, outer.ID, inner.ID)
		insertInFlightRun(t, deps.RunStore, &RunRecord{ID: "waiting_run", WorkspaceID: "ws_test", PipelineID: inner.ID, PipelineSlug: inner.Slug,
			DefinitionHash: inner.DefinitionHash, CurrentStepID: "w", StartedAt: time.Now().Add(-time.Minute), InvocationSourceRunID: "src"})
		_, err = deps.DB.Exec(`UPDATE pipeline_runs SET status='waiting' WHERE id='waiting_run'`)
		require.NoError(t, err)
		deps.RunStore.SetSourceStopped(func(context.Context, string) (bool, error) { return true, nil })
		_, err = deps.RunStore.CancelRunsOfStoppedAgents(t.Context())
		require.NoError(t, err)
		rec, err := deps.RunStore.Get(t.Context(), "waiting_run")
		require.NoError(t, err)
		require.Equal(t, RunStatusCancelled, rec.Status)
		require.Equal(t, want, rec.ErrorMessage, name)
	}
}
