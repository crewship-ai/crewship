package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
)

func directChatErrorFixture(t *testing.T) (*Server, *work.Store, orchestrator.RunState) {
	t.Helper()
	ctx := t.Context()
	s, store, _ := restartedChatServer(t, "ABSENT", false)
	require.NoError(t, store.FinishHostChat(ctx, interruptedRun, work.HostChatResult{Status: "FAILED", Result: work.RunResult{Metadata: map[string]any{"partial": "saved"}}}))
	raw, err := s.state.Get(ctx, "agent_runs", interruptedRun)
	require.NoError(t, err)
	var run orchestrator.RunState
	require.NoError(t, json.Unmarshal(raw, &run))
	run.Status, run.ExecID = "error", "exec"
	raw, err = json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(ctx, "agent_runs", interruptedRun, raw))
	return s, store, run
}

// A direct exec can lose its observer before inspection. The controller's
// error status is not a terminal receipt, even if the leader is gone.
func TestRestartTracksUnconfirmedChatError(t *testing.T) {
	ctx := t.Context()
	s, store, _ := directChatErrorFixture(t)
	s.recoverOrphanedRuns(ctx)
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	require.Zero(t, recoveryTerminalCount(t, s, interruptedRun))
	runtime := s.container.(*recoveredProbeContainer)
	runtime.state, runtime.identity = "stopped", "different"
	s.reconcileRecoveredRuntimes(ctx)
	require.NoError(t, s.flushRecoveredStops(ctx))
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	runtime.identity = "runtime"
	for range 2 {
		s.reconcileRecoveredRuntimes(ctx)
		require.NoError(t, s.flushRecoveredStops(ctx))
	}
	projection, owned, err := store.RunProjection(ctx, interruptedRun)
	require.NoError(t, err)
	require.True(t, owned && projection.Ready)
	require.Equal(t, "CANCELLED", projection.Status)
	require.Nil(t, projection.Result.ExitCode)
	require.Equal(t, "saved", projection.Result.Metadata["partial"])
	require.NoError(t, nextChatTurn(store, t))
	require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
}

func TestRestartDirectChatErrorRequiresSameAttempt(t *testing.T) {
	for _, tc := range []string{"wrong chat", "replaced exec", "missing exec", "different locator", "settled"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			s, store, run := directChatErrorFixture(t)
			switch tc {
			case "wrong chat":
				run.ChatID = "different"
			case "replaced exec":
				s.recoverOrphanedRuns(ctx)
				run.ExecID = "replacement"
			case "missing exec":
				run.ExecID = ""
			case "different locator":
				mustExec(t, s.db, `UPDATE work_attempts SET runtime_locator='other' WHERE run_id=?`, run.ID)
			case "settled":
				mustExec(t, s.db, `UPDATE work_attempts SET runtime_end_confirmed_at='2025-01-01T00:00:00Z' WHERE run_id=?`, run.ID)
			}
			raw, err := json.Marshal(run)
			require.NoError(t, err)
			require.NoError(t, s.state.Set(ctx, "agent_runs", run.ID, raw))
			s.container.(*recoveredProbeContainer).state = "stopped"
			if tc != "replaced exec" {
				s.recoverOrphanedRuns(ctx)
			}
			s.reconcileRecoveredRuntimes(ctx)
			require.NoError(t, s.flushRecoveredStops(ctx))
			require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
			got, err := s.state.Get(ctx, "agent_runs", run.ID)
			require.NoError(t, err)
			require.JSONEq(t, string(raw), string(got))
		})
	}
}

type directChatProbe struct {
	*mockContainer
	state string
	err   error
}

func (p directChatProbe) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	if p.err != nil {
		return nil, p.err
	}
	return &provider.ContainerStatus{ID: id, State: p.state}, nil
}

func TestRestartDirectChatContainerEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		err         error
		gone        bool
	}{
		{"missing", "", fmt.Errorf("inspect: %w", provider.ErrContainerNotFound), true},
		{"inspect failure", "", context.DeadlineExceeded, false},
		{"ambiguous provider error", "error", nil, false},
		{"stopped", "stopped", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, store, _ := directChatErrorFixture(t)
			s.container = directChatProbe{&mockContainer{}, tc.state, tc.err}
			s.recoverOrphanedRuns(ctx)
			if tc.gone {
				require.NoError(t, nextChatTurn(store, t))
				require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
			} else {
				require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
				require.Zero(t, recoveryTerminalCount(t, s, interruptedRun))
			}
		})
	}
}
