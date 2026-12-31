package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

func TestRecoveredStopRetryWarnings(t *testing.T) {
	s := newTestServerWithDeps(t)
	var logs bytes.Buffer
	s.logger = slog.New(slog.NewTextHandler(&logs, nil))
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('rw','Recovery','rw')`)
	seed := func(id string) {
		t.Helper()
		raw, err := json.Marshal(orchestrator.RunState{ID: id, AgentID: "agent-" + id, WorkspaceID: "rw", Status: "cancelled", StopJournalPending: true})
		require.NoError(t, err)
		require.NoError(t, s.state.Set(t.Context(), "agent_runs", id, raw))
	}
	for _, id := range []string{"a", "b", "c"} {
		seed(id)
	}
	var warnings stopRetryWarnings
	tick := func(i int) { s.retryRecoveredStops(t.Context(), &warnings, i) }
	const detail = "recovered stop history not projected"
	const summary = "confirmed stop history pending retry"
	tick(0)
	require.Equal(t, 3, strings.Count(logs.String(), detail))
	require.Equal(t, 1, strings.Count(logs.String(), summary))
	for i := 1; i < 40; i++ {
		tick(i)
	}
	t.Logf("40 ticks, 3 missing agents: %d warnings", strings.Count(logs.String(), "level=WARN"))
	require.Equal(t, 3, strings.Count(logs.String(), detail))
	require.Equal(t, 4, strings.Count(logs.String(), summary))
	require.Equal(t, 3, strings.Count(logs.String(), "repeated_missing_owner=30"))
	for _, id := range []string{"a", "b", "c"} {
		require.True(t, pendingStop(t, s, id))
		require.Zero(t, recoveryTerminalCount(t, s, id))
	}

	// A new missing agent is visible immediately even between summaries.
	tick(40)
	logs.Reset()
	seed("d")
	tick(41)
	require.Equal(t, 1, strings.Count(logs.String(), detail))
	require.Contains(t, logs.String(), "run_id=d")
	require.Contains(t, logs.String(), summary)

	// A retry must still publish the stop as soon as ownership is confirmed.
	// An unrelated failure for another known run must not be coalesced.
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('other','Other','other')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES
		('agent-a','rw','A','a','RUNNING'),('agent-b','other','B','b','RUNNING')`)
	logs.Reset()
	tick(42)
	require.False(t, pendingStop(t, s, "a"))
	require.Equal(t, 1, recoveryTerminalCount(t, s, "a"))
	require.True(t, pendingStop(t, s, "b"))
	require.Contains(t, logs.String(), "workspace disagrees with agent")
	require.Contains(t, logs.String(), "run_id=b")
	require.Contains(t, logs.String(), summary)
	// Removing the conflict makes b a missing owner again, a fresh warning.
	mustExec(t, s.db, `UPDATE agents SET deleted_at=CURRENT_TIMESTAMP WHERE id='agent-b'`)
	logs.Reset()
	tick(43)
	require.Equal(t, 1, strings.Count(logs.String(), detail))
	require.Contains(t, logs.String(), "run_id=b")

	// Explicit callers still get the full error and one warning per failure.
	logs.Reset()
	require.Error(t, s.flushRecoveredStops(t.Context()))
	require.Equal(t, 3, strings.Count(logs.String(), detail))
}
