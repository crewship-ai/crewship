package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runoutput"
)

// The history of a run nobody else settles says what ended it: the cancelled
// routine, its time limit with the number, or the agent itself.
func TestRetainedEndNamesItsCause(t *testing.T) {
	stop := func(origin string) *orchestrator.RunStopRequest {
		return &orchestrator.RunStopRequest{Origin: origin, At: time.Now()}
	}
	for _, tc := range []struct {
		name, reason string
		code         int
		asked        *orchestrator.RunStopRequest
		overLimit    bool
		kind, text   string
	}{
		{"cancelled", "execution_cancelled", 143, stop(orchestrator.RoutineStopOrigin), false, "run.cancelled", "The run was cancelled."},
		{"limit", "output_error", 137, nil, true, "run.failed", "time limit (10 min)"},
		{"limit after a failed stop", "execution_cancelled", 143, stop(orchestrator.TimeLimitOrigin), true, "run.failed", "time limit (10 min)"},
		{"too much output", "output_limit", 137, nil, false, "run.failed", "more output than one run may keep (64 MB)"},
		{"output not recorded", "output_error", 137, nil, false, "run.failed", "could not be recorded"},
		{"killed early", "execution_cancelled", 137, nil, false, "run.failed", "execution_cancelled"},
		{"failed before the cancel", "exited", 1, stop(orchestrator.RoutineStopOrigin), false, "run.failed", "exit 1"},
		{"finished before the cancel", "exited", 0, stop(orchestrator.RoutineStopOrigin), false, "run.completed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServerWithDeps(t)
			mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
			mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
			run := seedHostOutputEnded(t, s, "must-end", "partial\n", tc.code, tc.reason)
			directory := filepath.Dir(run.Output.Directory)
			require.NoError(t, runoutput.RecordHostStopConfirmed(directory, "actual-exec"))
			run.StopRequest = tc.asked
			if tc.overLimit {
				run.Output.Deadline = time.Now().Add(-time.Minute)
				run.StartedAt = run.Output.Deadline.Add(-10 * time.Minute)
				rewriteHostDeadline(t, directory, run.Output.Deadline)
			}
			raw, err := json.Marshal(run)
			require.NoError(t, err)
			require.NoError(t, s.state.Set(t.Context(), "agent_runs", run.ID, raw))
			require.NoError(t, s.projectRetainedOutput(t.Context(), run))
			var kind, payload string
			require.NoError(t, s.db.QueryRow(`SELECT entry_type,payload FROM journal_entries WHERE trace_id=? AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout')`, run.ID).Scan(&kind, &payload))
			require.Equal(t, tc.kind, kind)
			require.True(t, strings.Contains(payload, tc.text), payload)
		})
	}
}

func rewriteHostDeadline(t *testing.T, directory string, deadline time.Time) {
	t.Helper()
	identity, err := json.Marshal(runoutput.HostIdentity{Version: 1, ContainerID: "runtime", ExecID: "actual-exec", Deadline: deadline})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(directory, "identity.json"), identity, 0600))
}
