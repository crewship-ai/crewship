package server

// A finished reply must survive a server that dies while it takes the
// post-run package inventory (container.snapshot).
//
// A child process runs the real Server API, the real IPC resolver, the real
// chat bridge and the real orchestrator against on-disk stores, and blocks in
// the first inventory probe. The parent kills it with SIGKILL there, so no
// defer, drain or close runs, then builds a new Server on the same files, runs
// the recovery steps of Server.Start and reads the chat history.
//
// Two things differ from a real crash: the container runtime is a fixture (the
// agent's output is scripted), and the operating system survives, so this
// proves nothing about power loss.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

const (
	replyCrashChildEnv = "CREWSHIP_REPLY_CRASH_CHILD"
	replyCrashUser     = "crash-user"
	replyCrashChat     = "crash-chat"
	replyCrashToken    = "reply-crash-internal-token"
	replyCrashText     = "The finished answer."
	replyCrashOutput   = `{"type":"system","subtype":"init","model":"claude-test"}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","id":"t0","input":{"command":"echo 1"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t0","content":"1"}]}}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"The finished "}}}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"answer."}}}
{"type":"result","subtype":"success","is_error":false,"num_turns":1,"usage":{"input_tokens":1,"output_tokens":1}}
`
)

// replyCrashRetainedContainer builds the provider for the protected host
// capture transport. Set only where that transport exists.
var replyCrashRetainedContainer func(replyCrashContainer) provider.ContainerProvider

// replyCrashContainer scripts the agent and blocks in the first package probe,
// after saying so on disk.
type replyCrashContainer struct {
	*mockContainer
	root string
}

func (c replyCrashContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	reply := func(id, text string) (*provider.ExecResult, error) {
		return &provider.ExecResult{ExecID: id, Reader: io.NopCloser(strings.NewReader(text))}, nil
	}
	if strings.Contains(strings.Join(cfg.Cmd, " "), "dpkg-query") {
		if err := os.WriteFile(filepath.Join(c.root, "inventory"), nil, 0o600); err != nil {
			return nil, err
		}
		select {}
	}
	for _, v := range cfg.Env {
		if strings.HasPrefix(v, "HOME=") && cfg.Stdin == nil {
			return reply("agent-exec", replyCrashOutput)
		}
	}
	return reply("noop", "")
}

func replyCrashServer(t *testing.T, root string, retained bool) *Server {
	t.Helper()
	db, err := database.Open("file:" + filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	state, err := bbolt.New(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	cfg := config.Default()
	cfg.Auth.JWTSecret = "test-secret-for-server-tests-32-chars"
	cfg.Auth.InternalToken = replyCrashToken
	cfg.Storage.BasePath = filepath.Join(root, "storage")
	cfg.Storage.LogPath = filepath.Join(root, "logs")
	cfg.Container.SidecarEnabled = false
	container := replyCrashContainer{mockContainer: &mockContainer{}, root: root}
	var ctr provider.ContainerProvider = container
	if retained {
		cfg.Storage.RunOutputPath = filepath.Join(root, "run-output")
		ctr = replyCrashRetainedContainer(container)
	}
	s := newServerForTest(t, cfg, logging.New("error", "json", os.Stderr), &Deps{DB: db.DB, State: state, Container: ctr})
	t.Cleanup(s.StopBackground)
	s.startedAt = time.Now()
	return s
}

// TestReplyCrashChild is the process TestFinishedReplySurvivesKillDuringInventory kills.
func TestReplyCrashChild(t *testing.T) {
	mode, root, ok := strings.Cut(os.Getenv(replyCrashChildEnv), ":")
	if !ok {
		return
	}
	s := replyCrashServer(t, root, mode == "retained")
	s.runCtx = t.Context() // normally set by Start
	api := httptest.NewServer(s.httpServer.Handler)
	bridge := chatbridge.New(s.Orchestrator(), s.container, s.ConversationStore(), s.LogWriter(),
		chatbridge.NewIPCResolver(api.URL, replyCrashToken, s.logger), chatbridge.BridgeConfig{}, s.logger)
	err := bridge.HandleChatMessage(context.Background(), replyCrashUser, replyCrashChat, "question", func(e ws.ChatEvent) {
		if e.Type == "error" {
			fmt.Fprintln(os.Stderr, "stream error:", e.Content)
		}
		if e.Type == "done" {
			_ = os.WriteFile(filepath.Join(root, "done"), nil, 0o600)
		}
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "turn failed:", err)
		os.Exit(1)
	}
	select {} // the parent ends this process
}

func TestFinishedReplySurvivesKillDuringInventory(t *testing.T) {
	t.Run("legacy", func(t *testing.T) { checkReplySurvivesKill(t, false) })
	if replyCrashRetainedContainer != nil {
		t.Run("retained", func(t *testing.T) {
			requireProtectedHostUID(t)
			checkReplySurvivesKill(t, true)
		})
	}
}

func checkReplySurvivesKill(t *testing.T, retained bool) {
	// Protected capture refuses a spool under a shared, unsticky ancestor.
	root, err := os.MkdirTemp("/tmp", "crewship-reply-crash-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if root, err = filepath.EvalSymlinks(root); err != nil {
		t.Fatal(err)
	}
	seed := testutil.MigratedDBAt(t, filepath.Join(root, "test.db"))
	mustExec(t, seed.DB, `INSERT INTO users(id,email,full_name) VALUES(?,'crash@example.com','Crash')`, replyCrashUser)
	mustExec(t, seed.DB, `INSERT INTO workspaces(id,name,slug) VALUES('crash-ws','Crash','crash-ws')`)
	mustExec(t, seed.DB, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('crash-wm','crash-ws',?,'OWNER')`, replyCrashUser)
	mustExec(t, seed.DB, `INSERT INTO crews(id,workspace_id,name,slug,cached_image) VALUES('crash-crew','crash-ws','Crash','crash-crew','crewship-cache:ready')`)
	mustExec(t, seed.DB, `INSERT INTO agents(id,crew_id,workspace_id,name,slug,cli_adapter,tool_profile,timeout_seconds,memory_enabled) VALUES('crash-agent','crash-crew','crash-ws','Agent','crash-agent','CLAUDE_CODE','CODING',60,0)`)
	mustExec(t, seed.DB, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES(?,'crash-ws','crash-agent',?,'private')`, replyCrashChat, replyCrashUser)
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	mode := "legacy"
	if retained {
		mode = "retained"
		if err := os.Mkdir(filepath.Join(root, "run-output"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(executable, "-test.run=^TestReplyCrashChild$")
	child.Env = append(os.Environ(), replyCrashChildEnv+"="+mode+":"+root)
	var output strings.Builder
	child.Stdout, child.Stderr = &output, &output
	// The capture helper inherits nothing, but never wait on a stray pipe.
	child.WaitDelay = 5 * time.Second
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = child.Wait(); close(ended) }()
	reached := false
	for deadline := time.After(60 * time.Second); !reached; {
		select {
		case <-ended:
			t.Fatalf("the turn ended before the inventory:\n%s", output.String())
		case <-deadline:
			_ = child.Process.Kill()
			<-ended
			t.Fatalf("the turn never reached the inventory:\n%s", output.String())
		case <-time.After(10 * time.Millisecond):
			_, err := os.Stat(filepath.Join(root, "inventory"))
			reached = err == nil
		}
	}
	_ = child.Process.Kill()
	<-ended
	_, doneErr := os.Stat(filepath.Join(root, "done"))

	// The recovery steps of Server.Start, in its order, on a new Server.
	s := replyCrashServer(t, root, retained)
	ctx := t.Context()
	if err := s.flushRecoveredStops(ctx); err != nil {
		t.Fatal(err)
	}
	if err := chatbridge.RecoverRuntimePreparations(ctx, s.state, s.convStore, s.db); err != nil {
		t.Fatal(err)
	}
	s.recoverOrphanedRuns(ctx)
	// Retained output settles a chat turn only after the dead server's lease
	// ran out. Move the clock instead of waiting it out.
	leases := work.NewStore(s.db).WithClock(func() time.Time { return time.Now().UTC().Add(work.LeaseDuration + time.Second) })
	if _, err := leases.RecoverExpiredLeases(ctx); err != nil {
		t.Fatal(err)
	}
	s.reconcileRecoveredRuntimes(ctx)
	if err := s.flushRetainedOutput(ctx); err != nil {
		t.Errorf("retained projection: %v", err)
	}

	messages, err := s.convStore.Read(ctx, replyCrashChat, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	history, _ := json.MarshalIndent(messages, "", "  ")
	var runID, workState, terminal string
	if err := s.db.QueryRowContext(ctx, `SELECT a.run_id, i.state, COALESCE((SELECT group_concat(entry_type) FROM journal_entries
		WHERE trace_id=a.run_id AND entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout')),'')
		FROM work_attempts a JOIN work_items i ON i.id=a.work_id`).Scan(&runID, &workState, &terminal); err != nil {
		t.Fatal(err)
	}
	var replies []conversation.Message
	for _, m := range messages {
		if m.Role != conversation.RoleUser {
			replies = append(replies, m)
		}
	}
	if len(messages) != len(replies)+1 || len(replies) != 1 || replies[0].Role != conversation.RoleAssistant || replies[0].Content != replyCrashText {
		t.Fatalf("history after restart must hold the question and exactly one complete reply (work %s, terminal entries %q):\n%s", workState, terminal, history)
	}
	var parts []string
	for _, p := range replies[0].Parts {
		parts = append(parts, p.Type)
	}
	if got := strings.Join(parts, ","); got != "tool_call,tool_result,text" {
		t.Errorf("structured parts = %s:\n%s", got, history)
	}
	if doneErr != nil {
		t.Error("done was not sent before the inventory")
	}
	// The turn settled before the kill, so recovery had nothing to decide.
	if replies[0].RunID != runID || workState != string(work.StateSucceeded) || terminal != "run.completed" {
		t.Errorf("reply run %q, want %q; work %s, terminal entries %q", replies[0].RunID, runID, workState, terminal)
	}
}
