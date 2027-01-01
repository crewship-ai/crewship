package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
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
	require.Equal(t, "FAILED", projection.Status)
	require.Nil(t, projection.Result.ExitCode)
	require.Equal(t, "saved", projection.Result.Metadata["partial"])
	require.NoError(t, nextChatTurn(store, t))
	require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
}

func TestRestartDirectChatErrorRequiresSameAttempt(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"wrong chat", "replaced exec", "different locator", "settled"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s, store, run := directChatErrorFixture(t)
			switch tc {
			case "wrong chat":
				run.ChatID = "different"
			case "replaced exec":
				s.recoverOrphanedRuns(ctx)
				run.ExecID = "replacement"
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
	t.Parallel()
	for _, tc := range []struct {
		name, state string
		err         error
		gone        bool
	}{
		{"missing", "", fmt.Errorf("inspect: %w", provider.ErrContainerNotFound), true},
		{"inspect failure", "", context.DeadlineExceeded, false},
		{"dead container", "error", nil, true},
		{"unknown state", "creating", nil, false},
		{"stopped", "stopped", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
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

// reopenedServer is the next server process on the same database, runtime
// records and container. Nothing held in memory by the earlier one survives.
func reopenedServer(t *testing.T, old *Server) *Server {
	t.Helper()
	next := newServerForTest(t, old.cfg, old.logger, &Deps{DB: old.db, State: old.state, Container: old.container})
	next.startedAt = time.Now()
	next.container = old.container
	next.orchestrator = orchestrator.New(old.container, next.state, next.logger)
	next.journalWriter = old.journalWriter
	return next
}

// The turn stays parked over any number of restarts while its container works,
// even once the leader is gone. The end settles it once and never reruns it.
func TestUnconfirmedChatErrorSurvivesRepeatedRestarts(t *testing.T) {
	ctx := t.Context()
	s, store, _ := directChatErrorFixture(t)
	runtime := s.container.(*recoveredProbeContainer)
	before, err := s.state.Get(ctx, "agent_runs", interruptedRun)
	require.NoError(t, err)
	for range 3 {
		s = reopenedServer(t, s)
		s.recoverOrphanedRuns(ctx)
		s.reconcileRecoveredRuntimes(ctx)
		require.NoError(t, s.flushRecoveredStops(ctx))
		require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
		require.Zero(t, recoveryTerminalCount(t, s, interruptedRun))
		after, err := s.state.Get(ctx, "agent_runs", interruptedRun)
		require.NoError(t, err)
		require.JSONEq(t, string(before), string(after))
	}
	runtime.state = "stopped"
	for range 2 {
		s = reopenedServer(t, s)
		s.recoverOrphanedRuns(ctx)
		s.reconcileRecoveredRuntimes(ctx)
		require.NoError(t, s.flushRecoveredStops(ctx))
		require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
	}
	_, _, err = store.BeginHostChat(ctx, work.HostChatRequest{RunID: interruptedRun, WorkspaceID: "ws", AgentID: "agent", ChatID: "chat", UserID: "user", TriggerMessageID: "message"})
	require.ErrorIs(t, err, work.ErrStaleGeneration)
	var attempts, queued int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM work_attempts),(SELECT count(*) FROM work_items WHERE state='queued')`).Scan(&attempts, &queued))
	require.Equal(t, 1, attempts)
	require.Zero(t, queued)
	require.NoError(t, nextChatTurn(store, t))
}

// Without a restart nobody else looks at a turn parked while the server runs.
func TestRunningServerReleasesParkedChatError(t *testing.T) {
	ctx := t.Context()
	s, store, _ := directChatErrorFixture(t)
	sweep := func() {
		s.reconcileRecoveredRuntimes(ctx)
		require.NoError(t, s.flushRecoveredStops(ctx))
	}
	sweep()
	require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
	require.Zero(t, recoveryTerminalCount(t, s, interruptedRun))
	s.container.(*recoveredProbeContainer).state = "stopped"
	sweep()
	sweep()
	require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
	require.NoError(t, nextChatTurn(store, t))
}

// An out-of-memory or dead container is reported as error, and a stop that had
// failed before the turn was parked does not keep the chat blocked either.
func TestParkedChatErrorEndsWithItsContainer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, container, stop string }{
		{"dead container", "error", ""},
		{"refused stop", "stopped", orchestrator.StopStateRefused},
		{"unconfirmed stop", "stopped", orchestrator.StopStateUnconfirmed},
	} {
		for _, restart := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/restart=%v", tc.name, restart), func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				s, store, run := directChatErrorFixture(t)
				if tc.stop != "" {
					run.StopRequest = &orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, At: time.Now(), State: tc.stop}
					raw, err := json.Marshal(run)
					require.NoError(t, err)
					require.NoError(t, s.state.Set(ctx, "agent_runs", run.ID, raw))
				}
				if restart {
					s.recoverOrphanedRuns(ctx)
				}
				s.reconcileRecoveredRuntimes(ctx)
				require.NoError(t, s.flushRecoveredStops(ctx))
				require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
				s.container.(*recoveredProbeContainer).state = tc.container
				s.reconcileRecoveredRuntimes(ctx)
				require.NoError(t, s.flushRecoveredStops(ctx))
				require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
				require.NoError(t, nextChatTurn(store, t))
			})
		}
	}
}

// Stop ends a parked turn once the agent itself is proven gone, or says why it
// could not. A command the agent left, perhaps on purpose, does not hold the
// chat: the person is told to check it. Without a Stop it does hold the chat.
func TestStopParkedChatError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		set     func(*recoveredProbeContainer)
		stopped bool
		reason  string
		free    bool
	}{
		{"working agent", func(c *recoveredProbeContainer) { c.lives = true }, true, "", true},
		{"ended agent", func(*recoveredProbeContainer) {}, false, ws.CancelReasonEnded, true},
		{"helper left", func(c *recoveredProbeContainer) { c.left = "SOMETHING" }, true, ws.CancelReasonCommandMayFinish, true},
		{"helper unknown", func(c *recoveredProbeContainer) { c.left = "UNREADABLE" }, true, ws.CancelReasonCommandMayFinish, true},
		{"working agent with helper", func(c *recoveredProbeContainer) { c.lives, c.left = true, "SOMETHING" }, true, ws.CancelReasonCommandMayFinish, true},
		{"agent survives the stop", func(c *recoveredProbeContainer) { c.answer = "PRESENT" }, false, ws.CancelReasonUnconfirmed, false},
		{"unreadable runtime", func(c *recoveredProbeContainer) { c.err = errors.New("unavailable") }, false, ws.CancelReasonUnconfirmed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s, store, _ := directChatErrorFixture(t)
			tc.set(s.container.(*recoveredProbeContainer))
			stopped, reason := s.stopDetachedChat(ctx, "stranger", "chat")
			require.False(t, stopped)
			require.Empty(t, reason)
			s.reconcileRecoveredRuntimes(ctx)
			require.NoError(t, s.flushRecoveredStops(ctx))
			require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
			stopCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			stopped, reason = s.stopDetachedChat(stopCtx, "user", "chat")
			require.Equal(t, tc.stopped, stopped)
			require.Equal(t, tc.reason, reason)
			if !tc.free {
				require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
				require.Zero(t, recoveryTerminalCount(t, s, interruptedRun))
				return
			}
			s.reconcileRecoveredRuntimes(ctx)
			require.NoError(t, s.flushRecoveredStops(ctx))
			require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
			warnings := 0
			msgs, err := s.convStore.Read(ctx, "chat", 0, 0)
			require.NoError(t, err)
			for _, m := range msgs {
				if m.Content == leftCommandChatMessage {
					warnings++
				}
			}
			want := 0
			if tc.reason == ws.CancelReasonCommandMayFinish {
				want = 1
			}
			require.Equal(t, want, warnings)
			require.NoError(t, nextChatTurn(store, t))
		})
	}
}

// The server can also die after the error was recorded and before the turn was
// parked. Then the expired lease parks it, with the same unknown outcome.
func TestChatErrorParkedByExpiredLease(t *testing.T) {
	for _, restart := range []bool{true, false} {
		ctx := t.Context()
		s, store, _ := restartedChatServer(t, "ABSENT", true)
		raw, err := s.state.Get(ctx, "agent_runs", interruptedRun)
		require.NoError(t, err)
		var run orchestrator.RunState
		require.NoError(t, json.Unmarshal(raw, &run))
		run.Status, run.ExecID = "error", "exec"
		raw, err = json.Marshal(run)
		require.NoError(t, err)
		require.NoError(t, s.state.Set(ctx, "agent_runs", interruptedRun, raw))
		if restart {
			s.recoverOrphanedRuns(ctx)
		}
		s.reconcileRecoveredRuntimes(ctx)
		require.NoError(t, s.flushRecoveredStops(ctx))
		require.ErrorIs(t, nextChatTurn(store, t), work.ErrNoWork)
		s.container.(*recoveredProbeContainer).state = "stopped"
		s.reconcileRecoveredRuntimes(ctx)
		require.NoError(t, s.flushRecoveredStops(ctx))
		require.Equal(t, 1, recoveryTerminalCount(t, s, interruptedRun))
		require.NoError(t, nextChatTurn(store, t))
	}
}
