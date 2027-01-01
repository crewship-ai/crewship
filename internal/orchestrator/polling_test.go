package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/ws"
)

const pollCount = 64
const claudePoll = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"p%d","name":"poll","input":{"job":"sample"}}]}}`
const pollSuccess = `{"type":"result","subtype":"success","is_error":false,"result":"complete"}`

func pollingStream(call string) string {
	var b strings.Builder
	for i := range pollCount {
		fmt.Fprintf(&b, call+"\n", i)
	}
	return b.String()
}

type pollCase struct{ adapter, call, end string }

// Calls whose input is missing or null look alike whatever they did.
func unknownInputPolls() []pollCase {
	return []pollCase{
		{"GEMINI_CLI", `{"type":"tool_use","tool_name":"poll","tool_id":"p%d","parameters":null}`, `{"type":"result","status":"success","response":"complete","stats":{}}`},
		{"CODEX_CLI", `{"type":"item.started","item":{"type":"mcp_tool_call","id":"p%[1]d","server":"demo","tool":"poll","arguments":null}}` + "\n" + `{"type":"item.completed","item":{"type":"mcp_tool_call","id":"p%[1]d","server":"demo","tool":"poll","status":"completed","result":{"content":[{"type":"text","text":"pending"}]}}}`, `{"type":"item.completed","item":{"type":"agent_message","id":"answer","text":"complete"}}` + "\n" + `{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`},
		{"CURSOR_CLI", `{"type":"tool_call","subtype":"started","call_id":"p%d","tool_call":{"readToolCall":{}}}`, pollSuccess},
	}
}

func knownInputPolls() []pollCase {
	return []pollCase{
		{"CLAUDE_CODE", claudePoll, `{"type":"assistant","message":{"content":[{"type":"text","text":"complete"}]}}` + "\n" + pollSuccess},
		{"FACTORY_DROID", `{"type":"tool_call","id":"p%[1]d","toolId":"t%[1]d","toolName":"shell","parameters":{"cmd":"poll"}}`, pollSuccess},
		{"OPENCODE", `{"type":"tool_use","sessionID":"s","part":{"id":"p%d","tool":"bash","state":{"status":"running","input":{"cmd":"poll"}}}}`, `{"type":"step_finish","sessionID":"s","part":{"id":"end","reason":"stop","tokens":{"input":10,"output":5}}}`},
		{"CODEX_CLI", `{"type":"item.started","item":{"type":"mcp_tool_call","id":"p%[1]d","server":"demo","tool":"poll","arguments":{"job":"sample"}}}` + "\n" + `{"type":"item.completed","item":{"type":"mcp_tool_call","id":"p%[1]d","server":"demo","tool":"poll","status":"completed","result":{"content":[{"type":"text","text":"pending"}]}}}`, `{"type":"item.completed","item":{"type":"agent_message","id":"answer","text":"complete"}}` + "\n" + `{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`},
		{"GEMINI_CLI", `{"type":"tool_use","tool_name":"poll","tool_id":"p%d","parameters":{"job":"sample"}}`, `{"type":"result","status":"success","response":"complete","stats":{}}`},
	}
}

func TestRunAgentPollingContinues(t *testing.T) {
	for _, tc := range append(unknownInputPolls(), knownInputPolls()...) {
		t.Run(tc.adapter, func(t *testing.T) {
			state := newMemState()
			o := New(covNewRunContainer(covRunOpts{stream: pollingStream(tc.call) + tc.end + "\n"}), state, covQuietLogger())
			req := covRunReq()
			req.CLIAdapter = tc.adapter
			req.InteractiveChat = true
			req.RequireCompleteChatOutput = true
			calls, results := 0, 0
			err := o.RunAgent(t.Context(), req, func(e AgentEvent) {
				switch e.Type {
				case "tool_call":
					calls++
				case "result":
					if calls == pollCount {
						results++
					}
				}
			})
			if status := covRunStatus(t, state, req.RunID); err != nil || status != "completed" || calls != pollCount || results != 1 {
				t.Fatalf("calls=%d final results=%d status=%s err=%v", calls, results, status, err)
			}
		})
	}
}

func TestRunAgentPollingStop(t *testing.T) {
	state := newMemState()
	o := New(covNewRunContainer(covRunOpts{stream: pollingStream(claudePoll), agentExit: 143, tmuxStopOut: "SENT\nABSENT"}), state, covQuietLogger())
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	req := covRunReq()
	req.InteractiveChat = true
	calls := 0
	err := o.RunAgent(ctx, req, func(e AgentEvent) {
		if e.Type == "tool_call" {
			calls++
			if calls == 60 {
				cancel(ws.ErrExplicitStopRequested)
			}
		}
	})
	if status := covRunStatus(t, state, req.RunID); calls < 60 || !errors.Is(err, ErrExecutionStopConfirmed) || status != "cancelled" {
		t.Fatalf("calls=%d status=%s err=%v", calls, status, err)
	}
}

func TestRunAgentBackgroundLoopStops(t *testing.T) {
	for _, tc := range knownInputPolls() {
		t.Run(tc.adapter, func(t *testing.T) {
			state := newMemState()
			o := New(covNewRunContainer(covRunOpts{stream: pollingStream(tc.call) + tc.end + "\n", agentExit: 143, tmuxStopOut: "SENT\nABSENT"}), state, covQuietLogger())
			req := covRunReq()
			req.CLIAdapter = tc.adapter
			var exits []int
			req.OnExecTerminal = func(code int) { exits = append(exits, code) }
			err := o.RunAgent(t.Context(), req, nil)
			if status := covRunStatus(t, state, req.RunID); err == nil || !strings.Contains(err.Error(), "stuck loop") || status != "error" {
				t.Fatalf("status=%s err=%v", status, err)
			}
			if len(exits) != 1 || exits[0] != 143 {
				t.Fatalf("terminal exits=%v", exits)
			}
		})
	}
}

func TestRunAgentBackgroundUnknownInputContinues(t *testing.T) {
	for _, tc := range unknownInputPolls() {
		t.Run(tc.adapter, func(t *testing.T) {
			state := newMemState()
			o := New(covNewRunContainer(covRunOpts{stream: pollingStream(tc.call) + tc.end + "\n"}), state, covQuietLogger())
			req := covRunReq()
			req.CLIAdapter = tc.adapter
			err := o.RunAgent(t.Context(), req, nil)
			if status := covRunStatus(t, state, req.RunID); err != nil || status != "completed" {
				t.Fatalf("status=%s err=%v", status, err)
			}
		})
	}
}

// The agent's process may outlive the observer. Until its end is proven nothing may start in its place.
func TestRunAgentBackgroundLoopKeepsOwnershipWhileProcessMayLive(t *testing.T) {
	state := newMemState()
	o := New(covNewRunContainer(covRunOpts{stream: pollingStream(claudePoll), agentRunning: true}), state, covQuietLogger())
	o.SetDetachedExecMonitoring(time.Millisecond, time.Hour)
	req := covRunReq()
	req.RunID = "loop-unconfirmed-original"
	req.OnExecTerminal = func(int) { t.Error("unproven stop reported a terminal exit") }
	err := o.RunAgent(t.Context(), req, nil)
	if status := covRunStatus(t, state, req.RunID); !errors.Is(err, ErrDetachedStillRunning) || status != "running" {
		t.Fatalf("status=%s err=%v", status, err)
	}
	o.detachedMu.Lock()
	h := o.detached[req.RunID]
	o.detachedMu.Unlock()
	if h == nil {
		t.Fatal("no owner watches the process")
	}
	t.Cleanup(func() { o.closeDetachedHold(h, true) })
	if err := o.RunAgent(t.Context(), req, nil); !errors.Is(err, ErrAgentDetachedBusy) {
		t.Fatalf("a second execution was let in: %v", err)
	}
}

// Once the process is proven gone the run failed because of its loop. Only a person's own stop makes it cancelled.
func TestRunAgentBackgroundLoopHeldOutcome(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stop       func(*testing.T, *Orchestrator, string)
		exit       int
		wantStatus string
		wantOrigin string
		wantAudit  string
	}{
		{name: "nobody else stopped it", exit: 143, wantStatus: "error", wantOrigin: "loop_detected", wantAudit: "agent.run.failed"},
		{name: "it ended by itself meanwhile", exit: 0, wantStatus: "error", wantOrigin: "loop_detected", wantAudit: "agent.run.failed"},
		{name: "a stored stop comes first", exit: 143, wantStatus: "cancelled", wantOrigin: RoutineStopOrigin, wantAudit: "agent.run.cancelled",
			stop: func(t *testing.T, o *Orchestrator, runID string) {
				if stored, err := o.storeStopRequest(runID, RoutineStopOrigin); err != nil || !stored {
					t.Fatalf("stored=%v err=%v", stored, err)
				}
			}},
		// A stop of the whole agent is known in memory before it reaches the record.
		{name: "an announced stop comes first", exit: 143, wantStatus: "cancelled", wantOrigin: "agent_stop", wantAudit: "agent.run.cancelled",
			stop: func(_ *testing.T, o *Orchestrator, runID string) { o.stopRequests.request(runID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newMemState()
			c := covNewRunContainer(covRunOpts{stream: pollingStream(claudePoll), agentRunning: true})
			var gone atomic.Bool
			inspect := c.inspect
			c.inspect = func(id string) (bool, int, error) {
				if id == "agent-exec" && gone.Load() {
					return false, tc.exit, nil
				}
				return inspect(id)
			}
			o := New(c, state, covQuietLogger())
			audit := &recordingAudit{}
			o.SetAuditLog(audit)
			o.SetDetachedExecMonitoring(time.Millisecond, 20*time.Millisecond)
			req := covRunReq()
			req.RunID = "loop-held-outcome"
			if err := o.RunAgent(t.Context(), req, nil); !errors.Is(err, ErrDetachedStillRunning) {
				t.Fatalf("err=%v", err)
			}
			if tc.stop != nil {
				tc.stop(t, o, req.RunID)
			}
			c.tmuxMu.Lock()
			c.tmuxStopOut = "SENT\nABSENT"
			c.tmuxMu.Unlock()
			gone.Store(true)
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, held := o.detachedHoldRunID(req.AgentID); !held {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the hold never ended")
				}
				time.Sleep(5 * time.Millisecond)
			}
			raw, err := state.Get(t.Context(), "agent_runs", req.RunID)
			if err != nil {
				t.Fatal(err)
			}
			var run RunState
			if err := json.Unmarshal(raw, &run); err != nil {
				t.Fatal(err)
			}
			if run.Status != tc.wantStatus || run.StopOrigin != tc.wantOrigin || !run.StopJournalPending {
				t.Errorf("status=%s origin=%s pending=%v, want %s/%s/true", run.Status, run.StopOrigin, run.StopJournalPending, tc.wantStatus, tc.wantOrigin)
			}
			var actions []string
			for _, a := range audit.snapshot() {
				if a.entityID == req.RunID && a.action != "agent.run.started" {
					actions = append(actions, a.action)
				}
			}
			if len(actions) != 1 || actions[0] != tc.wantAudit {
				t.Errorf("audit=%v, want %s", actions, tc.wantAudit)
			}
		})
	}
}
