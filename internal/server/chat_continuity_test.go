package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/ws"
)

// The subprocess only emits a synthetic Codex stream. No command in the
// transcript is executed and no network or model is involved.
func continuityCLI() {
	for i := 0; i < 112; i++ {
		code, body := 0, "ok"
		if i >= 100 {
			code, body = 1, "HTTP 403 Forbidden"
		}
		// The first calls poll one job. Background runs stop on such a streak,
		// a chat must not.
		page := max(i, 20)
		item := fmt.Sprintf(`"id":"cmd%d","type":"command_execution","command":"read https://sample%d.invalid/report"`, i, page)
		fmt.Printf("{\"type\":\"item.started\",\"item\":{%s}}\n", item)
		fmt.Printf(`{"type":"item.completed","item":{%s,"exit_code":%d,"aggregated_output":"%s"}}`+"\n", item, code, body)
	}
	for i := 0; i < 11; i++ {
		fmt.Printf(`{"type":"item.started","item":{"id":"search%d","type":"web_search"}}`+"\n", i)
	}
	var signal [1]byte
	if _, err := io.ReadFull(os.Stdin, signal[:]); err != nil {
		os.Exit(2)
	}
	for i := 10; i >= 0; i-- {
		fmt.Printf(`{"type":"item.completed","item":{"id":"search%d","type":"web_search","query":"topic %d"}}`+"\n", i, i)
	}
	if signal[0] == 's' {
		os.Exit(143)
	}
	fmt.Println(`{"type":"item.completed","item":{"id":"document","type":"file_change","changes":[{"path":"report.md","kind":"add"}],"status":"completed"}}`)
	fmt.Println(`{"type":"item.completed","item":{"type":"agent_message","text":"Document finished."}}`)
	fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`)
	os.Exit(0)
}

// An observer may detach on Stop before the process has finished emitting.
// Continue draining that process so a broken pipe cannot replace its exit status.
type continuityOutput struct{ pipe *io.PipeWriter }

func (w continuityOutput) Write(p []byte) (int, error) {
	n, err := w.pipe.Write(p)
	if errors.Is(err, io.ErrClosedPipe) {
		return len(p), nil
	}
	return n, err
}

type continuityRuntime struct {
	mockContainer
	exits     sync.Map
	processes sync.Map
	signalled atomic.Int32
	confirmed chan int
	starts    atomic.Int32
	gates     chan io.WriteCloser
	ctx       context.Context
}

func (c *continuityRuntime) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	reply := func(body string) (*provider.ExecResult, error) {
		return &provider.ExecResult{ExecID: "setup", Reader: io.NopCloser(strings.NewReader(body))}, nil
	}
	if cfg.Stdin != nil {
		b, err := io.ReadAll(cfg.Stdin)
		if err != nil {
			return nil, err
		}
		if strings.Contains(string(b), "crewship-preflight-done") {
			return reply("crewship-preflight-done\n")
		}
		return reply("")
	}

	cmdline := strings.Join(cfg.Cmd, " ")
	if !strings.Contains(cmdline, "tmux new-session") {
		if strings.Contains(cmdline, "tmux kill-session") {
			if c.confirmed == nil {
				return reply("ABSENT")
			}
			// Translate the target of the real Stop request into a signal for the
			// matching local process. The test does not execute the shell probe.
			m := regexp.MustCompile("tmux kill-session -t '=([^']+)'").FindStringSubmatch(cmdline)
			if len(m) != 2 {
				return nil, fmt.Errorf("missing target")
			}
			v, ok := c.processes.LoadAndDelete(m[1])
			if !ok {
				return reply("ABSENT")
			}
			proc := v.(*os.Process)
			c.signalled.Add(1)
			if err := proc.Signal(os.Interrupt); err != nil {
				return nil, err
			}
			return reply("ABSENT")
		}
		return reply("")
	}
	m := regexp.MustCompile("tmux new-session -d -s '([^']+)'").FindStringSubmatch(cmdline)
	if len(m) != 2 {
		return nil, fmt.Errorf("missing session")
	}
	cmd := exec.CommandContext(c.ctx, os.Args[0], "-test.run=^TestChatContinuity$")
	cmd.Env = []string{"CREWSHIP_CONTINUITY_CHILD=yes"}
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	r, w := io.Pipe()
	cmd.Stdout = continuityOutput{w}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c.processes.Store(m[1], cmd.Process)
	id := fmt.Sprintf("cli%d", c.starts.Add(1))
	c.exits.Store(id, -2)
	go func() {
		err := cmd.Wait()
		code := cmd.ProcessState.ExitCode()
		if status := cmd.ProcessState.Sys().(syscall.WaitStatus); c.confirmed != nil && status.Signaled() && status.Signal() == syscall.SIGINT {
			c.confirmed <- cmd.Process.Pid
			code = 130
			err = nil
		} else if c.confirmed == nil && code == 143 {
			err = nil
		}
		c.exits.Store(id, code)
		_ = w.CloseWithError(err)
	}()
	c.gates <- input
	return &provider.ExecResult{ExecID: id, Reader: r}, nil
}

func (c *continuityRuntime) ExecInspect(_ context.Context, id string) (bool, int, error) {
	x, ok := c.exits.Load(id)
	if !ok {
		return false, 0, nil
	}
	code := x.(int)
	return code == -2, code, nil
}

// Only chat resolution and run bookkeeping are synthetic. The bridge owns
// send reservations, dispatch, Stop and the durable message history.
type continuityResolver struct{ chatbridge.ChatResolver }

func (continuityResolver) ResolveHumanChat(_ context.Context, _, chat string) (*chatbridge.ChatInfo, error) {
	return &chatbridge.ChatInfo{AgentID: chat, AgentSlug: chat, CrewID: "crew", CrewSlug: "crew", WorkspaceID: "ws", CLIAdapter: "CODEX_CLI", LLMProvider: "OPENAI", ToolProfile: "CODING", TimeoutSecs: 25}, nil
}
func (continuityResolver) CreateRun(context.Context, string, string, string, string, string, map[string]any) error {
	return nil
}
func (continuityResolver) UpdateRunOutcome(_ context.Context, _ string, status string, _ *int, _ *string, _ map[string]any, _ string) (string, error) {
	return status, nil
}
func (continuityResolver) UpdateRun(context.Context, string, string, *int, *string, map[string]any) error {
	return nil
}
func (continuityResolver) IncrementMessageCount(context.Context, string, int) error  { return nil }
func (continuityResolver) UpdateChatTitle(context.Context, string, string) error     { return nil }
func (continuityResolver) RecordCost(context.Context, chatbridge.RunCostUsage) error { return nil }

func TestChatContinuity(t *testing.T) {
	if os.Getenv("CREWSHIP_CONTINUITY_CHILD") == "yes" {
		continuityCLI()
		return
	}
	testChatContinuity(t, false)
}

// The blocked child receives no input after Stop. Only the provider's
// targeted signal can produce the required OS exit status.
func TestChatStopProcess(t *testing.T) { testChatContinuity(t, true) }

func testChatContinuity(t *testing.T, signalStop bool) {
	cfg := config.Default()
	cfg.Storage.BasePath = t.TempDir()
	cfg.Storage.LogPath = t.TempDir()
	cfg.Auth.JWTSecret = "test-secret-for-server-routes-test-32"
	db := openTestDB(t)
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('u','u@example.invalid')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('ws','W','ws')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m','ws','u','OWNER')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew','ws','C','crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('alpha','ws','crew','A','alpha'),('beta','ws','crew','B','beta')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('alpha','ws','alpha','u'),('beta','ws','beta','u')`,
	} {
		mustExec(t, db, q)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	var active sync.WaitGroup
	runtime := &continuityRuntime{ctx: ctx, gates: make(chan io.WriteCloser, 8)}
	if signalStop {
		runtime.confirmed = make(chan int, 3)
		// A shell starts a background job (`go test &`) with SIGINT ignored, and
		// the child would inherit that and never end. A signal this process
		// handles is back at its default in a child.
		interrupts := make(chan os.Signal, 1)
		signal.Notify(interrupts, os.Interrupt)
		defer signal.Stop(interrupts)
	}
	// Rebuild the server and bridge, including the on-disk state and transcript
	// readers. Only the migrated SQLite database and storage directory survive.
	boot := func() (*Server, *chatbridge.Bridge, func()) {
		state, err := bbolt.New(filepath.Join(cfg.Storage.BasePath, "run.db"))
		if err != nil {
			t.Fatal(err)
		}
		logger := quietLogger()
		srv := New(cfg, logger, &Deps{DB: db, State: state, Container: runtime})
		srv.runCtx, srv.runCancel = context.WithCancel(ctx)
		b := chatbridge.New(srv.Orchestrator(), runtime, srv.ConversationStore(), srv.LogWriter(), continuityResolver{}, chatbridge.BridgeConfig{}, logger)
		b.SetChatQueue(chatqueue.NewStore(db), srv.WSHub())
		srv.SetChatHandler(b)
		return srv, b, func() {
			if err := srv.Shutdown(); err != nil {
				t.Error(err)
			}
		}
	}
	srv, b, shutdown := boot()
	defer func() {
		cancel()
		active.Wait()
		if shutdown != nil {
			shutdown()
		}
	}()
	// Hold each process at the boundary between the last start and
	// the first late completion. No sleeps or ordering between chats.
	begin := func(chat, key string) *continuityTurn {
		turnCtx, stop := ws.NewRunStop(ctx)
		turn := &continuityTurn{done: make(chan error, 1), stop: stop, ready: make(chan struct{}, 1)}
		bridge := b
		active.Add(1)
		go func() {
			defer active.Done()
			defer stop.End()
			turn.done <- bridge.HandleChatMessage(turnCtx, "u", chat, key, turn.observe, ws.ChatMessageOption{ClientMessageID: key})
		}()
		select {
		case turn.input = <-runtime.gates:
		case err := <-turn.done:
			t.Fatalf("%s before exec: %v", key, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return turn
	}
	checkReplay := func(chat, key string) {
		replayCtx, release := context.WithTimeout(ctx, 3*time.Second)
		defer release()
		err := b.HandleChatMessage(replayCtx, "u", chat, key, func(ws.ChatEvent) {}, ws.ChatMessageOption{ClientMessageID: key})
		var duplicate *ws.MessageAlreadyAccepted
		if !errors.As(err, &duplicate) || duplicate.MessageID == "" {
			t.Fatalf("expected accepted message for %s, got %v", key, err)
		}
	}
	alpha := begin("alpha", "first-alpha")
	beta := begin("beta", "first-beta")
	for _, turn := range []*continuityTurn{alpha, beta} {
		select {
		case <-turn.ready:
		case err := <-turn.done:
			t.Fatalf("ended before late results: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	checkReplay("alpha", "first-alpha")
	if err := beta.stop.Request(); err != nil {
		t.Fatal(err)
	}
	if signalStop {
		select {
		case pid := <-runtime.confirmed:
			t.Logf("Stop confirmed SIGINT by waitpid pid=%d", pid)
		case <-time.After(5 * time.Second):
			t.Fatalf("no process exit, signals %d", runtime.signalled.Load())
		}
		if runtime.signalled.Load() != 1 {
			t.Fatal("wrong signal count")
		}
	} else {
		if _, err := io.WriteString(beta.input, "s"); err != nil {
			t.Fatal(err)
		}
		_ = beta.input.Close()
	}
	beta.finish(t, ctx, true)
	alpha.finish(t, ctx, false)
	shutdown()
	shutdown = nil
	srv, b, shutdown = boot()
	checkReplay("alpha", "first-alpha")
	checkReplay("beta", "first-beta")
	verify := func(chat string, expected int) {
		msgs, err := srv.ConversationStore().Read(ctx, chat, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		users, replies := 0, 0
		for _, m := range msgs {
			if m.Role == conversation.RoleUser {
				users++
			}
			if m.Role == conversation.RoleAssistant && m.Content != "" {
				replies++
				checkContinuityAnswer(t, m)
			}
		}
		if replies != expected || users != 1 {
			t.Errorf("%s history: users=%d replies=%d", chat, users, replies)
		}
	}
	verify("alpha", 1)
	verify("beta", 0)
	next := begin("beta", "next-beta")
	next.finish(t, ctx, false)
	checkReplay("beta", "next-beta")
	msgs, err := srv.ConversationStore().Read(ctx, "beta", 0, 0)
	if err != nil || len(msgs) < 3 || !strings.Contains(msgs[len(msgs)-1].Content, "Document finished.") {
		t.Fatalf("next turn missing: %d messages, %v", len(msgs), err)
	}
	checkContinuityAnswer(t, msgs[len(msgs)-1])
	if n := runtime.starts.Load(); n != 3 {
		t.Fatalf("got %d CLI starts for three sends", n)
	}
}

// Starts arrive together, but results arrive in reverse order. Verify the
// stored sequence, including the final document operation, after reopening.
func checkContinuityAnswer(t *testing.T, m conversation.Message) {
	t.Helper()
	if m.Role != conversation.RoleAssistant || m.Content != "Document finished." || len(m.RunResults) != 1 {
		t.Fatalf("unexpected reply role=%s text=%q terminal results=%d", m.Role, m.Content, len(m.RunResults))
	}
	parts := m.Parts
	take := func(kind, id string) conversation.Part {
		t.Helper()
		if len(parts) == 0 || parts[0].Type != kind || parts[0].ToolID != id {
			t.Fatalf("expected %s %s at part %d", kind, id, len(m.Parts)-len(parts))
		}
		part := parts[0]
		parts = parts[1:]
		return part
	}
	for i := 0; i < 112; i++ {
		id := fmt.Sprintf("cmd%d", i)
		take("tool_call", id)
		take("tool_result", id)
	}
	for i := 0; i < 11; i++ {
		take("tool_call", fmt.Sprintf("search%d", i))
	}
	for i := 10; i >= 0; i-- {
		result := take("tool_result", fmt.Sprintf("search%d", i))
		if result.Content != fmt.Sprintf("Searched: topic %d", i) {
			t.Fatalf("search %d: %q", i, result.Content)
		}
	}
	take("tool_call", "document")
	take("tool_result", "document")
	if take("text", "").Content != m.Content || len(parts) != 0 {
		t.Fatal("expected a single final text after every result")
	}
}

type continuityTurn struct {
	done                              chan error
	stop                              *ws.RunStop
	input                             io.WriteCloser
	ready                             chan struct{}
	calls, results, refused, searches int
}

func (c *continuityTurn) observe(e ws.ChatEvent) {
	switch e.Type {
	case "tool_call":
		c.calls++
		meta, _ := e.Metadata.(map[string]any)
		if e.Content == "web_search" && meta["input"] == nil {
			c.searches++
			if c.searches == 11 {
				c.ready <- struct{}{}
			}
		}
	case "tool_result":
		c.results++
		// Failed shell output is intentionally replaced by a generic diagnostic.
		meta, _ := e.Metadata.(map[string]any)
		if meta["exit_code"] == 1 && meta["is_error"] == true {
			c.refused++
		}
	}
}

func (c *continuityTurn) finish(t *testing.T, ctx context.Context, stopped bool) {
	t.Helper()
	if !stopped {
		if _, err := io.WriteString(c.input, "x"); err != nil {
			t.Fatal(err)
		}
		_ = c.input.Close()
	}
	select {
	case err := <-c.done:
		if stopped {
			if !errors.Is(err, ws.ErrRunCancelled) {
				t.Fatalf("stop: %v", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if c.calls != 124 || c.results != 124 || c.refused != 12 || c.searches != 11 {
			t.Errorf("calls=%d results=%d refusals=%d searches=%d", c.calls, c.results, c.refused, c.searches)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
