package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/ws"
)

// ---------- capturing resolver ----------

type runUpdateRec struct {
	runID    string
	status   string
	exitCode *int
	errorMsg *string
	metadata map[string]interface{}
}

// capResolver records every lifecycle call the bridge makes so tests can
// assert on run-state transitions, titles, and message-count deltas.
// Individual error knobs let a single test drive the "non-fatal failure"
// branches without a separate mock per call.
type capResolver struct {
	mu sync.Mutex

	info *ChatInfo

	titles       []string
	titleErr     error
	createRunErr error
	updateRunErr error
	incErr       error

	// onUpdateRun runs (unlocked) after each UpdateRun is recorded —
	// lets a test trigger side effects (e.g. context cancellation) at an
	// exact point in the bridge's post-run sequence.
	onUpdateRun func(status string)

	runCreates        []string // runIDs
	triggerMessageIDs []string
	runUpdates        []runUpdateRec
	increments        []int
	costCalls         []RunCostUsage
	// costCtxErrs[i] is the ctx.Err() seen by the i-th RecordCost call — the
	// difference between a ledger row and a warning line, see RecordCost below.
	costCtxErrs []error
}

func (c *capResolver) CreateChat(context.Context, CreateChatRequest) error { return nil }

func (c *capResolver) ResolveChat(context.Context, string) (*ChatInfo, error) {
	return c.info, nil
}

func (c *capResolver) ResolveAgent(context.Context, string, string) (*ChatInfo, error) {
	return c.info, nil
}

func (c *capResolver) CreateRun(ctx context.Context, runID, _, _, _, _ string, _ map[string]interface{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.runCreates = append(c.runCreates, runID)
	c.triggerMessageIDs = append(c.triggerMessageIDs, runauthority.TriggerMessageFromContext(ctx))
	return c.createRunErr
}

func (c *capResolver) UpdateRunOutcome(ctx context.Context, runID, status string, exitCode *int, message *string, metadata map[string]interface{}, _ string) (string, error) {
	return status, c.UpdateRun(ctx, runID, status, exitCode, message, metadata)
}

func (c *capResolver) UpdateRun(_ context.Context, runID, status string, exitCode *int, errorMsg *string, metadata map[string]interface{}) error {
	c.mu.Lock()
	c.runUpdates = append(c.runUpdates, runUpdateRec{
		runID: runID, status: status, exitCode: exitCode, errorMsg: errorMsg, metadata: metadata,
	})
	hook := c.onUpdateRun
	err := c.updateRunErr
	c.mu.Unlock()
	if hook != nil {
		hook(status)
	}
	return err
}

func (c *capResolver) IncrementMessageCount(_ context.Context, _ string, delta int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.increments = append(c.increments, delta)
	return c.incErr
}

func (c *capResolver) UpdateChatTitle(_ context.Context, _, title string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.titles = append(c.titles, title)
	return c.titleErr
}

// RecordCost mirrors the transport the real resolver uses: IPCResolver.RecordCost
// builds its POST with http.NewRequestWithContext, so a context that is already
// cancelled fails the request before it ever leaves the process. Reproducing that
// here is what lets a test tell "the ledger was written" apart from "the ledger
// write was attempted and lost".
func (c *capResolver) RecordCost(ctx context.Context, usage RunCostUsage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.costCalls = append(c.costCalls, usage)
	err := ctx.Err()
	c.costCtxErrs = append(c.costCtxErrs, err)
	if err != nil {
		return fmt.Errorf("record cost: %w", err)
	}
	return nil
}

// ---------- scripted container provider ----------

// scriptedContainer drives the full HandleChatMessage flow. Setup execs get
// empty no-op readers; the agent CLI exec (non-stdin invocations in these fixtures) gets
// agentOutput (claude stream-json) or agentExecErr. exitCode feeds
// ExecInspect for BOTH the tmux probe and the final agent exec, so exitCode=0
// means "tmux available + agent exited 0".
type scriptedContainer struct {
	mu             sync.Mutex
	ensureCfgs     []provider.CrewConfig
	codexPreflight bool
	agentOutput    string
	agentExecErr   error
	exitCode       int
	stopObserved   bool
}

func (s *scriptedContainer) EnsureCrewRuntime(_ context.Context, cc provider.CrewConfig) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureCfgs = append(s.ensureCfgs, cc)
	return "container-abcdef123456", nil
}
func (s *scriptedContainer) StopCrewRuntime(context.Context, string) error   { return nil }
func (s *scriptedContainer) RemoveCrewRuntime(context.Context, string) error { return nil }
func (s *scriptedContainer) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: "container-abcdef123456", State: "running"}, nil
}
func (s *scriptedContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	// Both the tmux snapshot writer and CLI carry the fresh run Env.
	// The writer supplies its bootstrap on stdin; only the subsequent CLI
	// invocation represents the agent process whose lifecycle we simulate.
	if s.codexPreflight && cfg.Stdin != nil {
		data, err := io.ReadAll(cfg.Stdin)
		if err != nil {
			return nil, err
		}
		if strings.Contains(string(data), "crewship-preflight-done") {
			return &provider.ExecResult{ExecID: "setup", Reader: io.NopCloser(strings.NewReader("crewship-preflight-done\n"))}, nil
		}
	}
	if execHasHome(cfg.Env) && cfg.Stdin == nil {
		if s.agentExecErr != nil {
			return nil, s.agentExecErr
		}
		return &provider.ExecResult{
			ExecID: "agent-exec",
			Reader: io.NopCloser(strings.NewReader(s.agentOutput)),
		}, nil
	}
	if strings.Contains(strings.Join(cfg.Cmd, " "), "tmux kill-session") {
		s.mu.Lock()
		s.stopObserved = true
		s.mu.Unlock()
		return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader("ABSENT"))}, nil
	}
	return &provider.ExecResult{ExecID: "noop", Reader: io.NopCloser(strings.NewReader(""))}, nil
}
func (s *scriptedContainer) ExecInspect(_ context.Context, id string) (bool, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "setup" {
		return false, 0, nil
	}
	if id == "agent-exec" && s.stopObserved {
		return false, 143, nil
	}
	return false, s.exitCode, nil
}
func (s *scriptedContainer) ContainerStats(context.Context, string) (*provider.ContainerMetrics, error) {
	return nil, errors.New("stats stub")
}
func (s *scriptedContainer) CrewContainerName(_ string, slug string) string {
	return "crewship-team-" + slug
}
func (s *scriptedContainer) CopyToContainer(context.Context, string, string, io.Reader) error {
	return nil
}

func (s *scriptedContainer) lastEnsureCfg(t *testing.T) provider.CrewConfig {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ensureCfgs) == 0 {
		t.Fatal("EnsureCrewRuntime was never called")
	}
	return s.ensureCfgs[len(s.ensureCfgs)-1]
}

// sidecarScriptedContainer adds the optional SidecarProvider capability.
type sidecarScriptedContainer struct {
	scriptedContainer
	svcMu       sync.Mutex
	svcCfgs     []provider.CrewConfig
	servicesErr error
}

func (s *sidecarScriptedContainer) EnsureCrewServices(_ context.Context, cc provider.CrewConfig) (map[string]string, error) {
	s.svcMu.Lock()
	defer s.svcMu.Unlock()
	s.svcCfgs = append(s.svcCfgs, cc)
	if s.servicesErr != nil {
		return nil, s.servicesErr
	}
	ids := map[string]string{}
	for _, svc := range cc.Services {
		ids[svc.Name] = "svc-" + svc.Name
	}
	return ids, nil
}

func (s *sidecarScriptedContainer) StopCrewServices(context.Context, string, string) error {
	return nil
}
func (s *sidecarScriptedContainer) RemoveCrewServices(context.Context, string, string) error {
	return nil
}

// Compile-time guarantee that the test double actually advertises the
// sidecar capability the bridge type-asserts for.
var _ provider.SidecarProvider = (*sidecarScriptedContainer)(nil)

func baseInfo() *ChatInfo {
	return &ChatInfo{
		AgentID:     "agent-1",
		AgentSlug:   "valid-slug",
		CrewID:      "crew-1",
		CrewSlug:    "ops",
		WorkspaceID: "ws-1",
		CLIAdapter:  "CLAUDE_CODE",
		ToolProfile: "CODING",
		TimeoutSecs: 30,
	}
}

// claudeSuccessOutput builds a stream-json transcript with streamed text,
// nTools tool calls, one oversized tool result, and a final result envelope
// carrying cost/usage metadata.
func claudeSuccessOutput(nTools int) string {
	var b strings.Builder
	b.WriteString(`{"type":"system","subtype":"init","model":"claude-test"}` + "\n")
	b.WriteString(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello"}}}` + "\n")
	b.WriteString(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":" world"}}}` + "\n")
	for i := 0; i < nTools; i++ {
		// Distinct input per call: identical (name+args) tool calls repeated past
		// the orchestrator loop-guard threshold correctly abort the run as a
		// stuck loop, so a realistic multi-tool transcript varies them.
		fmt.Fprintf(&b, `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","id":"t%d","input":{"command":"echo %d"}}]}}`+"\n", i, i)
	}
	// 250-char tool result to exercise the 200-char truncation.
	long := strings.Repeat("A", 250)
	fmt.Fprintf(&b, `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t0","text":"%s"}]}}`+"\n", long)
	b.WriteString(`{"type":"result","subtype":"success","total_cost_usd":0.0042,"num_turns":2,"is_error":false,"usage":{"input_tokens":10,"output_tokens":5},"modelUsage":{"claude-test":{"input_tokens":10}}}` + "\n")
	return b.String()
}

// claudeProvenanceOutput is a minimal successful transcript whose session-init
// line carries the full provenance envelope, including an apiKeySource the
// sanitiser does not recognise and one skipped MCP server.
const claudeProvenanceOutput = `{"type":"system","subtype":"init","model":"claude-test","session_id":"sess-abc","claude_code_version":"2.1.219","apiKeySource":"/home/agent/.creds","permissionMode":"bypassPermissions","capabilities":["interrupt_receipt_v1"],"mcp_server_errors":[{"name":"crewship-memory","error":"bad config"}]}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}}
{"type":"result","subtype":"success","total_cost_usd":0.01,"num_turns":1,"is_error":false,"usage":{"input_tokens":1,"output_tokens":1}}
`

// The run record is where an operator asks "which CLI answered, on which
// credential, and did it lose an MCP server" — #1934. Session-scoped inventory
// (capabilities/skills/tools) is deliberately not on the run row.
func TestHandleChatMessagePersistsSessionProvenance(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeProvenanceOutput, exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	if err := b.HandleChatMessage(context.Background(), "user-1", "sess-prov", "hello", func(ws.ChatEvent) {}); err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if len(resolver.runUpdates) != 1 {
		t.Fatalf("UpdateRun calls = %d, want 1: %+v", len(resolver.runUpdates), resolver.runUpdates)
	}
	meta := resolver.runUpdates[0].metadata
	for k, want := range map[string]any{
		"cli_version":     "2.1.219",
		"permission_mode": "bypassPermissions",
		"session_id":      "sess-abc",
		// The upstream value looked like a path — it must be reported as
		// changed, never stored verbatim.
		"api_key_source": "other",
	} {
		if meta[k] != want {
			t.Errorf("completed metadata[%q] = %v, want %v", k, meta[k], want)
		}
	}
	if meta["mcp_server_errors"] == nil {
		t.Errorf("completed metadata missing mcp_server_errors: %+v", meta)
	}
	for _, k := range []string{"capabilities", "skills", "tools", "mcp_servers"} {
		if _, ok := meta[k]; ok {
			t.Errorf("session-scoped key %q must not be copied onto the run record", k)
		}
	}
	// The pre-existing usage keys must survive the new merge.
	if meta["total_cost_usd"] == nil || meta["duration_ms"] == nil || meta["model"] != "claude-test" {
		t.Errorf("existing completed metadata clobbered: %+v", meta)
	}
}

// ---------- success path: text, tools, result metadata, done ----------

func TestHandleChatMessageSuccessFullFlow(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(12), exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	var events []ws.ChatEvent
	streamFn := func(e ws.ChatEvent) { events = append(events, e) }

	err := b.HandleChatMessage(context.Background(), "user-1", "sess-ok", "hello", streamFn)
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}

	// Done event must be the terminal event.
	if len(events) == 0 || events[len(events)-1].Type != "done" {
		t.Fatalf("last event = %+v, want done", events[len(events)-1:])
	}
	var sawText bool
	for _, e := range events {
		if e.Type == "text" {
			sawText = true
		}
		if e.Type == "error" {
			t.Errorf("success path must not stream error events, got %+v", e)
		}
	}
	if !sawText {
		t.Error("expected streamed text events")
	}

	// Run lifecycle: one CreateRun, one COMPLETED update with exit code 0
	// and the result metadata forwarded.
	if len(resolver.runCreates) != 1 {
		t.Fatalf("CreateRun calls = %d, want 1", len(resolver.runCreates))
	}
	messages, readErr := b.convStore.Read(context.Background(), "sess-ok", 0, 0)
	if readErr != nil || len(messages) != 2 {
		t.Fatalf("history: %+v %v", messages, readErr)
	}
	if messages[1].RunID != resolver.runCreates[0] || resolver.triggerMessageIDs[0] != messages[0].ID {
		t.Fatalf("run/trigger history mismatch: %+v triggers=%v", messages, resolver.triggerMessageIDs)
	}
	for _, event := range events {
		if event.Type == "text" || event.Type == "done" {
			metadata, ok := event.Metadata.(map[string]any)
			if !ok || metadata["run_id"] != resolver.runCreates[0] || metadata["trigger_message_id"] != messages[0].ID {
				t.Fatalf("stream identity missing: %+v", event)
			}
		}
	}
	if len(resolver.runUpdates) != 1 {
		t.Fatalf("UpdateRun calls = %d, want 1: %+v", len(resolver.runUpdates), resolver.runUpdates)
	}
	upd := resolver.runUpdates[0]
	if upd.status != "COMPLETED" {
		t.Errorf("run status = %q, want COMPLETED", upd.status)
	}
	if upd.runID != resolver.runCreates[0] {
		t.Errorf("UpdateRun runID %q != CreateRun runID %q", upd.runID, resolver.runCreates[0])
	}
	if upd.exitCode == nil || *upd.exitCode != 0 {
		t.Errorf("exitCode = %v, want 0", upd.exitCode)
	}
	if upd.metadata["total_cost_usd"] == nil {
		t.Errorf("completed metadata missing total_cost_usd: %v", upd.metadata)
	}
	if upd.metadata["num_turns"] == nil {
		t.Errorf("completed metadata missing num_turns: %v", upd.metadata)
	}
	if upd.metadata["usage"] == nil {
		t.Errorf("completed metadata missing usage: %v", upd.metadata)
	}
	if upd.metadata["model_usage"] == nil {
		t.Errorf("completed metadata missing model_usage: %v", upd.metadata)
	}
	if upd.metadata["duration_ms"] == nil {
		t.Errorf("completed metadata missing duration_ms: %v", upd.metadata)
	}

	// #1205: the CLI-reported token usage must also be forwarded to the
	// paymaster ledger via RecordCost, not just stashed in run metadata —
	// that forwarding is the entire fix for `crewship cost` under-reporting
	// real agent spend.
	if len(resolver.costCalls) != 1 {
		t.Fatalf("RecordCost calls = %d, want 1: %+v", len(resolver.costCalls), resolver.costCalls)
	}
	cost := resolver.costCalls[0]
	if cost.WorkspaceID != "ws-1" || cost.CrewID != "crew-1" || cost.AgentID != "agent-1" {
		t.Errorf("RecordCost scope = %+v, want ws-1/crew-1/agent-1", cost)
	}
	if cost.Provider != "anthropic" {
		t.Errorf("RecordCost provider = %q, want anthropic", cost.Provider)
	}
	if cost.Model != "claude-test" {
		t.Errorf("RecordCost model = %q, want claude-test (session-init resolved model)", cost.Model)
	}
	if cost.InputTokens != 10 || cost.OutputTokens != 5 {
		t.Errorf("RecordCost tokens = (%d,%d), want (10,5)", cost.InputTokens, cost.OutputTokens)
	}

	// Conversation: user + assistant persisted, count incremented by 2.
	msgs, err := b.convStore.Read(context.Background(), "sess-ok", 0, 0)
	if err != nil {
		t.Fatalf("read conversation: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("persisted messages = %d, want 2", len(msgs))
	}
	if msgs[0].Role != "user" || msgs[0].Content != "hello" {
		t.Errorf("first message = %+v, want user 'hello'", msgs[0])
	}
	if msgs[1].Role != "assistant" || msgs[1].Content != "Hello world" {
		t.Errorf("assistant message = role %q content %q, want assistant 'Hello world'", msgs[1].Role, msgs[1].Content)
	}
	doneMeta, _ := events[len(events)-1].Metadata.(map[string]any)
	if got, _ := doneMeta["message_id"].(string); got != msgs[1].ID {
		t.Errorf("done message_id = %q, want persisted assistant id %q", got, msgs[1].ID)
	}
	if got, _ := doneMeta["replied_at"].(string); got != msgs[1].Timestamp.UTC().Format("2006-01-02T15:04:05.000Z") {
		t.Errorf("done replied_at = %q, want persisted timestamp %s", got, msgs[1].Timestamp)
	}
	// 12 tool calls + 1 tool result = 13 summaries → capped at 10 + overflow note.
	if !strings.Contains(msgs[1].ToolSummary, "[tool: Bash]") {
		t.Errorf("tool summary missing tool call entries: %q", msgs[1].ToolSummary)
	}
	if !strings.Contains(msgs[1].ToolSummary, "...and 3 more") {
		t.Errorf("tool summary missing overflow note: %q", msgs[1].ToolSummary)
	}
	if len(resolver.increments) != 1 || resolver.increments[0] != 2 {
		t.Errorf("increments = %v, want [2]", resolver.increments)
	}
	// Auto-title from first message.
	if len(resolver.titles) != 1 || resolver.titles[0] != "hello" {
		t.Errorf("titles = %v, want [hello]", resolver.titles)
	}
}

// Short tool transcripts (≤10 summaries) join without the overflow note and
// the oversized tool result is truncated at 200 chars.
func TestHandleChatMessageToolSummaryShortAndTruncated(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(2), exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	err := b.HandleChatMessage(context.Background(), "user-1", "sess-short", "hi", func(ws.ChatEvent) {})
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	msgs, err := b.convStore.Read(context.Background(), "sess-short", 0, 0)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("messages = %d (err %v), want 2", len(msgs), err)
	}
	ts := msgs[1].ToolSummary
	if strings.Contains(ts, "more") {
		t.Errorf("short summary must not carry overflow note: %q", ts)
	}
	// Tool result content was 250 'A's; persisted summary holds 200 + "...".
	if !strings.Contains(ts, strings.Repeat("A", 200)+"...") {
		t.Errorf("tool result not truncated at 200 chars: %q", ts)
	}
	if strings.Contains(ts, strings.Repeat("A", 201)) {
		t.Errorf("tool result kept more than 200 chars: %q", ts)
	}
}

// ---------- auto-title truncation + non-fatal title failure ----------

func TestHandleChatMessageTitleTruncationAndTitleError(t *testing.T) {
	resolver := &capResolver{info: baseInfo(), titleErr: errors.New("title write failed")}
	// No container provider: the flow errors AFTER the title update, which
	// is exactly the window this test needs.
	b, _ := testBridge(t, resolver)

	// 80 runes incl. multi-byte — truncation must cut at 57 runes + "...".
	content := strings.Repeat("é", 80)
	err := b.HandleChatMessage(context.Background(), "user-1", "sess-title", content, func(ws.ChatEvent) {})
	if err == nil || !strings.Contains(err.Error(), "no container provider") {
		t.Fatalf("expected provider error after title update, got: %v", err)
	}
	if len(resolver.titles) != 1 {
		t.Fatalf("titles = %v, want exactly one update (titleErr is non-fatal)", resolver.titles)
	}
	want := strings.Repeat("é", 57) + "..."
	if resolver.titles[0] != want {
		t.Errorf("title = %q (%d runes), want 57 runes + ellipsis", resolver.titles[0], len([]rune(resolver.titles[0])))
	}
}

// A chat must never execute without its durable run admission.
func TestHandleChatMessageRunRecordErrorPreventsExecution(t *testing.T) {
	resolver := &capResolver{info: baseInfo(), createRunErr: errors.New("journal locked")}
	ctr := &scriptedContainer{agentExecErr: errors.New("exec must not be reached")}
	b := testBridgeWithContainer(t, resolver, ctr)
	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "user-1", "sess-recerr", "hi", func(e ws.ChatEvent) { events = append(events, e) })
	if err == nil || !strings.Contains(err.Error(), "create durable run") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resolver.runCreates) != 1 || len(resolver.runUpdates) != 0 {
		t.Fatalf("lifecycle: starts=%v updates=%v", resolver.runCreates, resolver.runUpdates)
	}
	messages, err := b.convStore.Read(context.Background(), "sess-recerr", 0, 0)
	if err != nil || len(messages) != 1 || messages[0].Role != conversation.RoleUser {
		t.Fatalf("trigger must survive failed admission: %+v %v", messages, err)
	}
	found := false
	for _, e := range events {
		if e.Type == "error" && e.Content == "failed to start a durable run" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing admission failure event")
	}
}

// ---------- cancellation mid-run ----------

// User presses stop while text is streaming: run is marked CANCELLED, the
// partial assistant response is persisted, message count bumps by 2, and no
// error event leaks to the client.
func TestHandleChatMessageCancelMidRunPersistsPartial(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(0), exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	var errEvents []ws.ChatEvent
	streamFn := func(e ws.ChatEvent) {
		if e.Type == "text" {
			cancel(ws.ErrExplicitStopRequested) // simulate stop button mid-stream
		}
		if e.Type == "error" {
			errEvents = append(errEvents, e)
		}
	}

	err := b.HandleChatMessage(ctx, "user-1", "sess-cancel", "hi", streamFn)
	if err == nil || !strings.Contains(err.Error(), "run agent") {
		t.Fatalf("expected wrapped run agent cancellation error, got: %v", err)
	}
	if !errors.Is(err, ws.ErrRunCancelled) {
		t.Fatalf("confirmed cancellation sentinel missing: %v", err)
	}
	if len(errEvents) != 0 {
		t.Errorf("cancellation must not stream error events, got %+v", errEvents)
	}
	if len(resolver.runUpdates) != 1 {
		t.Fatalf("runUpdates = %+v, want one CANCELLED", resolver.runUpdates)
	}
	upd := resolver.runUpdates[0]
	if upd.status != "CANCELLED" {
		t.Errorf("status = %q, want CANCELLED", upd.status)
	}
	if upd.errorMsg == nil || *upd.errorMsg != "cancelled" {
		t.Errorf("errorMsg = %v, want 'cancelled'", upd.errorMsg)
	}
	// Partial response was streamed before cancel → persisted + count of 2.
	msgs, rerr := b.convStore.Read(context.Background(), "sess-cancel", 0, 0)
	if rerr != nil {
		t.Fatalf("read conversation: %v", rerr)
	}
	if len(msgs) != 2 || msgs[1].Role != "assistant" || msgs[1].Content == "" {
		t.Fatalf("messages = %+v, want user + non-empty partial assistant", msgs)
	}
	if len(resolver.increments) != 1 || resolver.increments[0] != 2 {
		t.Errorf("increments = %v, want [2]", resolver.increments)
	}
}

// Stop before any text arrived: only the user message counts (delta 1) and
// no assistant message is persisted.
func TestHandleChatMessageCancelBeforeOutputCountsUserOnly(t *testing.T) {
	// updateRunErr also exercises the warn-only branch for a failed
	// CANCELLED status write — it must not change the returned error.
	resolver := &capResolver{info: baseInfo(), updateRunErr: errors.New("runs table locked")}
	ctr := &scriptedContainer{agentOutput: "", exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	streamFn := func(e ws.ChatEvent) {
		if e.Type == "status" && e.Content == "Starting agent..." {
			cancel()
		}
	}
	err := b.HandleChatMessage(ctx, "user-1", "sess-cancel2", "hi", streamFn)
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if errors.Is(err, ws.ErrRunCancelled) {
		t.Fatal("failed terminal bookkeeping claimed confirmed cancellation")
	}
	if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != "CANCELLED" {
		t.Fatalf("runUpdates = %+v, want one CANCELLED", resolver.runUpdates)
	}
	msgs, rerr := b.convStore.Read(context.Background(), "sess-cancel2", 0, 0)
	if rerr != nil {
		t.Fatalf("read conversation: %v", rerr)
	}
	if len(msgs) != 1 || msgs[0].Role != "user" {
		t.Fatalf("messages = %+v, want only the user message", msgs)
	}
	if len(resolver.increments) != 1 || resolver.increments[0] != 1 {
		t.Errorf("increments = %v, want [1]", resolver.increments)
	}
}

// ---------- auto-provision enqueue outcomes ----------

func TestHandleChatMessageEnqueueFailureSurfacesFailedEvent(t *testing.T) {
	info := baseInfo()
	info.DevcontainerConfig = `{"image":"x","features":{"ghcr.io/devcontainers/features/go:1":{}}}`
	info.CachedImage = ""
	resolver := &capResolver{info: info}
	b, _ := testBridge(t, resolver)
	enq := &stubEnqueuer{returnError: errors.New("builder offline")}
	b.SetProvisioningEnqueuer(enq)

	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "u", "sess-enqfail", "hi", func(e ws.ChatEvent) { events = append(events, e) })
	if err == nil || !strings.Contains(err.Error(), "auto-provision enqueue failed") {
		t.Fatalf("error = %v, want auto-provision enqueue failure", err)
	}
	if !strings.Contains(err.Error(), "builder offline") {
		t.Errorf("underlying enqueue error must be wrapped (%%w), got: %v", err)
	}
	var evt *ws.ChatEvent
	for i := range events {
		if events[i].Type == "crew_provisioning" {
			evt = &events[i]
		}
	}
	if evt == nil {
		t.Fatalf("expected crew_provisioning event, got %+v", events)
	}
	meta, _ := evt.Metadata.(map[string]any)
	if meta["status"] != "failed" {
		t.Errorf("event status = %v, want failed", meta["status"])
	}
	if errStr, _ := meta["error"].(string); !strings.Contains(errStr, "builder offline") {
		t.Errorf("event metadata.error = %v, want enqueue error text", meta["error"])
	}
	if !strings.Contains(evt.Content, "Could not start build") {
		t.Errorf("event content = %q, want failure copy", evt.Content)
	}
	// No job ever started, so there is nothing to attach the message to —
	// AttachPendingMessage must not be called on this path.
	if enq.attachCalled {
		t.Errorf("AttachPendingMessage must not be called when enqueue itself failed")
	}
}

func TestFirstMessageQueuedForBuildCapacity(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			info := baseInfo()
			info.DevcontainerConfig = `{"image":"x","features":{"ghcr.io/devcontainers/features/go:1":{}}}`
			info.CachedImage = ""
			b, _ := testBridge(t, &capResolver{info: info})
			enq := &stubEnqueuer{resStarted: !existing, resRunning: existing, resStatus: "pending"}
			b.SetProvisioningEnqueuer(enq)
			var event ws.ChatEvent
			err := b.HandleChatMessage(t.Context(), "u", "waiting-chat", "first message", func(e ws.ChatEvent) {
				if e.Type == ws.CrewProvisioningEventType {
					event = e
				}
			})
			if !errors.Is(err, ws.ErrCrewProvisioning) || !enq.attachCalled || !enq.attachMsg.Opts.UserMessagePersisted {
				t.Fatalf("first turn was not saved and attached: %v", err)
			}
			meta, _ := event.Metadata.(map[string]any)
			if meta["status"] != "pending" || !strings.Contains(event.Content, "waiting") {
				t.Fatalf("missing waiting notice: %+v", event)
			}
		})
	}
}

func TestHandleChatMessageEnqueueAlreadyRunning(t *testing.T) {
	info := baseInfo()
	info.DevcontainerConfig = `{"image":"x","features":{"ghcr.io/devcontainers/features/go:1":{}}}`
	info.CachedImage = ""
	resolver := &capResolver{info: info}
	b, _ := testBridge(t, resolver)
	enq := &stubEnqueuer{resRunning: true}
	b.SetProvisioningEnqueuer(enq)

	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "u", "sess-enqrun", "hi", func(e ws.ChatEvent) { events = append(events, e) })
	if err == nil || !strings.Contains(err.Error(), "provisioning kicked off") {
		t.Fatalf("error = %v, want kicked-off sentinel", err)
	}
	// A job IS already running (AlreadyRunning), so the message must still be
	// attached to it — this is the "second message while building" case that
	// coalescing (api.ProvisionJob.Pending) exists to handle.
	if !enq.attachCalled || enq.attachMsg.Content != "hi" || enq.attachMsg.ChatID != "sess-enqrun" {
		t.Errorf("expected the message attached to the already-running job, got called=%v msg=%+v", enq.attachCalled, enq.attachMsg)
	}
	var saw bool
	for _, e := range events {
		if e.Type == "crew_provisioning" {
			saw = true
			meta, _ := e.Metadata.(map[string]any)
			if meta["status"] != "running" {
				t.Errorf("event status = %v, want running (job already in flight)", meta["status"])
			}
		}
	}
	if !saw {
		t.Fatalf("expected crew_provisioning event, got %+v", events)
	}
}

// ---------- cold-start CrewConfig assembly from cached requirements ----------

func TestHandleChatMessageColdStartAppliesCachedRequirements(t *testing.T) {
	info := baseInfo()
	info.ContainerEnv = map[string]string{"FOO": "root"}
	info.RootPostStart = []string{"user-hook"}
	info.CachedRequirements = &devcontainer.AggregatedRequirements{
		ContainerEnv:      map[string]string{"FOO": "feature", "ONLY_FEATURE": "x"},
		Privileged:        true,
		Init:              true,
		CapAdd:            []string{"SYS_ADMIN"},
		SecurityOpt:       []string{"seccomp=unconfined"},
		Mounts:            []devcontainer.FeatureMount{{Source: "dind-${devcontainerId}", Target: "/var/lib/docker", Type: "volume"}},
		PostStartCommands: []string{"feature-hook"},
	}
	resolver := &capResolver{info: info}
	ctr := &scriptedContainer{agentExecErr: errors.New("exec stub"), exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	_ = b.HandleChatMessage(context.Background(), "u", "sess-req", "hi", func(ws.ChatEvent) {})

	cc := ctr.lastEnsureCfg(t)
	if !cc.Privileged || !cc.Init {
		t.Errorf("Privileged/Init = %v/%v, want true/true", cc.Privileged, cc.Init)
	}
	if len(cc.CapAdd) != 1 || cc.CapAdd[0] != "SYS_ADMIN" {
		t.Errorf("CapAdd = %v", cc.CapAdd)
	}
	if len(cc.SecurityOpt) != 1 || cc.SecurityOpt[0] != "seccomp=unconfined" {
		t.Errorf("SecurityOpt = %v", cc.SecurityOpt)
	}
	// Root env wins on conflict; feature-only keys survive.
	if cc.ContainerEnv["FOO"] != "root" {
		t.Errorf("ContainerEnv[FOO] = %q, want root", cc.ContainerEnv["FOO"])
	}
	if cc.ContainerEnv["ONLY_FEATURE"] != "x" {
		t.Errorf("ContainerEnv[ONLY_FEATURE] = %q, want x", cc.ContainerEnv["ONLY_FEATURE"])
	}
	// ${devcontainerId} must be expanded before Docker sees it.
	if len(cc.ExtraMounts) != 1 {
		t.Fatalf("ExtraMounts = %v", cc.ExtraMounts)
	}
	m := cc.ExtraMounts[0]
	if strings.Contains(m.Source, "$") {
		t.Errorf("mount source not expanded: %q", m.Source)
	}
	if want := devcontainer.ExpandVars("dind-${devcontainerId}", info.CrewID); m.Source != want {
		t.Errorf("mount source = %q, want %q", m.Source, want)
	}
	if m.Target != "/var/lib/docker" || m.Type != "volume" {
		t.Errorf("mount = %+v", m)
	}
	// Feature hooks first, user intent last.
	if len(cc.PostStartCommands) != 2 || cc.PostStartCommands[0] != "feature-hook" || cc.PostStartCommands[1] != "user-hook" {
		t.Errorf("PostStartCommands = %v, want [feature-hook user-hook]", cc.PostStartCommands)
	}
}

// ---------- sidecar services ----------

func TestHandleChatMessageServicesStartViaSidecarProvider(t *testing.T) {
	info := baseInfo()
	info.ServicesJSON = `[{"name":"db","image":"postgres:16","env_refs":["PG_PASS","MISSING"]}]`
	info.ServiceEnvLookup = func(envVar string) string {
		if envVar == "PG_PASS" {
			return "hunter2"
		}
		return ""
	}
	resolver := &capResolver{info: info}
	ctr := &sidecarScriptedContainer{
		scriptedContainer: scriptedContainer{agentOutput: claudeSuccessOutput(0), exitCode: 0},
	}
	b := testBridgeWithContainer(t, resolver, ctr)

	err := b.HandleChatMessage(context.Background(), "u", "sess-svc", "hi", func(ws.ChatEvent) {})
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}

	ctr.svcMu.Lock()
	defer ctr.svcMu.Unlock()
	if len(ctr.svcCfgs) != 1 {
		t.Fatalf("EnsureCrewServices calls = %d, want 1", len(ctr.svcCfgs))
	}
	svcs := ctr.svcCfgs[0].Services
	if len(svcs) != 1 || svcs[0].Name != "db" || svcs[0].Image != "postgres:16" {
		t.Fatalf("Services = %+v", svcs)
	}
	if svcs[0].Env["PG_PASS"] != "hunter2" {
		t.Errorf("env_ref not resolved into service env: %v", svcs[0].Env)
	}
	if _, ok := svcs[0].Env["MISSING"]; ok {
		t.Errorf("unresolvable env_ref must be dropped: %v", svcs[0].Env)
	}
}

func TestHandleChatMessageServicesErrorAborts(t *testing.T) {
	info := baseInfo()
	info.ServicesJSON = `[{"name":"db","image":"postgres:16"}]`
	resolver := &capResolver{info: info}
	ctr := &sidecarScriptedContainer{
		scriptedContainer: scriptedContainer{agentOutput: claudeSuccessOutput(0), exitCode: 0},
		servicesErr:       errors.New("port already allocated"),
	}
	b := testBridgeWithContainer(t, resolver, ctr)

	var errEvents []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "u", "sess-svcerr", "hi", func(e ws.ChatEvent) {
		if e.Type == "error" {
			errEvents = append(errEvents, e)
		}
	})
	if err == nil || !strings.Contains(err.Error(), "ensure crew services") {
		t.Fatalf("error = %v, want 'ensure crew services' wrap", err)
	}
	found := false
	for _, e := range errEvents {
		if strings.Contains(e.Content, "failed to start sidecar services") && !strings.Contains(e.Content, "port already allocated") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected sidecar failure error event, got %+v", errEvents)
	}
}

func TestHandleChatMessageInvalidServicesJSONSkipsSidecars(t *testing.T) {
	info := baseInfo()
	info.ServicesJSON = `[{"image":"postgres:16"}]` // missing name → decode rejects
	resolver := &capResolver{info: info}
	ctr := &sidecarScriptedContainer{
		scriptedContainer: scriptedContainer{agentOutput: claudeSuccessOutput(0), exitCode: 0},
	}
	b := testBridgeWithContainer(t, resolver, ctr)

	var statuses []string
	err := b.HandleChatMessage(context.Background(), "u", "sess-svcbad", "hi", func(e ws.ChatEvent) {
		if e.Type == "status" {
			statuses = append(statuses, e.Content)
		}
	})
	// Invalid services config must NOT fail the run — the agent runs solo.
	if err != nil {
		t.Fatalf("invalid services_json must be non-fatal, got: %v", err)
	}
	var saw bool
	for _, s := range statuses {
		if strings.Contains(s, "Sidecar services skipped") {
			saw = true
		}
	}
	if !saw {
		t.Errorf("expected 'Sidecar services skipped' status, got %v", statuses)
	}
	ctr.svcMu.Lock()
	defer ctr.svcMu.Unlock()
	if len(ctr.svcCfgs) != 0 {
		t.Errorf("EnsureCrewServices must not be called for invalid config, calls = %d", len(ctr.svcCfgs))
	}
}

func TestHandleChatMessageServicesUnsupportedProvider(t *testing.T) {
	info := baseInfo()
	info.ServicesJSON = `[{"name":"db","image":"postgres:16"}]`
	resolver := &capResolver{info: info}
	// Plain scriptedContainer does NOT implement SidecarProvider.
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(0), exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	var statuses []string
	err := b.HandleChatMessage(context.Background(), "u", "sess-nosp", "hi", func(e ws.ChatEvent) {
		if e.Type == "status" {
			statuses = append(statuses, e.Content)
		}
	})
	if err != nil {
		t.Fatalf("missing sidecar capability must be non-fatal, got: %v", err)
	}
	var saw bool
	for _, s := range statuses {
		if strings.Contains(s, "provider doesn't support them yet") {
			saw = true
		}
	}
	if !saw {
		t.Errorf("expected dormant-services status event, got %v", statuses)
	}
}

// ---------- completed-run bookkeeping failures are non-fatal ----------

func TestHandleChatMessageCompletedBookkeepingErrorsNonFatal(t *testing.T) {
	resolver := &capResolver{
		info:         baseInfo(),
		updateRunErr: errors.New("runs table locked"),
		incErr:       errors.New("chats table locked"),
	}
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(0), exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "u", "sess-bk", "hi", func(e ws.ChatEvent) { events = append(events, e) })
	if err != nil {
		t.Fatalf("bookkeeping failures must be non-fatal, got: %v", err)
	}
	if len(events) == 0 || events[len(events)-1].Type != "done" {
		t.Errorf("expected terminal done event, got %+v", events)
	}
	// COMPLETED update was still attempted despite the configured error.
	if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != "COMPLETED" {
		t.Errorf("runUpdates = %+v, want one COMPLETED", resolver.runUpdates)
	}
	msgs, rerr := b.convStore.Read(context.Background(), "sess-bk", 0, 0)
	if rerr != nil || len(msgs) != 2 {
		t.Errorf("messages = %d (err %v), want 2 despite bookkeeping errors", len(msgs), rerr)
	}
}

// ---------- assistant persist failure ----------

// Cancelling the context exactly when the COMPLETED run update lands makes
// the subsequent assistant-message Append fail (the conversation store
// checks ctx.Err() first), driving the "failed to save response" branch.
func TestHandleChatMessagePersistsAssistantBeforePublishingCompletion(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(1), exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	var completed bool
	resolver.onUpdateRun = func(status string) {
		if status != "COMPLETED" {
			return
		}
		completed = true
		messages, err := b.convStore.Read(t.Context(), "sess-persist", 0, 0)
		if err != nil || len(messages) != 2 || messages[1].Role != conversation.RoleAssistant {
			t.Fatalf("at completion: %d messages, %v", len(messages), err)
		}
	}
	if err := b.HandleChatMessage(t.Context(), "u", "sess-persist", "hi", func(ws.ChatEvent) {}); err != nil || !completed {
		t.Fatalf("run error %v, completed=%v", err, completed)
	}
}

func TestHandleChatMessageDoneCarriesTraceID(t *testing.T) {
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10},
		SpanID:     trace.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)

	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(0), exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	var done *ws.ChatEvent
	err := b.HandleChatMessage(ctx, "u", "sess-trace", "hi", func(e ws.ChatEvent) {
		if e.Type == "done" {
			cp := e
			done = &cp
		}
	})
	if err != nil {
		t.Fatalf("expected success, got: %v", err)
	}
	if done == nil {
		t.Fatal("no done event streamed")
	}
	meta, _ := done.Metadata.(map[string]any)
	if meta == nil {
		t.Fatalf("done metadata = %T, want map with trace_id", done.Metadata)
	}
	if meta["trace_id"] != sc.TraceID().String() {
		t.Errorf("trace_id = %v, want %s", meta["trace_id"], sc.TraceID().String())
	}
}

// ---------- log writer failure is non-fatal ----------

// A broken log collector (base path under a regular file) makes every
// logBuf.Append fail; the bridge must log at debug and keep streaming.
func TestHandleChatMessageLogWriteFailureMarksRecordIncomplete(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("file, not dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.Default()
	convStore := conversation.NewStore(dir, logger)
	logWriter := logcollector.NewWriter(filepath.Join(blocker, "logs"), logger)
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(1), exitCode: 0}
	orch := orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger)
	b := New(orch, ctr, convStore, logWriter, resolver, BridgeConfig{}, logger)

	var sawError bool
	err := b.HandleChatMessage(context.Background(), "u", "sess-logfail", "hi", func(e ws.ChatEvent) {
		if e.Type == "error" && e.Content == orchestrator.ErrRunOutputIncomplete.Error() {
			sawError = true
		}
	})
	if !errors.Is(err, orchestrator.ErrRunOutputIncomplete) || !sawError {
		t.Fatalf("run error %v, surfaced=%v", err, sawError)
	}
	if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != "FAILED" {
		t.Fatalf("run updates %v", resolver.runUpdates)
	}
	msgs, rerr := b.convStore.Read(context.Background(), "sess-logfail", 0, 0)
	if rerr != nil || len(msgs) != 2 {
		t.Fatalf("messages = %d (err %v), want 2", len(msgs), rerr)
	}
	parts := msgs[1].Parts
	if len(parts) == 0 || parts[len(parts)-1].Type != "error" {
		t.Fatal("missing incomplete audit marker")
	}
}

// claudeProvenanceNoOutput is the same session-init line with nothing after
// it: the CLI opened a session, told us what it was, and then produced no
// answer. The run is recorded FAILED (#545).
const claudeProvenanceNoOutput = `{"type":"system","subtype":"init","model":"claude-test","session_id":"sess-abc","claude_code_version":"2.1.219","apiKeySource":"none","permissionMode":"bypassPermissions"}
`

// "Which CLI answered, and did everything load?" is a question asked about the
// run that WENT WRONG. Recording provenance only on the happy path answers it
// exactly when nobody needs it — so every terminal update carries it, not just
// COMPLETED.
func TestHandleChatMessage_FailedRunStillRecordsProvenance(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeProvenanceNoOutput, exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	_ = b.HandleChatMessage(context.Background(), "user-1", "sess-prov-fail", "hello", func(ws.ChatEvent) {})

	if len(resolver.runUpdates) == 0 {
		t.Fatal("no UpdateRun call recorded")
	}
	last := resolver.runUpdates[len(resolver.runUpdates)-1]
	if last.status != "FAILED" {
		t.Fatalf("run status = %q, want FAILED — the fixture produces no answer", last.status)
	}
	for k, want := range map[string]any{
		"cli_version":     "2.1.219",
		"permission_mode": "bypassPermissions",
		"session_id":      "sess-abc",
		"api_key_source":  "none",
	} {
		if last.metadata[k] != want {
			t.Errorf("FAILED metadata[%q] = %v, want %v — a failed run is the one you need this for", k, last.metadata[k], want)
		}
	}
	// The path's own diagnosis must survive the shared builder.
	if last.metadata["reason"] != "no_output" {
		t.Errorf("FAILED metadata[reason] = %v, want no_output", last.metadata["reason"])
	}
}

// Every journal entry the orchestrator emits during a chat run — exec.command,
// chat.agent_response, run.session_init, sidecar.stale — landed with an EMPTY
// trace_id, because only `run.started`/`run.completed` are emitted by the API
// layer, which stamps TraceID itself. The orchestrator's own JournalEntry has
// no TraceID field at all: it inherits the id from the context, and the chat
// path never stamped one.
//
// Consequence: `crewship journal --run-id <id>` returned nothing for a chat
// run, so provenance recorded during the run could not be tied back to it.
// The assignment dispatch path already does this (assignments_run.go).
func TestHandleChatMessage_StampsRunIDOnTheJournalContext(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeProvenanceOutput, exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	var seen []string
	b.orch.SetJournal(recordingRunIDJournal{fn: func(ctx context.Context) {
		seen = append(seen, journal.RunIDFromContext(ctx))
	}})

	if err := b.HandleChatMessage(context.Background(), "user-1", "sess-trace", "hello", func(ws.ChatEvent) {}); err != nil {
		t.Fatalf("HandleChatMessage: %v", err)
	}
	b.orch.StopAccepting() // the inventory may still be emitting
	if len(seen) == 0 {
		t.Fatal("the orchestrator emitted no journal entries — nothing to correlate")
	}
	for i, runID := range seen {
		if runID == "" {
			t.Fatalf("orchestrator journal entry %d carries no run id: `journal --run-id` cannot find it", i)
		}
	}
}

// recordingRunIDJournal captures the run id visible on the emit context.
type recordingRunIDJournal struct{ fn func(context.Context) }

func (r recordingRunIDJournal) Emit(ctx context.Context, _ orchestrator.JournalEntry) (string, error) {
	r.fn(ctx)
	return "j_test", nil
}

// The no-output failure is the canonical symptom of a permission-blocked run:
// the CLI denied every tool, so the agent produced nothing. That is precisely
// the terminal path that recorded no permission_denials, because only the
// COMPLETED branch merged result usage — so the read-back chain never fired on
// the case it was built for.
func TestHandleChatMessage_FailedRunRecordsPermissionDenials(t *testing.T) {
	const denied = `{"type":"system","subtype":"init","model":"claude-test","session_id":"sess-d","claude_code_version":"2.1.219","apiKeySource":"none"}
{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.01,"num_turns":1,"permission_denials":[{"tool_name":"Bash","tool_input":{"command":"curl http://x"}}]}
`
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: denied, exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	_ = b.HandleChatMessage(context.Background(), "user-1", "sess-denied", "hello", func(ws.ChatEvent) {})

	if len(resolver.runUpdates) == 0 {
		t.Fatal("no UpdateRun call recorded")
	}
	last := resolver.runUpdates[len(resolver.runUpdates)-1]
	if last.status != "FAILED" {
		t.Fatalf("run status = %q, want FAILED — the fixture produces no answer", last.status)
	}
	if last.metadata["permission_denials"] == nil {
		t.Errorf("FAILED metadata carries no permission_denials: %+v — the run reads as one that CHOSE not to act", last.metadata)
	}
	// Result usage belongs on the failing record for the same reason: a run
	// that burned tokens and then failed still cost money.
	if last.metadata["total_cost_usd"] == nil {
		t.Errorf("FAILED metadata carries no cost: %+v", last.metadata)
	}
}

// A run that spent money and then failed spent the money. The chat path
// recorded the spend on the run record — #1950 made every terminal branch
// carry the accumulator — but kept billing the paymaster ledger only on the
// COMPLETED branch, while the scheduler bills before its runErr branch.
//
// So `crewship run get` shows the cost and the ledger shows nothing: budget
// enforcement under-counts and the cap does not trip on exactly the runs that
// burn tokens without producing an answer.
func TestHandleChatMessage_FailedRunStillBillsTheLedger(t *testing.T) {
	// No output, so the run is FAILED (#545) — and a real cost on the result.
	const spentThenFailed = `{"type":"system","subtype":"init","model":"claude-test","session_id":"sess-b","claude_code_version":"2.1.219"}
{"type":"result","subtype":"success","is_error":false,"total_cost_usd":4,"num_turns":9,"usage":{"input_tokens":1000,"output_tokens":500}}
`
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: spentThenFailed, exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	_ = b.HandleChatMessage(context.Background(), "user-1", "sess-bill", "hello", func(ws.ChatEvent) {})

	if len(resolver.runUpdates) == 0 {
		t.Fatal("no UpdateRun call recorded")
	}
	last := resolver.runUpdates[len(resolver.runUpdates)-1]
	if last.status != "FAILED" {
		t.Fatalf("run status = %q, want FAILED", last.status)
	}
	if last.metadata["total_cost_usd"] == nil {
		t.Fatalf("the run record does not report the spend: %+v", last.metadata)
	}
	if len(resolver.costCalls) == 0 {
		t.Fatalf("run record reports total_cost_usd=%v but the ledger recorded nothing — "+
			"the budget cap cannot trip on a run that spends and then fails",
			last.metadata["total_cost_usd"])
	}
}

// …and a run the user STOPPED spent the money too.
//
// Billing was hoisted above the runErr branch to end that under-counting, but it
// was handed `ctx` — the per-turn run context ws.Client.handleCancelMessage
// cancels on Stop. IPCResolver.RecordCost builds its POST with
// http.NewRequestWithContext, so on a cancelled context the request dies before
// it leaves the process and the spend survives only as a WARN line: the same
// under-counting, moved from failed runs to cancelled ones. Seven lines below,
// the CANCELLED branch already builds a detached context for exactly this reason.
func TestHandleChatMessage_CancelledRunStillBillsTheLedger(t *testing.T) {
	// Tokens are burned and reported before the user presses Stop.
	const spentThenStopped = `{"type":"system","subtype":"init","model":"claude-test","session_id":"sess-c"}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"half an answ"}}}
{"type":"result","subtype":"success","is_error":false,"total_cost_usd":4,"num_turns":9,"usage":{"input_tokens":1000,"output_tokens":500}}
`
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: spentThenStopped, exitCode: 0}
	b := testBridgeWithContainer(t, resolver, ctr)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Stop button, mid-stream: the hub cancels the run context.
	streamFn := func(e ws.ChatEvent) {
		if e.Type == "text" {
			cancel()
		}
	}

	err := b.HandleChatMessage(ctx, "user-1", "sess-stopped", "hello", streamFn)
	if err == nil || !strings.Contains(err.Error(), "run agent") {
		t.Fatalf("expected the wrapped cancellation error, got: %v", err)
	}
	if len(resolver.runUpdates) != 1 || resolver.runUpdates[0].status != "CANCELLED" {
		t.Fatalf("runUpdates = %+v, want one CANCELLED", resolver.runUpdates)
	}
	if len(resolver.costCalls) != 1 {
		t.Fatalf("RecordCost calls = %d, want 1 — a cancelled run that burned tokens still owes the ledger",
			len(resolver.costCalls))
	}
	if resolver.costCtxErrs[0] != nil {
		t.Fatalf("RecordCost got an already-cancelled context (%v): the POST never leaves the process, "+
			"so `crewship run get` shows the spend and the paymaster ledger has no row",
			resolver.costCtxErrs[0])
	}
	if got := resolver.costCalls[0]; got.InputTokens != 1000 || got.OutputTokens != 500 {
		t.Errorf("billed tokens = (%d,%d), want (1000,500)", got.InputTokens, got.OutputTokens)
	}
}

func (r *capResolver) ResolveHumanChat(ctx context.Context, user, chat string) (*ChatInfo, error) {
	return r.ResolveChat(ctx, chat)
}

func TestHandleChatMessageCodexBilling(t *testing.T) {
	for _, mode := range []string{"subscription", "write_error", "api_key", "failed", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			info := baseInfo()
			info.CLIAdapter = "CODEX_CLI"
			info.LLMProvider = "OPENAI"
			info.LLMModel = "gpt-5.5"
			login := orchestrator.Credential{ID: "login", Type: "PROVIDER_LOGIN", Provider: "OPENAI", EnvVarName: "OPENAI_API_KEY", PlainValue: "fixture-access", Fields: []orchestrator.CredentialField{
				{Key: "mode", Value: "subscription"}, {Key: "plan", Value: "plus"}, {Key: "id_token", Value: "fixture-id"}, {Key: "account_id", Value: "fixture-account"}, {Key: "refresh_token", Value: "fixture-refresh"},
			}}
			if mode == "api_key" {
				login.Fields = []orchestrator.CredentialField{{Key: "mode", Value: "api_key"}}
			}
			info.Credentials = []orchestrator.Credential{login}
			resolver := &capResolver{info: info}
			ctr := &scriptedContainer{codexPreflight: true, agentOutput: `{"type":"item.completed","item":{"type":"agent_message","text":"Hello"}}
{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":20,"cached_input_tokens":30}}
`}
			if mode == "failed" {
				ctr.exitCode = 1
			}
			b := testBridgeWithContainer(t, resolver, ctr)
			var calls []orchestrator.SubscriptionUsage
			b.orch.SetSubscriptionUsageRecorder(func(ctx context.Context, u orchestrator.SubscriptionUsage) error {
				if ctx.Err() != nil {
					t.Errorf("cancelled billing context: %v", ctx.Err())
				}
				calls = append(calls, u)
				if mode == "write_error" {
					return errors.New("ledger unavailable")
				}
				return nil
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := b.HandleChatMessage(ctx, "user-1", "sess-codex", "hello", func(e ws.ChatEvent) {
				if mode == "cancel" && e.Type == "text" {
					cancel()
				}
			})
			if (err != nil) != (mode == "failed" || mode == "cancel") {
				t.Fatalf("unexpected run outcome: %v", err)
			}
			if mode == "api_key" {
				if len(calls) != 0 || len(resolver.costCalls) != 1 || resolver.costCalls[0].InputTokens != 100 {
					t.Fatalf("subscription=%+v metered=%+v", calls, resolver.costCalls)
				}
				return
			}
			if len(calls) != 1 || calls[0].Plan != "ChatGPT Plus" || calls[0].InputTokens != 100 || calls[0].OutputTokens != 20 || calls[0].CachedInputTokens != 30 || len(resolver.costCalls) != 0 {
				t.Fatalf("subscription=%+v metered=%+v err=%v", calls, resolver.costCalls, err)
			}
		})
	}
}

func TestHandleChatMessage_CodexToolDiagnostic(t *testing.T) {
	info := baseInfo()
	info.CLIAdapter = "CODEX_CLI"
	resolver := &capResolver{info: info}
	ctr := &scriptedContainer{codexPreflight: true, agentOutput: `{"type":"thread.started","thread_id":"thread-test"}
{"type":"item.started","item":{"type":"command_execution","id":"c","command":"private-input"}}
WARNING human approval private-warning
ERROR approval request failed private-error
{"type":"item.completed","item":{"type":"command_execution","id":"c","status":"declined","aggregated_output":"private-result"}}
{"type":"turn.completed","usage":{"input_tokens":10}}
`}
	b := testBridgeWithContainer(t, resolver, ctr)
	j := &recordingEntries{}
	b.orch.SetJournal(j)
	var text string
	err := b.HandleChatMessage(context.Background(), "user-1", "sess-codex", "hello", func(e ws.ChatEvent) {
		if e.Type == "text" {
			text += e.Content
		}
	})
	b.orch.StopAccepting()
	if err == nil || !strings.Contains(err.Error(), "approval") || text != "" {
		t.Fatalf("err=%v text=%q", err, text)
	}
	if n := len(resolver.runUpdates); n == 0 || resolver.runUpdates[n-1].status != "FAILED" {
		t.Fatal("expected FAILED")
	}
	count := 0
	for _, e := range j.entries {
		if e.Type != "run.agent_span" {
			continue
		}
		count++
		if e.AgentID != info.AgentID || e.Payload["run_id"] != e.ActorID || !strings.HasPrefix(e.ActorID, "msg_") || e.Payload["status"] != "error" || strings.Contains(fmt.Sprint(e), "private-") {
			t.Fatalf("span: %+v", e)
		}
	}
	if count != 1 {
		t.Fatalf("got %d spans", count)
	}
}

func TestFirstMessageBuildQueueFull(t *testing.T) {
	info := baseInfo()
	info.DevcontainerConfig = `{"image":"x","features":{"ghcr.io/devcontainers/features/go:1":{}}}`
	info.CachedImage = ""
	b, _ := testBridge(t, &capResolver{info: info})
	enq := &stubEnqueuer{returnError: ErrBuildQueueFull}
	b.SetProvisioningEnqueuer(enq)
	var event ws.ChatEvent
	err := b.HandleChatMessage(t.Context(), "u", "full-chat", "first", func(e ws.ChatEvent) {
		if e.Type == ws.CrewProvisioningEventType {
			event = e
		}
	})
	meta, _ := event.Metadata.(map[string]any)
	if !errors.Is(err, ErrBuildQueueFull) || enq.attachCalled || meta["status"] != "failed" || !strings.Contains(event.Content, "queue is full") || strings.Contains(event.Content, "automatically") {
		t.Fatalf("expected a refusal without a queued send: %v %+v", err, event)
	}
}
