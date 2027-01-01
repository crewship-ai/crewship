package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
)

func TestRetainedChatExitWithoutFinalEnvelope(t *testing.T) {
	// An out-of-memory or dead container is reported as error.
	for _, gone := range []string{"stopped", "error"} {
		t.Run(gone, func(t *testing.T) { retainedChatExitWithoutFinalEnvelope(t, gone) })
	}
}

func retainedChatExitWithoutFinalEnvelope(t *testing.T, gone string) {
	ctx := t.Context()
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	mustExec(t, s.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew','retained-ws','Crew','crew')`)
	runtime := &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running"}
	s.container = runtime
	now := time.Now().UTC()
	store := work.NewStore(s.db).WithClock(func() time.Time { return now })
	req := work.HostChatRequest{RunID: "msg_restart", WorkspaceID: "retained-ws", AgentID: "retained-agent", ChatID: "chat", UserID: "user", TriggerMessageID: "question"}
	_, _, err := store.BeginHostChat(ctx, req)
	require.NoError(t, err)
	for _, phase := range []string{"request", "started"} {
		require.NoError(t, store.HostChatPhase(ctx, req.RunID, phase))
	}
	mustExec(t, s.db, `INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at) VALUES('request','crew','example.org',443,'pending_idle','now','now')`)
	mustExec(t, s.db, `INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority) VALUES('request',?,'chat','retained-agent','{}')`, req.RunID)
	now = now.Add(work.LeaseDuration + time.Second)
	expired, err := store.RecoverExpiredLeases(ctx)
	require.NoError(t, err)
	require.Len(t, expired.Reconciliation, 1)
	next := req
	next.RunID, next.TriggerMessageID = "msg_next", "next"
	_, _, err = store.BeginHostChat(ctx, next)
	require.ErrorIs(t, err, work.ErrNoWork)
	run := seedHostOutput(t, s, req.RunID, `{"type":"item.completed","item":{"type":"agent_message","text":"partial reply"}}`+"\n")
	run.Output.Adapter = "CODEX_CLI"
	run.ChatID = "chat"
	raw, err := json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(ctx, "agent_runs", run.ID, raw))
	s.recoverOrphanedRuns(ctx)
	// The capture ends at the leader. A live container could still have
	// helpers, and a different stopped container proves nothing about this run.
	for _, probe := range []struct{ state, id string }{{"running", "runtime"}, {"stopped", "other"}, {"error", "other"}, {"unknown", "runtime"}} {
		runtime.state, runtime.identity = probe.state, probe.id
		require.Error(t, s.flushRetainedOutput(ctx))
		require.Zero(t, recoveryTerminalCount(t, s, run.ID))
		_, _, err = store.BeginHostChat(ctx, next)
		require.ErrorIs(t, err, work.ErrNoWork)
	}
	runtime.state, runtime.identity = gone, "runtime"
	for range 2 {
		require.NoError(t, s.flushRetainedOutput(ctx))
	}
	p, owned, err := store.RunProjection(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, owned && p.Ready)
	require.Equal(t, "FAILED", p.Status)
	require.Equal(t, true, p.Result.Metadata["terminal_envelope_missing"])
	require.Equal(t, 1, recoveryTerminalCount(t, s, run.ID))
	var n int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM journal_entries WHERE trace_id=? AND payload LIKE '%partial reply%'`, run.ID).Scan(&n))
	require.Equal(t, 1, n)
	queue := chatqueue.NewStore(s.db)
	chats, err := queue.QueueReadyNetworkRuns(ctx)
	require.NoError(t, err)
	require.Empty(t, chats)
	var closed string
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT wait_closed_reason FROM crew_network_request_runs WHERE run_id=? AND wait_authority IS NULL AND queued_message_id IS NULL`, run.ID).Scan(&closed))
	require.Equal(t, "failed", closed)
	_, _, err = store.BeginHostChat(ctx, next)
	require.NoError(t, err)
}

func TestRetainedExitWithoutEnvelopeKeepsBackgroundReconciliation(t *testing.T) {
	ctx := t.Context()
	s := newTestServerWithDeps(t)
	s.container = &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "stopped"}
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	store, attempt := retainedWorkFixture(t, s, "retained-ws")
	run := seedHostOutput(t, s, attempt.RunID, "partial\n")
	run.Output.Adapter = "CODEX_CLI"
	raw, err := json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(ctx, "agent_runs", run.ID, raw))
	require.Error(t, s.flushRetainedOutput(ctx))
	p, owned, err := store.RunProjection(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, owned)
	require.False(t, p.Ready)
	require.Zero(t, recoveryTerminalCount(t, s, run.ID))
}

// A stop request can cross a real completion. Replay the protected output,
// including the final message, without re-running the turn or calling it stopped.
func TestRetainedChatLateSuccessAfterCancel(t *testing.T) {
	ctx := t.Context()
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	store := work.NewStore(s.db)
	req := work.HostChatRequest{RunID: "msg_late", WorkspaceID: "retained-ws", AgentID: "retained-agent", ChatID: "chat", UserID: "user", TriggerMessageID: "question"}
	admitted, _, err := store.BeginHostChat(ctx, req)
	require.NoError(t, err)
	for _, phase := range []string{"request", "started"} {
		require.NoError(t, store.HostChatPhase(ctx, req.RunID, phase))
	}
	_, err = store.RequestCancel(ctx, admitted.Item.ID, req.UserID, "stop")
	require.NoError(t, err)
	require.NoError(t, store.FinishHostChat(ctx, req.RunID, work.HostChatResult{Status: "FAILED"}))
	run := seedHostOutput(t, s, req.RunID, `{"type":"item.completed","item":{"type":"agent_message","id":"one","text":"late answer"}}
{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":2}}
`)
	run.Output.Adapter = "CODEX_CLI"
	run.ChatID = "chat"
	raw, err := json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(ctx, "agent_runs", run.ID, raw))
	for range 2 {
		require.NoError(t, s.flushRetainedOutput(ctx))
	}
	p, owned, err := store.RunProjection(ctx, run.ID)
	require.NoError(t, err)
	require.True(t, owned && p.Ready)
	require.Equal(t, "COMPLETED", p.Status)
	require.Equal(t, "late answer", p.Result.Metadata["assignment_result"])
	require.Equal(t, 1, recoveryTerminalCount(t, s, run.ID))
}

// An unreadable runtime is not an absent one, and a restart must not turn it
// into one. The confirmed end settles the turn once and never reruns it.
func TestRetainedChatWithoutEnvelopeSurvivesRestarts(t *testing.T) {
	ctx := t.Context()
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	store := work.NewStore(s.db)
	req := work.HostChatRequest{RunID: "msg_restarts", WorkspaceID: "retained-ws", AgentID: "retained-agent", ChatID: "chat", UserID: "user", TriggerMessageID: "question"}
	_, _, err := store.BeginHostChat(ctx, req)
	require.NoError(t, err)
	for _, phase := range []string{"request", "started"} {
		require.NoError(t, store.HostChatPhase(ctx, req.RunID, phase))
	}
	require.NoError(t, store.FinishHostChat(ctx, req.RunID, work.HostChatResult{Status: "FAILED"}))
	run := seedHostOutput(t, s, req.RunID, `{"type":"item.completed","item":{"type":"agent_message","text":"partial reply"}}`+"\n")
	run.Output.Adapter = "CODEX_CLI"
	run.ChatID = "chat"
	raw, err := json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(ctx, "agent_runs", run.ID, raw))
	root := filepath.Dir(filepath.Dir(run.Output.Directory))
	restart := func(c provider.ContainerProvider) {
		old := s
		s = New(old.cfg, old.logger, &Deps{DB: old.db, State: old.state, Container: c})
		t.Cleanup(s.StopBackground)
		s.container, s.journalWriter = c, old.journalWriter
		s.orchestrator = orchestrator.New(c, s.state, s.logger)
		s.orchestrator.SetHostOutputRoot(root)
		s.recoverOrphanedRuns(ctx)
	}
	next := req
	next.RunID, next.TriggerMessageID = "msg_next", "next"
	for _, c := range []provider.ContainerProvider{
		&recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running"},
		retainedChatProbe{&mockContainer{}, context.DeadlineExceeded},
	} {
		restart(c)
		require.Error(t, s.flushRetainedOutput(ctx))
		require.Zero(t, recoveryTerminalCount(t, s, run.ID))
		_, _, err = store.BeginHostChat(ctx, next)
		require.ErrorIs(t, err, work.ErrNoWork)
	}
	for range 2 {
		restart(retainedChatProbe{&mockContainer{}, fmt.Errorf("inspect: %w", provider.ErrContainerNotFound)})
		require.NoError(t, s.flushRetainedOutput(ctx))
		require.Equal(t, 1, recoveryTerminalCount(t, s, run.ID))
	}
	p, _, err := store.RunProjection(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, "FAILED", p.Status)
	_, _, err = store.BeginHostChat(ctx, req)
	require.ErrorIs(t, err, work.ErrStaleGeneration)
	var attempts int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT count(*) FROM work_attempts`).Scan(&attempts))
	require.Equal(t, 1, attempts)
	_, _, err = store.BeginHostChat(ctx, next)
	require.NoError(t, err)
}

type retainedChatProbe struct {
	*mockContainer
	err error
}

func (p retainedChatProbe) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	return nil, p.err
}
