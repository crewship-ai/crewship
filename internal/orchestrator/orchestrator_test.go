package orchestrator

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// execBinaryInScript reports whether `bin` appears in `script` as a standalone
// command name (i.e. as the first non-space token after the start-of-string
// or one of the common shell delimiters: space, semicolon, ampersand, pipe,
// newline, equals-sign-after-env-var-block). Used by the test mock to spot
// CLI invocations buried inside `sh -c "tmux new-session ... claude ..."`
// wrappers, which are the actual production shape RunAgent emits.
func execBinaryInScript(script, bin string) bool {
	if bin == "" {
		return false
	}
	// Cheap pre-check.
	idx := 0
	for {
		hit := strings.Index(script[idx:], bin)
		if hit < 0 {
			return false
		}
		pos := idx + hit
		// Left boundary: start, or a delimiter that means "next token".
		left := byte(0)
		if pos > 0 {
			left = script[pos-1]
		}
		switch left {
		case 0, ' ', '\t', '\n', ';', '&', '|', '"', '\'', '`':
			// Right boundary: end, or a delimiter that means "token over".
			endPos := pos + len(bin)
			right := byte(0)
			if endPos < len(script) {
				right = script[endPos]
			}
			switch right {
			case 0, ' ', '\t', '\n', ';', '&', '|', '"', '\'', '`':
				return true
			}
		}
		idx = pos + len(bin)
		if idx >= len(script) {
			return false
		}
	}
}

// in-memory state mock
type memState struct {
	data map[string]map[string][]byte
}

func newMemState() *memState {
	return &memState{data: make(map[string]map[string][]byte)}
}
func (m *memState) Get(_ context.Context, bucket, key string) ([]byte, error) {
	if b, ok := m.data[bucket]; ok {
		return b[key], nil
	}
	return nil, nil
}
func (m *memState) Set(_ context.Context, bucket, key string, value []byte) error {
	if m.data[bucket] == nil {
		m.data[bucket] = make(map[string][]byte)
	}
	m.data[bucket][key] = value
	return nil
}
func (m *memState) Delete(_ context.Context, bucket, key string) error {
	if b, ok := m.data[bucket]; ok {
		delete(b, key)
	}
	return nil
}
func (m *memState) List(_ context.Context, bucket string) (map[string][]byte, error) {
	return m.data[bucket], nil
}
func (m *memState) ListByPrefix(_ context.Context, bucket, prefix string) (map[string][]byte, error) {
	result := make(map[string][]byte)
	for k, v := range m.data[bucket] {
		if strings.HasPrefix(k, prefix) {
			result[k] = v
		}
	}
	return result, nil
}
func (m *memState) Close() error { return nil }

// mock container provider
type mockContainer struct {
	preflightSucceeds bool // model a successfully delivered merged setup script
	execResults       []*provider.ExecResult
	execErr           error
	execCallIdx       int
	execFn            func(cfg provider.ExecConfig) (*provider.ExecResult, error) // callback-based mock
	inspectResult     struct {
		running  bool
		exitCode int
	}
	inspectErr error
}

func (m *mockContainer) EnsureCrewRuntime(_ context.Context, _ provider.CrewConfig) (string, error) {
	return "container-123", nil
}
func (m *mockContainer) StopCrewRuntime(_ context.Context, _ string) error   { return nil }
func (m *mockContainer) RemoveCrewRuntime(_ context.Context, _ string) error { return nil }
func (m *mockContainer) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: id, ImageID: launchDescriptor().ImageID, Uptime: "first", State: "running"}, nil
}
func (m *mockContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if len(cfg.Cmd) > 1 && cfg.Cmd[0] == "codex" && cfg.Cmd[1] == "sandbox" {
		return &provider.ExecResult{ExecID: "probe", Reader: io.NopCloser(strings.NewReader(probeOutput))}, nil
	}
	if m.preflightSucceeds && len(cfg.Cmd) == 1 && cfg.Cmd[0] == "sh" && cfg.Stdin != nil {
		return &provider.ExecResult{ExecID: "preflight", Reader: io.NopCloser(strings.NewReader(preflightDoneMarker + "\n"))}, nil
	}
	// A real sidecar launch script ends with sidecarReadyLine once its sidecar
	// answers; startSidecar requires it next to exit 0.
	if len(cfg.Cmd) == 1 && cfg.Cmd[0] == "/bin/sh" && cfg.Stdin != nil {
		b, _ := io.ReadAll(cfg.Stdin)
		if strings.Contains(string(b), "crewship-sidecar --addr") {
			return &provider.ExecResult{ExecID: "sidecar-launch", Reader: io.NopCloser(strings.NewReader(sidecarReadyLine + "\n"))}, nil
		}
		cfg.Stdin = strings.NewReader(string(b))
	}
	// Callback-based mock takes priority
	if m.execFn != nil {
		return m.execFn(cfg)
	}
	if m.execErr != nil {
		return nil, m.execErr
	}
	// AGENT CLI CALL: when cmd[0..N] contains a known CLI binary
	// (claude/codex/...) the call is the actual agent exec. Always return
	// the LAST entry in execResults — that's where tests put the real
	// stream reader. This decouples tests from the exact number of setup
	// calls (mkdir, manifest, MCP, canonical memory writes, etc.) so
	// adding new setup steps doesn't shift the agent exec out of bounds.
	//
	// Detection has TWO paths because RunAgent wraps the real CLI in a
	// `sh -c "tmux new-session ... claude ..."` so the binary name only
	// appears as a substring of an `sh -c` argument, never as a standalone
	// argv[0]. Without the substring scan, exit-code / cancelled-context
	// tests would skip the agent reader and pass for the wrong reason.
	cliBinaries := []string{
		"claude", "codex", "gemini", "opencode", "cursor-agent", "droid",
	}
	cliBinarySet := map[string]bool{}
	for _, b := range cliBinaries {
		cliBinarySet[b] = true
	}
	if len(m.execResults) > 0 {
		// Path A: standalone binary in argv[0..5].
		for i := 0; i < len(cfg.Cmd) && i < 6; i++ {
			if cliBinarySet[cfg.Cmd[i]] {
				return m.execResults[len(m.execResults)-1], nil
			}
		}
		// Path B: shell-wrapped (sh -c "... <binary> ...") — scan the script
		// body for any CLI binary name. Match on word boundaries via simple
		// substring + delimiter check so "claude" doesn't accidentally hit
		// "claudemock" or similar.
		if len(cfg.Cmd) >= 3 && cfg.Cmd[0] == "sh" && cfg.Cmd[1] == "-c" {
			script := cfg.Cmd[2]
			for _, bin := range cliBinaries {
				if execBinaryInScript(script, bin) {
					return m.execResults[len(m.execResults)-1], nil
				}
			}
		}
	}
	// SETUP CALLS (sh -c "..." for file writes etc.) — return noop. Tests
	// that need to assert specific setup-call results should use execFn
	// callback mode instead of the positional execResults FIFO.
	idx := m.execCallIdx
	m.execCallIdx++
	if idx < len(m.execResults)-1 {
		return m.execResults[idx], nil
	}
	return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader(""))}, nil
}
func (m *mockContainer) ExecInspect(_ context.Context, _ string) (bool, int, error) {
	return m.inspectResult.running, m.inspectResult.exitCode, m.inspectErr
}
func (m *mockContainer) ContainerStats(_ context.Context, _ string) (*provider.ContainerMetrics, error) {
	return nil, nil
}
func (m *mockContainer) CrewContainerName(id string, slug string) string {
	return "crewship-team-" + slug + "-" + id
}
func (m *mockContainer) CopyToContainer(_ context.Context, _ string, _ string, _ io.Reader) error {
	return nil
}

func TestNew(t *testing.T) {
	o := New(nil, nil, slog.Default())
	if o == nil {
		t.Fatal("expected non-nil orchestrator")
	}
	if !o.accepting {
		t.Error("expected accepting=true on init")
	}
}

func TestStopAccepting(t *testing.T) {
	o := New(nil, nil, slog.Default())
	o.StopAccepting()
	if o.accepting {
		t.Error("expected accepting=false after StopAccepting")
	}
}

func TestRunAgentNotAccepting(t *testing.T) {
	o := New(nil, newMemState(), slog.Default())
	o.StopAccepting()

	err := o.RunAgent(context.Background(), AgentRunRequest{}, nil)
	if err == nil {
		t.Fatal("expected error when not accepting")
	}
	if !strings.Contains(err.Error(), "not accepting") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestRunAgentExecError(t *testing.T) {
	mc := &mockContainer{
		execErr: io.ErrClosedPipe,
	}
	o := New(mc, newMemState(), slog.Default())

	err := o.RunAgent(context.Background(), AgentRunRequest{
		AgentID:     "a1",
		AgentSlug:   "test-agent",
		ChatID:      "s1",
		RunID:       "run-s1",
		ContainerID: "c1",
		CLIAdapter:  "CLAUDE_CODE",
		UserMessage: "test",
		TimeoutSecs: 5,
	}, nil)

	if err == nil {
		t.Fatal("expected error from exec")
	}
	if !strings.Contains(err.Error(), "exec agent") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestRunAgentSuccess(t *testing.T) {
	// SetupSystemPrompt now writes 5 canonical memory files, plus various
	// other setup execs (mkdir, manifest, claude config, tmux check). Use
	// execFn callback to deterministically detect the agent exec by looking
	// for "--print" arg (Claude Code's signature flag), regardless of how
	// many setup execs come before.
	// orchestrator_run.go wraps the agent CLI in tmux: the actual
	// `claude --print ...` ends up inside /tmp/agent-<slug>.sh and the
	// outer cfg.Cmd is `[sh -c "tmux new-session ... 'sh /tmp/...sh' ..."]`.
	// Detect the agent exec by its tmux session-name signature.
	mc := &mockContainer{
		execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
			joined := strings.Join(cfg.Cmd, " ")
			if strings.Contains(joined, "tmux new-session") && strings.Contains(joined, "agent-test-agent") {
				return &provider.ExecResult{ExecID: "exec-1", Reader: io.NopCloser(strings.NewReader("hello output\n"))}, nil
			}
			return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader(""))}, nil
		},
		inspectResult: struct {
			running  bool
			exitCode int
		}{false, 0},
	}

	state := newMemState()
	o := New(mc, state, slog.Default())

	var events []AgentEvent
	handler := func(e AgentEvent) { events = append(events, e) }

	err := o.RunAgent(context.Background(), AgentRunRequest{
		AgentID:     "a1",
		WorkspaceID: "run-workspace",
		AgentSlug:   "test-agent",
		ChatID:      "s1",
		RunID:       "run-s1",
		ContainerID: "c1",
		CLIAdapter:  "CLAUDE_CODE",
		UserMessage: "test",
		TimeoutSecs: 30,
	}, handler)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(events) == 0 {
		t.Error("expected at least one event")
	}

	// Check state was persisted
	data, _ := state.Get(context.Background(), "agent_runs", "run-s1")
	if data == nil {
		t.Fatal("expected run state to be persisted")
	}
	var run RunState
	json.Unmarshal(data, &run)
	if run.WorkspaceID != "run-workspace" {
		t.Fatalf("lost original run workspace: %q", run.WorkspaceID)
	}
	if run.Status != "completed" {
		t.Errorf("expected completed status, got %q", run.Status)
	}
}

func TestRunAgentExitCodeError(t *testing.T) {
	r, w := io.Pipe()
	go func() {
		w.Write([]byte("error output\n"))
		w.Close()
	}()

	mc := &mockContainer{
		execResults: []*provider.ExecResult{
			{ExecID: "tmux-check", Reader: io.NopCloser(strings.NewReader(""))},
			{ExecID: "mkdir-1", Reader: io.NopCloser(strings.NewReader(""))},
			{ExecID: "manifest-1", Reader: io.NopCloser(strings.NewReader(""))},
			{ExecID: "exec-1", Reader: r},
		},
		inspectResult: struct {
			running  bool
			exitCode int
		}{false, 1},
	}

	state := newMemState()
	o := New(mc, state, slog.Default())

	err := o.RunAgent(context.Background(), AgentRunRequest{
		AgentID:     "a1",
		AgentSlug:   "test-agent",
		ChatID:      "s1",
		RunID:       "run-s1",
		ContainerID: "c1",
		TimeoutSecs: 5,
	}, nil)

	// Non-zero exit produces TWO observable effects: (a) RunAgent returns
	// a non-nil error so chatbridge can surface "agent exited with code N"
	// into the chat instead of an empty assistant bubble, and (b) the run
	// row is updated to status=error so the dashboard / journal records
	// the failure. Both must hold — testing only one would let regressions
	// silently re-introduce the empty-bubble bug class.
	if err == nil {
		t.Fatal("expected non-nil error for non-zero agent exit, got nil")
	}
	if !strings.Contains(err.Error(), "agent exited with code") {
		t.Errorf("error should reference the exit-code surface message, got: %v", err)
	}

	data, _ := state.Get(context.Background(), "agent_runs", "run-s1")
	var run RunState
	json.Unmarshal(data, &run)
	if run.Status != "error" {
		t.Errorf("expected error status for non-zero exit, got %q", run.Status)
	}
}

// TestRunAgentInvalidSlug is table-driven: every case is a slug that MUST
// still be refused after validSlugRe grew to admit a leading underscore
// (#see orchestrator.go). Each comment names the concrete attack or malformed
// input the case stands in for.
func TestRunAgentInvalidSlug(t *testing.T) {
	cases := []struct {
		name string
		slug string
	}{
		{"empty", ""},
		{"parent-dir traversal", "../escape"},
		{"nested path separator", "a/b"},
		{"bare parent-dir", ".."},
		{"embedded space (breaks unquoted shell tokens)", "bad slug"},
		{"semicolon command chaining", "agent;rm -rf /"},
		{"command substitution $()", "agent$(whoami)"},
		{"command substitution backticks", "agent`id`"},
		{"pipe", "agent|cat /etc/passwd"},
		{"double ampersand chaining", "agent&&ls"},
		{"leading hyphen (could be parsed as a CLI flag)", "-x"},
		{"leading dot (hidden-file/traversal-adjacent)", ".hidden"},
	}

	mc := &mockContainer{}
	o := New(mc, newMemState(), slog.Default())

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := o.RunAgent(context.Background(), AgentRunRequest{
				AgentID:     "a1",
				AgentSlug:   c.slug,
				ChatID:      "s1",
				ContainerID: "c1",
				TimeoutSecs: 5,
			}, nil)
			if err == nil {
				t.Fatalf("expected error for invalid slug %q", c.slug)
			}
			if !strings.Contains(err.Error(), "invalid agent slug") {
				t.Errorf("expected 'invalid agent slug' error for %q, got: %v", c.slug, err)
			}
		})
	}
}

// TestValidSlugRe_AcceptsRealSlugsRejectsDangerousOnes exercises validSlugRe
// directly (no container, no RunAgent plumbing) so the charset decision is
// pinned independent of anything else RunAgent does. It is the fast
// complement to TestRunAgentInvalidSlug and TestRunAgent_SetupGuideSlugReachesRunAgent.
func TestValidSlugRe_AcceptsRealSlugsRejectsDangerousOnes(t *testing.T) {
	accept := []struct {
		name string
		slug string
	}{
		// The onboarding setup crew/agent slugs (internal/api/onboarding_setup_crew.go
		// setupCrewSlug / setupAgentSlug) — a leading underscore is how they stay
		// collision-proof against anything a user can type (see orchestrator.go's
		// validSlugRe comment). This is the exact slug the reported bug rejected.
		{"setup agent slug", "_crewship-setup-guide"},
		{"setup crew slug", "_crewship-setup"},
		{"ordinary hyphenated slug", "test-agent"},
		{"single character", "a"},
		{"mixed alnum, underscore, hyphen", "a_b-c9"},
	}
	for _, c := range accept {
		t.Run("accept/"+c.name, func(t *testing.T) {
			if !validSlugRe.MatchString(c.slug) {
				t.Errorf("expected validSlugRe to accept %q", c.slug)
			}
		})
	}

	reject := []struct {
		name string
		slug string
	}{
		{"empty", ""},
		{"parent-dir traversal", "../escape"},
		{"nested path separator", "a/b"},
		{"bare parent-dir", ".."},
		{"embedded space", "bad slug"},
		{"semicolon command chaining", "agent;rm -rf /"},
		{"command substitution $()", "agent$(whoami)"},
		{"command substitution backticks", "agent`id`"},
		{"pipe", "agent|cat /etc/passwd"},
		{"leading hyphen", "-x"},
	}
	for _, c := range reject {
		t.Run("reject/"+c.name, func(t *testing.T) {
			if validSlugRe.MatchString(c.slug) {
				t.Errorf("expected validSlugRe to reject %q", c.slug)
			}
		})
	}
}

// TestRunAgent_SetupGuideSlugReachesRunAgent is the regression test for the
// reported bug: every chat send to the onboarding setup agent failed with
// `run agent: invalid agent slug: "_crewship-setup-guide"` because
// validSlugRe's first-character class did not admit '_', even though the
// slug is otherwise perfectly safe (no path separators, no shell
// metacharacters). This drives RunAgent with that exact slug end-to-end
// through the mock container and asserts the run actually executes the
// agent CLI (tmux session "agent-_crewship-setup-guide") instead of being
// turned away by assembleSystemPrompt before any container work happens.
func TestRunAgent_SetupGuideSlugReachesRunAgent(t *testing.T) {
	const setupAgentSlug = "_crewship-setup-guide" // must match internal/api/onboarding_setup_crew.go setupAgentSlug
	const setupRunID = "run-setup-1"

	reachedAgentExec := false
	mc := &mockContainer{
		execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
			joined := strings.Join(cfg.Cmd, " ")
			if strings.Contains(joined, "tmux new-session") && strings.Contains(joined, TmuxSessionName(setupAgentSlug, setupRunID)) {
				reachedAgentExec = true
				return &provider.ExecResult{ExecID: "exec-1", Reader: io.NopCloser(strings.NewReader("hello from setup guide\n"))}, nil
			}
			return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader(""))}, nil
		},
		inspectResult: struct {
			running  bool
			exitCode int
		}{false, 0},
	}

	state := newMemState()
	o := New(mc, state, slog.Default())

	err := o.RunAgent(context.Background(), AgentRunRequest{
		AgentID:     "setup-agent-id",
		AgentSlug:   setupAgentSlug,
		RunID:       setupRunID,
		ChatID:      "s1",
		ContainerID: "c1",
		CLIAdapter:  "CLAUDE_CODE",
		UserMessage: "hello",
		TimeoutSecs: 30,
	}, nil)

	if err != nil {
		t.Fatalf("RunAgent should not reject the setup agent's own slug, got: %v", err)
	}
	if !reachedAgentExec {
		t.Fatal("expected RunAgent to reach the agent CLI exec (tmux session for the setup slug), but it never did")
	}

	// E0: the run-state row is keyed by RUN id now, not chat id.
	data, _ := state.Get(context.Background(), "agent_runs", setupRunID)
	var run RunState
	json.Unmarshal(data, &run)
	if run.Status != "completed" {
		t.Errorf("expected completed status, got %q", run.Status)
	}
}

func TestSelectCredentialEmpty(t *testing.T) {
	o := New(nil, nil, slog.Default())
	c := o.selectCredential(nil)
	if c != nil {
		t.Error("expected nil for empty creds")
	}
}

func TestSelectCredentialSingle(t *testing.T) {
	o := New(nil, nil, slog.Default())
	creds := []Credential{{ID: "c1", EnvVarName: "KEY", PlainValue: "val"}}
	c := o.selectCredential(creds)
	if c == nil || c.ID != "c1" {
		t.Error("expected cred c1")
	}
}

func TestSelectCredentialSkipsCooldown(t *testing.T) {
	o := New(nil, nil, slog.Default())
	o.cooldown.MarkCooldown("c1", 1*60*1e9) // 1 min
	creds := []Credential{
		{ID: "c1", EnvVarName: "KEY", PlainValue: "v1", Priority: 0},
		{ID: "c2", EnvVarName: "KEY", PlainValue: "v2", Priority: 1},
	}
	c := o.selectCredential(creds)
	if c == nil || c.ID != "c2" {
		t.Errorf("expected c2 (c1 in cooldown), got %v", c)
	}
}

func TestRunAgentScrubsCredentials(t *testing.T) {
	const diagnostic = "WARNING human approval private-diagnostic"
	const output = diagnostic + "\n" + `{"type":"item.completed","item":{"id":"msg-1","type":"agent_message","text":"Found key: sk-ant-api03-secretkey1234567890"}}
{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}
`
	// Detect agent CLI exec by tmux-session signature; see TestRunAgentSuccess
	// for the rationale (canonical-memory writes shifted indexing).
	mc := &mockContainer{
		preflightSucceeds: true,
		execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
			joined := strings.Join(cfg.Cmd, " ")
			if strings.Contains(joined, "tmux new-session") && strings.Contains(joined, "agent-test-agent") {
				return &provider.ExecResult{
					ExecID: "exec-1",
					Reader: io.NopCloser(strings.NewReader(output)),
				}, nil
			}
			return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader(""))}, nil
		},
		inspectResult: struct {
			running  bool
			exitCode int
		}{false, 0},
	}

	state := newMemState()
	o := New(mc, state, slog.Default())

	var events []AgentEvent
	handler := func(e AgentEvent) { events = append(events, e) }

	err := o.RunAgent(context.Background(), AgentRunRequest{
		WorkspaceID: "ws", CrewID: "crew",
		AgentID:     "a1",
		AgentSlug:   "test-agent",
		ChatID:      "s1",
		RunID:       "run-s1",
		ContainerID: "c1",
		CLIAdapter:  "CODEX_CLI",
		UserMessage: "test",
		TimeoutSecs: 30,
	}, handler)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("expected at least one event")
	}

	var reply strings.Builder
	for _, e := range events {
		if strings.Contains(e.Content, "sk-ant-") {
			t.Errorf("credential leaked in %s event", e.Type)
		}
		if strings.Contains(e.Content, "private-diagnostic") {
			t.Errorf("raw Codex diagnostic leaked in %s event", e.Type)
		}
		if e.Type == "text" {
			reply.WriteString(e.Content)
		}
	}
	if strings.TrimSpace(reply.String()) != "Found key: [REDACTED:anthropic_key]" {
		t.Error("expected only the redacted Codex agent message in chat")
	}
}

func TestRunAgentWithSidecar(t *testing.T) {
	r, w := io.Pipe()
	go func() {
		w.Write([]byte("agent output via sidecar\n"))
		w.Close()
	}()

	mc := &mockContainer{
		preflightSucceeds: true,
		execFn: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
			joined := strings.Join(cfg.Cmd, " ")
			if strings.Contains(joined, "tmux new-session") && strings.Contains(joined, "agent-test-agent") {
				return &provider.ExecResult{ExecID: "exec-1", Reader: r}, nil
			}
			return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader(""))}, nil
		},
		inspectResult: struct {
			running  bool
			exitCode int
		}{false, 0},
	}

	state := newMemState()
	o := New(mc, state, slog.Default())
	o.SetSidecarEnabled(true)

	var events []AgentEvent
	handler := func(e AgentEvent) { events = append(events, e) }

	err := o.RunAgent(context.Background(), AgentRunRequest{
		WorkspaceID: "ws", CrewID: "crew",
		AgentID:     "a1",
		AgentSlug:   "test-agent",
		ChatID:      "s1",
		RunID:       "run-s1",
		ContainerID: "c1",
		CLIAdapter:  "CODEX_CLI",
		UserMessage: "test",
		TimeoutSecs: 30,
		Credentials: []Credential{
			{ID: "c1", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: "sk-ant-real-secret", Priority: 1},
		},
	}, handler)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("expected at least one event")
	}

	// Verify the exec was called with proxy env vars (not real credentials)
	// The mock doesn't capture env vars directly, but we verify the flow works
	// and that BuildEnvVarsSidecar is used (tested separately in failover_test.go)
}

func TestRunAgentCancelledContext(t *testing.T) {
	// When the context is cancelled (user pressed stop), RunAgent should:
	// 1. Return an error containing "run cancelled"
	// 2. Update run state to "cancelled"
	//
	// Cancellation is triggered synchronously inside the agent-CLI exec
	// callback. By the time Exec returns, ctx.Err() is already non-nil,
	// so the ctx.Err() check at the end of RunAgent reliably fires on
	// any scheduler. The earlier raced version (cancel() in a separate
	// goroutine) passed on a fast Mac but lost the race on ubuntu-latest
	// three runs in a row.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The caller cancels only after the actual agent exec is created.
	// A stop is then positively acknowledged for that exact exec/session;
	// empty runtime output or an exit0 cannot stand in for cancellation.
	mc := newConfirmedCancellationFixture(cancel)

	state := newMemState()
	o := New(mc, state, slog.Default())

	err := o.RunAgent(ctx, AgentRunRequest{
		AgentID:     "a1",
		AgentSlug:   "test-agent",
		ChatID:      "s1",
		RunID:       "run-s1",
		ContainerID: "c1",
		CLIAdapter:  "CLAUDE_CODE",
		UserMessage: "test",
		TimeoutSecs: 30,
	}, nil)

	if !mc.stopObserved.Load() {
		t.Fatal("cancellation was not confirmed at the original host execution")
	}

	if err == nil {
		t.Fatal("expected error from cancelled context")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("expected 'cancelled' in error, got: %v", err)
	}

	// Verify run state is "cancelled"
	data, _ := state.Get(context.Background(), "agent_runs", "run-s1")
	if data != nil {
		var run RunState
		json.Unmarshal(data, &run)
		if run.Status != "cancelled" {
			t.Errorf("expected cancelled status, got %q", run.Status)
		}
	}
}

// TestInjectMCPCredentialEnvVarsRespectsLiteralValues verifies that an
// MCP server config carrying a *literal* env value (not a ${VAR}
// reference) is treated as the caller's authoritative choice. A
// matching credential by name must NOT silently shadow the literal —
// the previous behavior added the env key to the "needed refs" set,
// which made any same-named credential overwrite the literal at exec
// time.
func TestInjectMCPCredentialEnvVarsRespectsLiteralValues(t *testing.T) {
	req := AgentRunRequest{
		MCPServers: []MCPServerConfig{{
			ID:        "github",
			Transport: "stdio",
			Env: map[string]string{
				"GH_TOKEN": "literal-from-yaml",
				"GH_HOST":  "${GH_HOST}", // genuine reference — should resolve
			},
		}},
		Credentials: []Credential{
			// Classified (#2092/#2246): the MCP env-ref path now consults
			// credpolicy, so a fixture with no Type is the fail-safe
			// unclassified fallback and is withheld — unrelated to what this
			// test actually verifies (literal-value precedence).
			{ID: "c1", Type: "GENERIC_SECRET", EnvVarName: "GH_TOKEN", PlainValue: "credential-secret", Priority: 0},
			{ID: "c2", Type: "GENERIC_SECRET", EnvVarName: "GH_HOST", PlainValue: "github.example.com", Priority: 0},
		},
	}

	got := injectMCPCredentialEnvVars(req, nil, false, nil)

	var sawLiteralOverride bool
	var sawHostInjected bool
	for _, e := range got {
		if e == "GH_TOKEN=credential-secret" {
			sawLiteralOverride = true
		}
		if e == "GH_HOST=github.example.com" {
			sawHostInjected = true
		}
	}
	if sawLiteralOverride {
		t.Errorf("credential silently overrode literal Env value: env=%v", got)
	}
	if !sawHostInjected {
		t.Errorf("explicit ${GH_HOST} reference should still resolve from credentials: env=%v", got)
	}
}

// TestInjectMCP_HTTPHeaderBearerToken pins the production-blocking gap from
// the third validation wave: HTTP MCP servers like Linear use Authorization:
// Bearer ${TOKEN} headers, which the pre-fix collectMCPEnvRefs did not scan
// — the bearer token was never injected and every HTTP MCP server hit
// upstream with literal "${TOKEN}" as the credential, returning 401.
func TestInjectMCP_HTTPHeaderBearerToken(t *testing.T) {
	crewJSON := `{"mcpServers":{"linear":{"type":"http","url":"https://mcp.linear.app/sse","headers":{"Authorization":"Bearer ${LINEAR_TOKEN}"}}}}`
	req := AgentRunRequest{
		CrewMCPConfigJSON: crewJSON,
		Credentials: []Credential{
			// Classified (#2092/#2246): see TestInjectMCPCredentialEnvVarsRespectsLiteralValues.
			{ID: "c1", Type: "GENERIC_SECRET", EnvVarName: "LINEAR_TOKEN", PlainValue: "lin_real_secret"},
		},
	}
	got := injectMCPCredentialEnvVars(req, nil, false, nil)

	found := false
	for _, e := range got {
		if e == "LINEAR_TOKEN=lin_real_secret" {
			found = true
		}
	}
	if !found {
		t.Fatalf("LINEAR_TOKEN must be injected — Authorization header reference was missed by the pre-fix prefix-only scanner. env=%v", got)
	}
}

// TestInjectMCP_CursorEnvSyntax — Cursor uses ${env:VAR} (not ${VAR}). The
// scanner must accept that form so credentials referenced in Cursor MCP
// configs get injected.
func TestInjectMCP_CursorEnvSyntax(t *testing.T) {
	cfg := `{"mcpServers":{"linear":{"type":"http","url":"https://mcp.linear.app/sse","headers":{"Authorization":"Bearer ${env:LINEAR_TOKEN}"}}}}`
	refs := collectMCPEnvRefs(cfg)
	if !refs["LINEAR_TOKEN"] {
		t.Errorf("Cursor ${env:VAR} syntax not picked up — refs=%v", refs)
	}
}

// TestInjectMCP_BareDollarVar — bare $VAR form (no curlies) must also be
// scanned, otherwise terse env values break.
func TestInjectMCP_BareDollarVar(t *testing.T) {
	cfg := `{"mcpServers":{"x":{"command":"npx","env":{"FOO":"$BAR"}}}}`
	refs := collectMCPEnvRefs(cfg)
	if !refs["BAR"] {
		t.Errorf("bare $VAR not picked up — refs=%v", refs)
	}
}

// TestInjectMCP_MultipleRefsInOneValue — value like "Bearer ${A} for ${B}"
// must extract BOTH names.
func TestInjectMCP_MultipleRefsInOneValue(t *testing.T) {
	cfg := `{"mcpServers":{"x":{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ${A} for ${B}"}}}}`
	refs := collectMCPEnvRefs(cfg)
	if !refs["A"] || !refs["B"] {
		t.Errorf("multiple env refs in one value not picked up — refs=%v", refs)
	}
}

// TestInjectMCP_URLEnvRef — ${VAR} embedded in the url field (rare but seen).
func TestInjectMCP_URLEnvRef(t *testing.T) {
	cfg := `{"mcpServers":{"x":{"type":"http","url":"https://${TENANT}.example.com/mcp"}}}`
	refs := collectMCPEnvRefs(cfg)
	if !refs["TENANT"] {
		t.Errorf("env ref in url field not scanned — refs=%v", refs)
	}
}

// TestExtractEnvRefs_NoFalsePositives — literal strings without env refs must
// return nothing. Silent injection of literal strings would be a security
// problem (we'd add credentials to env when none were requested).
func TestExtractEnvRefs_NoFalsePositives(t *testing.T) {
	cases := []string{
		"literal-token-value",
		"sk-ant-api03-12345",
		"$",                   // dangling dollar with nothing after
		"text $1 placeholder", // shell positional, NOT an env var
	}
	for _, c := range cases {
		if refs := extractEnvRefs(c); len(refs) != 0 {
			t.Errorf("false positive on %q: %v", c, refs)
		}
	}
}

func (m *memState) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := m.Get(ctx, bucket, key)
	if err != nil {
		return err
	}
	raw, err = fn(raw)
	if err != nil {
		return err
	}
	return m.Set(ctx, bucket, key, raw)
}
