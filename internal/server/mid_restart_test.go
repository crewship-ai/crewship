package server

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/work"
)

// The parent owns the synthetic capture across two server processes.
// The first is killed after admission. The replacement must block the next
// turn until the late completion is projected exactly once, and the chat must
// then show the whole reply once.
func TestChatMidRunRestart(t *testing.T) {
	ctx := t.Context()
	const id = "msg_restart"
	root := os.Getenv("TEST_CHAT_MID_ROOT")
	if root == "" {
		requireProtectedHostUID(t)
		baseDir := os.Getenv("CREWSHIP_HOST_CAPTURE_TEST_TMPDIR")
		if baseDir == "" {
			baseDir = "/tmp"
		}
		base, err := os.MkdirTemp(baseDir, "mid-chat-")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		root, err = filepath.EvalSymlinks(base)
		require.NoError(t, err)
		dir := filepath.Join(root, id)
		require.NoError(t, os.Mkdir(dir, 0700))
		identity, err := json.Marshal(runoutput.HostIdentity{Version: 1, ContainerID: "runtime", ExecID: "actual-exec", Deadline: time.Now().Add(time.Minute)})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "identity.json"), identity, 0600))
		spool, err := runoutput.Create(filepath.Join(dir, "output"), runoutput.DefaultLimit)
		require.NoError(t, err)
		defer spool.Close()
		write := func(line string) {
			t.Helper()
			_, err := spool.Write("stdout", []byte(line+"\n"))
			require.NoError(t, err)
		}
		boot := func(phase string) *exec.Cmd {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChatMidRunRestart$", "-test.timeout=40s")
			cmd.Env = []string{"TEST_CHAT_MID_ROOT=" + root, "TEST_CHAT_PHASE=" + phase, "TMPDIR=" + root}
			cmd.Stdout = os.Stderr
			cmd.Stderr = os.Stderr
			require.NoError(t, cmd.Start())
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			})
			t.Log(phase, cmd.Process.Pid)
			return cmd
		}
		wait := func(name string) {
			require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(root, name)); return err == nil }, 20*time.Second, 20*time.Millisecond)
		}
		first := boot("first")
		wait("active")
		write(`{"type":"item.started","item":{"type":"web_search","id":"search1"}}`)
		require.NoError(t, first.Process.Kill())
		require.Error(t, first.Wait())
		require.Equal(t, -1, first.ProcessState.ExitCode())
		second := boot("second")
		wait("reopened")
		write(`{"type":"item.completed","item":{"type":"web_search","id":"search1","query":"topic"}}`)
		write(`{"type":"item.completed","item":{"type":"agent_message","id":"one","text":"late answer"}}`)
		write(`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":2}}`)
		require.NoError(t, spool.Finish(0, "exited"))
		require.NoError(t, os.WriteFile(filepath.Join(root, "done"), nil, 0600))
		require.NoError(t, second.Wait())
		return
	}
	db, err := database.Open("file:" + filepath.Join(root, "chat.db"))
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, database.Migrate(ctx, db.DB, quietLogger()))
	cfg := config.Default()
	cfg.Storage.BasePath = root
	cfg.Storage.LogPath = filepath.Join(root, "logs")
	cfg.Auth.JWTSecret = "test-secret-for-server-routes-test-32"
	state, err := bbolt.New(filepath.Join(root, "run.db"))
	require.NoError(t, err)
	runtime := &recoveredProbeContainer{mockContainer: &mockContainer{}, state: "running", identity: "runtime"}
	s := New(cfg, quietLogger(), &Deps{DB: db.DB, State: state, Container: runtime})
	s.runCtx, s.runCancel = context.WithCancel(ctx)
	defer s.Shutdown()
	s.orchestrator.SetHostOutputRoot(root)
	now := time.Now().UTC()
	store := work.NewStore(s.db).WithClock(func() time.Time { return now })
	req := work.HostChatRequest{RunID: id, WorkspaceID: "retained-ws", AgentID: "retained-agent", ChatID: "chat", UserID: "user", TriggerMessageID: "question"}
	if os.Getenv("TEST_CHAT_PHASE") == "first" {
		mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
		mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
		mustExec(t, s.db, `INSERT INTO chats(id,workspace_id,agent_id,mode,message_count) VALUES('chat','retained-ws','retained-agent','CHAT',1)`)
		_, _, err = store.BeginHostChat(ctx, req)
		require.NoError(t, err)
		require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "question", Role: conversation.RoleUser, Content: "question"}))
		// What the observer had saved before the server died.
		require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "fragment", RunID: id, Role: conversation.RoleAssistant, Content: "late"}))
		for _, phase := range []string{"request", "started"} {
			require.NoError(t, store.HostChatPhase(ctx, id, phase))
		}
		identity, err := runoutput.ReadHostIdentity(filepath.Join(root, id))
		require.NoError(t, err)
		run := orchestrator.RunState{ID: id, ChatID: "chat", AgentID: req.AgentID, AgentSlug: "retained", WorkspaceID: req.WorkspaceID, ContainerID: "runtime", ExecID: "actual-exec", Status: "running", StartedAt: now, Output: &orchestrator.RunOutputState{Version: 2, Directory: filepath.Join(root, id, "output"), Deadline: identity.Deadline, Adapter: "CODEX_CLI",
			Secrets: orchestrator.ProveRunSecrets(orchestrator.AgentRunRequest{RunID: id})}}
		raw, err := json.Marshal(run)
		require.NoError(t, err)
		require.NoError(t, state.Set(ctx, "agent_runs", id, raw))
		require.NoError(t, os.WriteFile(filepath.Join(root, "active"), nil, 0600))
		time.Sleep(30 * time.Second)
		t.Fatal("not stopped")
	}
	// Advance the lease clock without waiting for a real lease timeout.
	now = now.Add(work.LeaseDuration + time.Second)
	expired, err := store.RecoverExpiredLeases(ctx)
	require.NoError(t, err)
	require.Len(t, expired.Reconciliation, 1)
	next := req
	next.RunID = "msg_next"
	next.TriggerMessageID = "next"
	_, _, err = store.BeginHostChat(ctx, next)
	require.ErrorIs(t, err, work.ErrNoWork)
	require.Zero(t, recoveryTerminalCount(t, s, id))
	require.NoError(t, os.WriteFile(filepath.Join(root, "reopened"), nil, 0600))
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(root, "done")); return err == nil }, 10*time.Second, 20*time.Millisecond)
	runtime.state = "stopped"
	for range 2 {
		require.NoError(t, s.flushRetainedOutput(ctx))
	}
	p, owned, err := store.RunProjection(ctx, id)
	require.NoError(t, err)
	require.True(t, owned && p.Ready)
	require.Equal(t, "COMPLETED", p.Status)
	require.Equal(t, "late answer", p.Result.Metadata["assignment_result"])
	require.Equal(t, 1, recoveryTerminalCount(t, s, id))
	messages, err := s.convStore.Read(ctx, "chat", 0, 0)
	require.NoError(t, err)
	require.Len(t, messages, 2, "the question and one reply, without the fragment")
	require.Equal(t, "question", messages[0].ID)
	require.Equal(t, conversation.RoleAssistant, messages[1].Role)
	require.Equal(t, id, messages[1].RunID)
	require.Equal(t, "late answer", messages[1].Content)
	require.Empty(t, failureText(messages[1]))
	var count int
	require.NoError(t, s.db.QueryRow(`SELECT message_count FROM chats WHERE id='chat'`).Scan(&count))
	require.Equal(t, 2, count)
	_, _, err = store.BeginHostChat(ctx, next)
	require.NoError(t, err)
}
