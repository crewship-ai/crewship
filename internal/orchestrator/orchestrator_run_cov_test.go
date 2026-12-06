package orchestrator

// Coverage tests for orchestrator_run.go: RunAgentForAssignment,
// SetConversationStore, and the RunAgent branches around the approval gate,
// hooks, prompt assembly (lead/peer/recall/language), memory dirs, the
// sidecar lifecycle (reuse / restart / failure / unknown mode), MCP config
// failure, exit-code mapping, and the response journal tap.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/harbormaster"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runauthority"
	_ "modernc.org/sqlite"
)

// ---- fakes ----

type covGate struct {
	mu  sync.Mutex
	dec ApprovalDecision
	err error
	got []ApprovalCheckInput
}

func (g *covGate) Check(_ context.Context, in ApprovalCheckInput) (ApprovalDecision, error) {
	g.mu.Lock()
	g.got = append(g.got, in)
	g.mu.Unlock()
	return g.dec, g.err
}

type covHooks struct {
	mu      sync.Mutex
	events  []string
	blockOn string
	failOn  string
}

type covHookBlockedError struct{}

func (covHookBlockedError) Error() string     { return "blocked by policy hook" }
func (covHookBlockedError) HookBlocked() bool { return true }

func (h *covHooks) Dispatch(_ context.Context, event string, _ HookEventContext) error {
	h.mu.Lock()
	h.events = append(h.events, event)
	h.mu.Unlock()
	if h.blockOn != "" && event == h.blockOn {
		return covHookBlockedError{}
	}
	if h.failOn != "" && event == h.failOn {
		return errors.New("hook registry offline")
	}
	return nil
}

func (h *covHooks) seen(event string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range h.events {
		if e == event {
			return true
		}
	}
	return false
}

type covJournal struct {
	mu      sync.Mutex
	entries []JournalEntry
}

func (j *covJournal) Emit(_ context.Context, e JournalEntry) (string, error) {
	j.mu.Lock()
	j.entries = append(j.entries, e)
	j.mu.Unlock()
	return "j1", nil
}

func (j *covJournal) byType(typ string) []JournalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []JournalEntry
	for _, e := range j.entries {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

type covRecaller struct {
	out string
	err error
}

func (r *covRecaller) Recall(_ context.Context, _ EpisodicRecallInput) (string, error) {
	return r.out, r.err
}

// covFailSetState wraps memState and fails the FIRST Set call so the
// "failed to persist run state" branch executes while later writes succeed.
type covFailSetState struct {
	*memState
	mu     sync.Mutex
	failed bool
}

func (s *covFailSetState) Set(ctx context.Context, bucket, key string, value []byte) error {
	s.mu.Lock()
	first := !s.failed
	s.failed = true
	s.mu.Unlock()
	if first {
		return errors.New("bbolt unavailable")
	}
	return s.memState.Set(ctx, bucket, key, value)
}

// covRunContainer routes the exec calls RunAgent makes. tmux is reported as
// unavailable so the agent CLI runs via the plain `stdbuf -oL claude ...`
// fallback, which keeps the full argv (incl. --system-prompt) observable.
type covRunOpts struct {
	stream          string // agent stdout
	agentExit       int    // agent exit code
	agentRunning    bool   // ExecInspect "still running"
	agentInspectErr error  // ExecInspect error on the terminal agent-exec inspect
	// agentRunningFlipsAfter, when > 0, reports the exec still running for
	// the first N terminal inspects and terminal (agentExit) afterwards —
	// the detached exec that finally ends while RunAgent is monitoring it
	// (#2626).
	agentRunningFlipsAfter int
	// tmuxAliveOut / tmuxStopOut are the outputs the fake answers for the
	// RunIsAliveAt has-session probe and the StopRunAt kill probe
	// ("PRESENT"/"ABSENT"; "" keeps the historical unparseable empty that
	// both treat as an error).
	tmuxAliveOut string
	tmuxStopOut  string
	health       string // checkSidecar reply ("" → not running)
	sidecarExit  int    // startSidecar health script exit code
	failMCPWrite bool   // fail the .mcp.json write exec
}

func covNewRunContainer(opts covRunOpts) *covContainer {
	c := &covContainer{}
	c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		// The merged preflight script rides stdin (#1646), so routing has to
		// look at both halves of what the exec was asked to do.
		script := covScript(cfg) + "\n" + covStdin(cfg)
		switch {
		case strings.Contains(script, "/bin/kill -TERM"):
			c.tmuxMu.Lock()
			out := c.tmuxStopOut
			c.tmuxMu.Unlock()
			if out == "" {
				out = opts.tmuxStopOut
			}
			return covResult("tmux-stop", out), nil
		case strings.Contains(script, "command -v tmux"):
			c.tmuxMu.Lock()
			out := c.tmuxAliveOut
			c.tmuxMu.Unlock()
			if out == "" {
				out = opts.tmuxAliveOut
			}
			return covResult("tmux-check", out), nil
		case opts.failMCPWrite && strings.Contains(script, ".mcp.json"):
			// A merged script reports a step failure by name rather than by
			// failing the whole exec.
			if strings.Contains(script, preflightStepMarker+preflightStepMCPConfig) {
				return covPreflightFailure(preflightStepMCPConfig), nil
			}
			return nil, errors.New("mcp write refused")
		case strings.Contains(script, "crewship-sidecar --addr"):
			return covResult("sidecar-start", sidecarReadyLine+"\n"), nil
		case strings.Contains(script, "9119/health"):
			return covResult("sidecar-health", opts.health), nil
		case len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf":
			return covResult("agent-exec", opts.stream), nil
		}
		return nil, nil
	}
	c.inspect = func(execID string) (bool, int, error) {
		switch execID {
		case "preflight-fail":
			return false, 1, nil
		case "tmux-stop":
			return false, 0, nil
		case "tmux-check":
			return false, 1, nil // tmux missing → stdbuf fallback
		case "agent-exec":
			if opts.agentInspectErr != nil {
				return false, 0, opts.agentInspectErr
			}
			if opts.agentRunningFlipsAfter > 0 {
				c.agentInspects.Add(1)
				if int(c.agentInspects.Load()) <= opts.agentRunningFlipsAfter {
					return true, 0, nil
				}
				return false, opts.agentExit, nil
			}
			return opts.agentRunning, opts.agentExit, nil
		case "sidecar-start":
			return false, opts.sidecarExit, nil
		}
		return false, 0, nil
	}
	return c
}

// covAgentPrompt extracts the --system-prompt argv value from the agent exec.
func covAgentPrompt(t *testing.T, c *covContainer) string {
	t.Helper()
	for _, call := range c.snapshotCalls() {
		if len(call.Cmd) == 0 || call.Cmd[0] != "stdbuf" {
			continue
		}
		for i, arg := range call.Cmd {
			if arg == "--system-prompt" && i+1 < len(call.Cmd) {
				return call.Cmd[i+1]
			}
		}
	}
	t.Fatal("agent exec with --system-prompt not captured")
	return ""
}

// covAgentUserMessage extracts the positional user message (the argv element
// after the `--` separator) from the agent exec. Per-turn volatile context
// (conversation history, episodic recall, nudges) now rides here rather than in
// --system-prompt, so the system prefix stays cache-stable.
func covAgentUserMessage(t *testing.T, c *covContainer) string {
	t.Helper()
	for _, call := range c.snapshotCalls() {
		if len(call.Cmd) == 0 || call.Cmd[0] != "stdbuf" {
			continue
		}
		for i, arg := range call.Cmd {
			if arg == "--" && i+1 < len(call.Cmd) {
				return call.Cmd[i+1]
			}
		}
	}
	t.Fatal("agent exec with `--` user-message separator not captured")
	return ""
}

func covRunReq() AgentRunRequest {
	return AgentRunRequest{
		AgentID:     "a1",
		AgentSlug:   "cov-agent",
		AgentRole:   "AGENT",
		CrewID:      "crew1",
		WorkspaceID: "ws1",
		ChatID:      "chat1",
		RunID:       covRunID,
		ContainerID: "container-abcdef1234567890",
		CLIAdapter:  "CLAUDE_CODE",
		UserMessage: "please do the thing",
		TimeoutSecs: 5,
	}
}

// covRunID is the run id every covRunRequest carries. Deliberately NOT the
// chat id: the run-state row is keyed by RUN since E0 (two runs of one agent
// share a chat id on three dispatch paths), and using a distinct value here is
// what makes a regression to chat-id keying fail this file rather than pass it.
const covRunID = "run-cov1"

func covRunStatus(t *testing.T, st *memState, runID string) string {
	t.Helper()
	raw, _ := st.Get(context.Background(), "agent_runs", runID)
	if raw == nil {
		t.Fatal("no run state persisted")
	}
	var rs RunState
	if err := json.Unmarshal(raw, &rs); err != nil {
		t.Fatalf("unmarshal run state: %v", err)
	}
	return rs.Status
}

// ---- SetConversationStore / RunAgentForAssignment ----

func TestSetConversationStore_StoresPointer(t *testing.T) {
	t.Parallel()
	o := New(nil, nil, covQuietLogger())
	store := &conversation.Store{}
	o.SetConversationStore(store)
	if o.convStore != store {
		t.Error("conversation store was not stored")
	}
}

func TestRunAgentForAssignment_PropagatesRunAgent(t *testing.T) {
	t.Parallel()
	o := New(nil, newMemState(), covQuietLogger())
	o.StopAccepting()
	err := o.RunAgentForAssignment(context.Background(), covRunReq(), nil)
	if err == nil || !strings.Contains(err.Error(), "not accepting") {
		t.Fatalf("expected not-accepting error via RunAgent, got %v", err)
	}
}

func TestRunAgentForAssignment_SuccessfulRun(t *testing.T) {
	t.Parallel()
	c := covNewRunContainer(covRunOpts{stream: "{}\n"})
	st := newMemState()
	o := New(c, st, covQuietLogger())
	if err := o.RunAgentForAssignment(context.Background(), covRunReq(), nil); err != nil {
		t.Fatalf("RunAgentForAssignment: %v", err)
	}
	if got := covRunStatus(t, st, covRunID); got != "completed" {
		t.Errorf("run status = %q, want completed", got)
	}
}

// ---- approval gate ----

func TestRunAgent_ApprovalGateError(t *testing.T) {
	t.Parallel()
	o := New(covNewRunContainer(covRunOpts{}), newMemState(), covQuietLogger())
	o.SetApprovalGate(&covGate{err: errors.New("gate db down")})
	err := o.RunAgent(context.Background(), covRunReq(), nil)
	if err == nil || !strings.Contains(err.Error(), "approval gate") {
		t.Fatalf("expected approval gate error, got %v", err)
	}
}

func TestRunAgent_ApprovalDeniedFiresHookAndAborts(t *testing.T) {
	t.Parallel()
	o := New(covNewRunContainer(covRunOpts{}), newMemState(), covQuietLogger())
	gate := &covGate{dec: ApprovalDecision{Required: true, Denied: true, Reason: "matched deny rule", RequestID: "rq1"}}
	hooks := &covHooks{}
	o.SetApprovalGate(gate)
	o.SetHooksDispatcher(hooks)

	req := covRunReq()
	req.ApprovalMode = "sync"
	err := o.RunAgent(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "run denied by approval") {
		t.Fatalf("expected denial, got %v", err)
	}
	if !hooks.seen("on_approval_requested") {
		t.Error("on_approval_requested hook must fire for gated decisions")
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if len(gate.got) != 1 || gate.got[0].Mode != "sync" || gate.got[0].Tool != "agent_run" {
		t.Errorf("gate input wrong: %+v", gate.got)
	}
}

func TestRunAgent_ApprovalPendingAborts(t *testing.T) {
	t.Parallel()
	o := New(covNewRunContainer(covRunOpts{}), newMemState(), covQuietLogger())
	o.SetApprovalGate(&covGate{dec: ApprovalDecision{Required: true, Pending: true, RequestID: "rq2", Reason: "needs human"}})
	req := covRunReq()
	req.ApprovalMode = "async"
	err := o.RunAgent(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "requires approval") || !strings.Contains(err.Error(), "rq2") {
		t.Fatalf("expected pending-approval error with request id, got %v", err)
	}
}

func TestRunAgent_ApprovalRequiredButApprovedProceeds(t *testing.T) {
	t.Parallel()
	st := newMemState()
	o := New(covNewRunContainer(covRunOpts{stream: "{}\n"}), st, covQuietLogger())
	hooks := &covHooks{}
	o.SetApprovalGate(&covGate{dec: ApprovalDecision{Required: true, Approved: true}})
	o.SetHooksDispatcher(hooks)
	if err := o.RunAgent(context.Background(), covRunReq(), nil); err != nil {
		t.Fatalf("approved run must proceed: %v", err)
	}
	if !hooks.seen("on_approval_requested") || !hooks.seen("pre_agent_start") || !hooks.seen("post_agent_stop") {
		t.Errorf("hook sequence incomplete: %v", hooks.events)
	}
	if got := covRunStatus(t, st, covRunID); got != "completed" {
		t.Errorf("run status = %q, want completed", got)
	}
}

// TestRunAgent_ApprovalGateScrubsAndBoundsUserPrompt is the regression test
// for #2228: the approval-gate input used to carry
// truncateStr(req.UserMessage, 500) verbatim, unscrubbed, into
// approvals_queue.payload — weaker than the scrubbed 240-char preview
// chat.user_message keeps one table over. A registered credential value
// pasted into agent chat must not reach the gate input in the clear, in
// EITHER of its two carriers: Args (which harbormaster also hashes into the
// reward fingerprint, see the sibling #2234 test below) and Review (the
// human-facing context introduced to fix #2234 without re-widening #2228).
func TestRunAgent_ApprovalGateScrubsAndBoundsUserPrompt(t *testing.T) {
	t.Parallel()
	gate := &covGate{dec: ApprovalDecision{Approved: true}}
	o := New(covNewRunContainer(covRunOpts{stream: "{}\n"}), newMemState(), covQuietLogger())
	o.SetApprovalGate(gate)

	const secret = "crewship-guard-approval-secret-4f8c1a9d"
	req := covRunReq()
	req.Credentials = []Credential{{ID: "c1", EnvVarName: "SOME_TOKEN", PlainValue: secret, Type: "API_KEY"}}
	// The secret sits at the very front, well inside both the old 500-char
	// cap and the new 240-char one, so neither cap is what would hide it.
	req.UserMessage = secret + " " + strings.Repeat("deploy the thing please ", 40)

	if err := o.RunAgent(context.Background(), req, nil); err != nil {
		t.Fatalf("RunAgent: %v", err)
	}

	gate.mu.Lock()
	defer gate.mu.Unlock()
	if len(gate.got) != 1 {
		t.Fatalf("want 1 gate check, got %d", len(gate.got))
	}
	in := gate.got[0]

	blob, err := json.Marshal(struct {
		Args   map[string]any
		Review map[string]any
	}{in.Args, in.Review})
	if err != nil {
		t.Fatalf("marshal gate input: %v", err)
	}
	if strings.Contains(string(blob), secret) {
		t.Fatalf("registered secret reached the approval-gate input: %s", blob)
	}

	// The human-facing preview must still be bounded — to the journal
	// path's cap, not the old, wider one. truncateStr appends a one-rune
	// ellipsis on top of the cap, so a truncated preview is
	// journalUserMessageMaxChars+1 runes.
	preview, _ := in.Review["user_prompt"].(string)
	if n := len([]rune(preview)); n > journalUserMessageMaxChars+1 {
		t.Errorf("review user_prompt = %d runes, want <= %d (journalUserMessageMaxChars+1)", n, journalUserMessageMaxChars+1)
	}
	if preview == "" {
		t.Error("review user_prompt is empty — a human deciding this approval has no context at all")
	}
}

// TestRunAgent_ApprovalGateReviewOmittedWhenNoUserMessage guards against a
// regression review caught in #2250: journalUserMessage(req) was hoisted out
// of the `if req.UserMessage != ""` guard, so the gate's Review map was built
// unconditionally. For a run with no UserMessage that produced a non-nil,
// non-empty map — {"user_prompt": "", "user_prompt_truncated": false} — which
// harbormaster.Gate's `len(in.Review) > 0` check (gate.go) can't distinguish
// from real content, so every enqueued approvals_queue row picked up a
// meaningless "review" key even when nothing was scrubbed. Review must be
// empty/nil when there is no user message, and still carry the preview when
// there is one.
func TestRunAgent_ApprovalGateReviewOmittedWhenNoUserMessage(t *testing.T) {
	t.Parallel()

	t.Run("empty UserMessage produces no Review", func(t *testing.T) {
		t.Parallel()
		gate := &covGate{dec: ApprovalDecision{Approved: true}}
		o := New(covNewRunContainer(covRunOpts{stream: "{}\n"}), newMemState(), covQuietLogger())
		o.SetApprovalGate(gate)

		req := covRunReq()
		req.UserMessage = ""

		if err := o.RunAgent(context.Background(), req, nil); err != nil {
			t.Fatalf("RunAgent: %v", err)
		}

		gate.mu.Lock()
		defer gate.mu.Unlock()
		if len(gate.got) != 1 {
			t.Fatalf("want 1 gate check, got %d", len(gate.got))
		}
		if len(gate.got[0].Review) != 0 {
			t.Errorf("Review = %#v, want empty/nil for a run with no UserMessage — harbormaster.Gate's len(in.Review) > 0 check would still stamp a meaningless review key on the enqueued payload", gate.got[0].Review)
		}
	})

	t.Run("non-empty UserMessage still produces Review", func(t *testing.T) {
		t.Parallel()
		gate := &covGate{dec: ApprovalDecision{Approved: true}}
		o := New(covNewRunContainer(covRunOpts{stream: "{}\n"}), newMemState(), covQuietLogger())
		o.SetApprovalGate(gate)

		req := covRunReq() // UserMessage: "please do the thing"

		if err := o.RunAgent(context.Background(), req, nil); err != nil {
			t.Fatalf("RunAgent: %v", err)
		}

		gate.mu.Lock()
		defer gate.mu.Unlock()
		if len(gate.got) != 1 {
			t.Fatalf("want 1 gate check, got %d", len(gate.got))
		}
		if len(gate.got[0].Review) == 0 {
			t.Fatal("Review is empty for a run that has a UserMessage")
		}
		preview, _ := gate.got[0].Review["user_prompt"].(string)
		if preview == "" {
			t.Error(`Review["user_prompt"] is empty for a run that has a UserMessage`)
		}
	})
}

// openRewardTestDB gives AdjustMode/RecordOutcome somewhere to read and
// write: just the gate_reward_history table, matching the schema
// internal/harbormaster's own tests create (approvals_queue is not needed —
// neither function touches it).
func openRewardTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE gate_reward_history (
			id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL,
			tool_name TEXT NOT NULL, args_hash TEXT NOT NULL,
			outcome TEXT NOT NULL, decided_by TEXT,
			decided_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			request_id TEXT);`); err != nil {
		t.Fatalf("create gate_reward_history: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestRunAgent_ApprovalGateCohortMergesAcrossPrompts is the regression test
// for #2234: before the fix, the gate's Args carried the user's message, so
// harbormaster.HashArgs — which sorts and hashes every key AND value —
// produced a different fingerprint for every differently-worded run of the
// same agent. Reward history could never accumulate past one row per
// cohort, so AdjustMode's quorum (RewardHistorySize/2) was unreachable and
// gate auto-tuning silently could not learn anything for agent_run.
//
// This drives two real RunAgent calls with different wording, captures the
// Args the real call site produces for each, and proves both that they
// fingerprint into the same cohort AND that the merged cohort can actually
// clear the quorum bar and flip the gate mode — not just that the hashes
// happen to match.
func TestRunAgent_ApprovalGateCohortMergesAcrossPrompts(t *testing.T) {
	t.Parallel()
	gate := &covGate{dec: ApprovalDecision{Approved: true}}
	o := New(covNewRunContainer(covRunOpts{stream: "{}\n"}), newMemState(), covQuietLogger())
	o.SetApprovalGate(gate)

	req1 := covRunReq()
	req1.UserMessage = "deploy the api"
	if err := o.RunAgent(context.Background(), req1, nil); err != nil {
		t.Fatalf("RunAgent (1): %v", err)
	}
	req2 := covRunReq()
	req2.UserMessage = "deploy the api again, this time with the extra flags we discussed yesterday"
	if err := o.RunAgent(context.Background(), req2, nil); err != nil {
		t.Fatalf("RunAgent (2): %v", err)
	}

	gate.mu.Lock()
	if len(gate.got) != 2 {
		gate.mu.Unlock()
		t.Fatalf("want 2 gate checks, got %d", len(gate.got))
	}
	args1, args2 := gate.got[0].Args, gate.got[1].Args
	gate.mu.Unlock()

	hash1, hash2 := harbormaster.HashArgs(args1), harbormaster.HashArgs(args2)
	if hash1 != hash2 {
		t.Fatalf("differently-worded runs of the same agent hashed into different cohorts (%s vs %s) — "+
			"args1=%v args2=%v", hash1, hash2, args1, args2)
	}

	// Seed a quorum of approvals under the FIRST run's args, then look the
	// cohort up under the SECOND run's args (as a live gate check would).
	// If the fix didn't stick, the seeded rows and the lookup would sit
	// under different hashes and AdjustMode would see nothing.
	db := openRewardTestDB(t)
	ctx := context.Background()
	for i := 0; i < harbormaster.RewardHistorySize/2; i++ {
		if err := harbormaster.RecordOutcome(ctx, db, "ws1", "agent_run", args1,
			harbormaster.OutcomeApproved, "alice", fmt.Sprintf("req_%d", i)); err != nil {
			t.Fatalf("seed reward history: %v", err)
		}
	}
	adjusted, reason, err := harbormaster.AdjustMode(ctx, db, "ws1", "agent_run", args2, harbormaster.ModeSync)
	if err != nil {
		t.Fatalf("AdjustMode: %v", err)
	}
	if adjusted != harbormaster.ModeAsync {
		t.Fatalf("quorum reached seeding under run 1's args did not carry over to run 2's lookup: "+
			"adjusted=%v reason=%q", adjusted, reason)
	}
}

func TestRunAgent_PreAgentStartHookBlocks(t *testing.T) {
	t.Parallel()
	o := New(covNewRunContainer(covRunOpts{}), newMemState(), covQuietLogger())
	o.SetHooksDispatcher(&covHooks{blockOn: "pre_agent_start"})
	err := o.RunAgent(context.Background(), covRunReq(), nil)
	if err == nil || !strings.Contains(err.Error(), "pre_agent_start hook blocked") {
		t.Fatalf("expected hook block, got %v", err)
	}
}

func TestRunAgent_PreAgentStartDispatchFailureIsNotReportedAsBlock(t *testing.T) {
	t.Parallel()
	o := New(covNewRunContainer(covRunOpts{}), newMemState(), covQuietLogger())
	o.SetHooksDispatcher(&covHooks{failOn: "pre_agent_start"})
	err := o.RunAgent(context.Background(), covRunReq(), nil)
	if err == nil || !strings.Contains(err.Error(), "pre_agent_start hook dispatch failed") {
		t.Fatalf("expected honest dispatch failure, got %v", err)
	}
	if strings.Contains(err.Error(), "hook blocked") {
		t.Fatalf("infrastructure error was mislabeled as a policy block: %v", err)
	}
}

// ---- journal + state branches ----

// Was TestRunAgent_LongUserMessageJournalTruncation, which asserted the summary
// ended in an ellipsis because a long message was clipped into it. #2229 stopped
// putting the message in the summary at all, so there is nothing left to clip:
// the ellipsis assertion is inverted rather than dropped, because an ellipsis
// reappearing here would mean message text had found its way back in.
func TestRunAgent_LongUserMessageJournalsLengthNotText(t *testing.T) {
	t.Parallel()
	j := &covJournal{}
	o := New(covNewRunContainer(covRunOpts{stream: "{}\n"}), newMemState(), covQuietLogger())
	o.SetJournal(j)
	req := covRunReq()
	req.UserMessage = strings.Repeat("u", 300)
	if err := o.RunAgent(context.Background(), req, nil); err != nil {
		t.Fatalf("RunAgent: %v", err)
	}
	msgs := j.byType("chat.user_message")
	if len(msgs) != 1 {
		t.Fatalf("want 1 chat.user_message entry, got %d", len(msgs))
	}
	if strings.Contains(msgs[0].Summary, "…") {
		t.Errorf("summary carries a truncation ellipsis, which means it carries clipped message text: %q", msgs[0].Summary)
	}
	if want := "user → " + req.AgentSlug + ": 300 characters"; msgs[0].Summary != want {
		t.Errorf("summary = %q, want %q", msgs[0].Summary, want)
	}
	if msgs[0].Payload["length_chars"] != 300 {
		t.Errorf("payload length_chars = %v, want 300", msgs[0].Payload["length_chars"])
	}
}

func TestRunAgent_StateSetFailureIsNonFatal(t *testing.T) {
	t.Parallel()
	st := &covFailSetState{memState: newMemState()}
	o := New(covNewRunContainer(covRunOpts{stream: "{}\n"}), st, covQuietLogger())
	if err := o.RunAgent(context.Background(), covRunReq(), nil); err != nil {
		t.Fatalf("run-state persistence failure must not abort: %v", err)
	}
}

func TestRunAgent_InvalidSlugRejected(t *testing.T) {
	t.Parallel()
	o := New(covNewRunContainer(covRunOpts{}), newMemState(), covQuietLogger())
	req := covRunReq()
	req.AgentSlug = "../escape"
	err := o.RunAgent(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid agent slug") {
		t.Fatalf("expected slug rejection, got %v", err)
	}
}

// ---- prompt assembly ----

func TestRunAgent_PromptAssembly(t *testing.T) {
	t.Parallel()
	members := []CrewMember{{ID: "m1", Name: "Eva", Slug: "eva", RoleTitle: "Researcher", ChatID: "c-eva"}}

	t.Run("lead context", func(t *testing.T) {
		t.Parallel()
		c := covNewRunContainer(covRunOpts{stream: "{}\n"})
		o := New(c, newMemState(), covQuietLogger())
		req := covRunReq()
		req.AgentRole = "LEAD"
		req.CrewMembers = members
		req.SkipSidecar = true
		if err := o.RunAgent(context.Background(), req, nil); err != nil {
			t.Fatalf("RunAgent: %v", err)
		}
		prompt := covAgentPrompt(t, c)
		if !strings.Contains(prompt, "[CREW CONTEXT]") {
			t.Error("LEAD prompt must contain [CREW CONTEXT]")
		}
		if strings.Contains(prompt, "[PEER COMMUNICATION]") {
			t.Error("LEAD prompt must not contain peer block")
		}
	})

	t.Run("peer context and language", func(t *testing.T) {
		t.Parallel()
		c := covNewRunContainer(covRunOpts{stream: "{}\n"})
		o := New(c, newMemState(), covQuietLogger())
		req := covRunReq()
		req.CrewMembers = members
		req.PreferredLanguage = "Czech"
		if err := o.RunAgent(context.Background(), req, nil); err != nil {
			t.Fatalf("RunAgent: %v", err)
		}
		prompt := covAgentPrompt(t, c)
		if !strings.Contains(prompt, "[PEER COMMUNICATION]") {
			t.Error("agent prompt must contain [PEER COMMUNICATION]")
		}
		if !strings.Contains(prompt, "[LANGUAGE]") || !strings.Contains(prompt, "Czech") {
			t.Error("prompt must carry the preferred-language block")
		}
	})

	t.Run("episodic recall injected", func(t *testing.T) {
		t.Parallel()
		c := covNewRunContainer(covRunOpts{stream: "{}\n"})
		o := New(c, newMemState(), covQuietLogger())
		o.SetEpisodicRecall(&covRecaller{out: "[EPISODIC RECALL]\npast incident notes"})
		if err := o.RunAgent(context.Background(), covRunReq(), nil); err != nil {
			t.Fatalf("RunAgent: %v", err)
		}
		// Recall is per-turn dynamic → it now rides in the user message's
		// [SESSION CONTEXT], NOT the cache-stable --system-prompt.
		userMsg := covAgentUserMessage(t, c)
		if !strings.Contains(userMsg, "past incident notes") {
			t.Error("recall output must be delivered in the user message")
		}
		if !strings.Contains(userMsg, sessionContextOpen) {
			t.Error("recall must be wrapped in the [SESSION CONTEXT] block")
		}
		if sysPrompt := covAgentPrompt(t, c); strings.Contains(sysPrompt, "past incident notes") {
			t.Error("recall must NOT be in --system-prompt — that breaks the cache prefix")
		}
	})

	t.Run("nudge and cost routed to user turn", func(t *testing.T) {
		t.Parallel()
		c := covNewRunContainer(covRunOpts{stream: "{}\n"})
		o := New(c, newMemState(), covQuietLogger())
		// highMetrics forces both blocks: journal backlog past nudgeThreshold
		// and non-zero 24h spend (defined in session_context_test.go).
		o.SetMemoryMetrics(highMetrics{})
		req := covRunReq()
		req.MemoryEnabled = true
		if err := o.RunAgent(context.Background(), req, nil); err != nil {
			t.Fatalf("RunAgent: %v", err)
		}
		userMsg := covAgentUserMessage(t, c)
		sysPrompt := covAgentPrompt(t, c)
		// The whole point of the cache-prefix fix: these dynamic blocks ride in
		// the user turn's [SESSION CONTEXT], never in the cache-stable prefix.
		for _, marker := range []string{"[MEMORY NUDGE]", "[COST AWARENESS]"} {
			if !strings.Contains(userMsg, marker) {
				t.Errorf("user message missing %s", marker)
			}
			if strings.Contains(sysPrompt, marker) {
				t.Errorf("--system-prompt still contains %s — breaks the cache prefix", marker)
			}
		}
		if !strings.Contains(userMsg, sessionContextOpen) {
			t.Error("nudge/cost must be wrapped in the [SESSION CONTEXT] block")
		}
	})

	t.Run("recall failures are non-fatal", func(t *testing.T) {
		t.Parallel()
		for _, recallErr := range []error{
			errors.New("ollama unreachable: dial tcp"),
			errors.New("embedding dimension mismatch"),
		} {
			c := covNewRunContainer(covRunOpts{stream: "{}\n"})
			o := New(c, newMemState(), covQuietLogger())
			o.SetEpisodicRecall(&covRecaller{err: recallErr})
			if err := o.RunAgent(context.Background(), covRunReq(), nil); err != nil {
				t.Fatalf("recall error %v must not abort the run: %v", recallErr, err)
			}
			if prompt := covAgentPrompt(t, c); strings.Contains(prompt, "RECALL") {
				t.Error("failed recall must not inject anything")
			}
		}
	})
}

// ---- memory dirs ----

func TestRunAgent_MemoryEnabledCreatesDirsAndMigrates(t *testing.T) {
	t.Parallel()
	c := covNewRunContainer(covRunOpts{stream: "{}\n"})
	o := New(c, newMemState(), covQuietLogger())
	req := covRunReq()
	req.MemoryEnabled = true
	if err := o.RunAgent(context.Background(), req, nil); err != nil {
		t.Fatalf("RunAgent: %v", err)
	}
	var sawAgentMem, sawCrewMem, sawMigration bool
	// The steps ride the merged preflight script now (#1646), so look at what
	// each exec carried on stdin as well as in its argv.
	for _, script := range c.snapshotScripts() {
		if strings.Contains(script, "mkdir") && strings.Contains(script, "/crew/agents/cov-agent/.memory/daily") {
			sawAgentMem = true
		}
		if strings.Contains(script, "mkdir") && strings.Contains(script, "/crew/shared/.memory/topics") {
			sawCrewMem = true
		}
		if strings.Contains(script, "cp -a") && strings.Contains(script, "/output/cov-agent/.memory") {
			sawMigration = true
		}
	}
	if !sawAgentMem {
		t.Error("agent .memory dirs not created")
	}
	if !sawCrewMem {
		t.Error("crew shared .memory dirs not created (CrewID is set)")
	}
	if !sawMigration {
		t.Error("legacy memory migration script not executed")
	}
}

// ---- sidecar lifecycle ----

func TestRunAgent_UnknownNetworkModeFailsRun(t *testing.T) {
	t.Parallel()
	st := newMemState()
	o := New(covNewRunContainer(covRunOpts{}), st, covQuietLogger())
	o.SetSidecarEnabled(true)
	req := covRunReq()
	req.NetworkMode = "yolo"
	err := o.RunAgent(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "unknown network mode: yolo") {
		t.Fatalf("expected unknown network mode error, got %v", err)
	}
	if got := covRunStatus(t, st, covRunID); got != "error" {
		t.Errorf("run status = %q, want error", got)
	}
}

func TestRunAgent_SidecarReusedInFreeMode(t *testing.T) {
	t.Parallel()
	c := covNewRunContainer(covRunOpts{stream: "{}\n", health: `{"status":"ok","network_mode":"free"}`})
	o := New(c, newMemState(), covQuietLogger())
	o.SetSidecarEnabled(true)
	if err := o.RunAgent(context.Background(), covRunReq(), nil); err != nil {
		t.Fatalf("RunAgent: %v", err)
	}
	// The launch script (including "crewship-sidecar --addr") rides stdin,
	// not argv, so scan the combined Cmd+stdin text snapshotScripts builds.
	for _, script := range c.snapshotScripts() {
		if strings.Contains(script, "crewship-sidecar --addr") {
			t.Fatal("healthy free-mode sidecar must be reused, not restarted")
		}
	}
}

func TestRunAgent_RestrictedModeRestartsSidecarWithDomains(t *testing.T) {
	t.Parallel()
	c := covNewRunContainer(covRunOpts{stream: "{}\n", health: `{"status":"ok","network_mode":"free"}`})
	o := New(c, newMemState(), covQuietLogger())
	o.SetSidecarEnabled(true)
	o.SetIPCConfig("http://gw:9000", "master-secret")

	req := covRunReq()
	req.AgentRole = "LEAD"
	req.CrewMembers = []CrewMember{{ID: "m1", Name: "Eva", Slug: "eva", ChatID: "c-eva"}}
	req.NetworkMode = "restricted"
	req.AllowedDomains = []string{"example.com"}
	req.MCPServers = []MCPServerConfig{{
		Name: "github", Transport: "stdio", Command: "npx",
		Args: []string{"-y", "@modelcontextprotocol/server-github"},
	}}
	if err := o.RunAgent(context.Background(), req, nil); err != nil {
		t.Fatalf("RunAgent: %v", err)
	}

	var sawPkill bool
	var launchScript string
	// The launch script (including "crewship-sidecar --addr") rides stdin,
	// not argv, so scan the combined Cmd+stdin text snapshotScripts builds.
	for _, script := range c.snapshotScripts() {
		if strings.Contains(script, sidecarBinaryPath+" --stop-sidecar") {
			sawPkill = true
		}
		if strings.Contains(script, "crewship-sidecar --addr") {
			launchScript = script
		}
	}
	if !sawPkill {
		t.Error("stale free-mode sidecar must be killed before restricted restart")
	}
	if launchScript == "" {
		t.Fatal("sidecar was never restarted")
	}
	input := covDecodeSidecarInput(t, launchScript)
	np, _ := input["network_policy"].(map[string]any)
	if np["mode"] != "restricted" {
		t.Fatalf("network policy mode = %v", np["mode"])
	}
	domains := fmt.Sprintf("%v", np["allowed_domains"])
	if !strings.Contains(domains, "example.com") || !strings.Contains(domains, "api.github.com") {
		t.Errorf("allowed domains must include explicit + auto MCP domains: %v", domains)
	}
	ipc, _ := input["ipc"].(map[string]any)
	if ipc == nil {
		t.Fatal("LEAD run must carry IPC config")
	}
	if tok, _ := ipc["token"].(string); tok == "" || tok == "master-secret" {
		t.Errorf("IPC token must be a workspace-derived token, never the master: %q", tok)
	}
	cm, _ := input["crew_members"].([]any)
	if len(cm) != 1 || cm[0].(map[string]any)["slug"] != "eva" {
		t.Errorf("crew members not handed to sidecar: %v", input["crew_members"])
	}
}

func TestRunAgent_SidecarStartFailureAborts(t *testing.T) {
	t.Parallel()
	st := newMemState()
	c := covNewRunContainer(covRunOpts{stream: "{}\n", health: "", sidecarExit: 1})
	o := New(c, st, covQuietLogger())
	o.SetSidecarEnabled(true)
	err := o.RunAgent(context.Background(), covRunReq(), nil)
	if err == nil || !strings.Contains(err.Error(), "start sidecar") {
		t.Fatalf("expected sidecar start failure, got %v", err)
	}
	if got := covRunStatus(t, st, covRunID); got != "error" {
		t.Errorf("run status = %q, want error", got)
	}
}

// ---- MCP config failure ----

func TestRunAgent_MCPWriteFailureAbortsWhenMCPConfigured(t *testing.T) {
	t.Parallel()
	st := newMemState()
	c := covNewRunContainer(covRunOpts{stream: "{}\n", failMCPWrite: true})
	o := New(c, st, covQuietLogger())
	req := covRunReq()
	req.CrewMCPConfigJSON = `{"mcpServers":{"x":{"command":"node","args":["s.js"]}}}`
	err := o.RunAgent(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "inject MCP config (CLAUDE_CODE)") {
		t.Fatalf("expected MCP injection failure, got %v", err)
	}
	if got := covRunStatus(t, st, covRunID); got != "error" {
		t.Errorf("run status = %q, want error", got)
	}
}

// ---- exit code mapping ----

func TestRunAgent_ExitCodeMapping(t *testing.T) {
	t.Parallel()

	t.Run("exit 123 explains token problem", func(t *testing.T) {
		t.Parallel()
		st := newMemState()
		o := New(covNewRunContainer(covRunOpts{stream: "{}\n", agentExit: 123}), st, covQuietLogger())
		err := o.RunAgent(context.Background(), covRunReq(), nil)
		if err == nil || !strings.Contains(err.Error(), "missing or invalid CLI token") {
			t.Fatalf("expected token guidance for exit 123, got %v", err)
		}
		if got := covRunStatus(t, st, covRunID); got != "error" {
			t.Errorf("run status = %q, want error", got)
		}
	})

	t.Run("generic non-zero exit", func(t *testing.T) {
		t.Parallel()
		o := New(covNewRunContainer(covRunOpts{stream: "{}\n", agentExit: 5}), newMemState(), covQuietLogger())
		err := o.RunAgent(context.Background(), covRunReq(), nil)
		if err == nil || !strings.Contains(err.Error(), "agent exited with code 5") {
			t.Fatalf("expected generic exit error, got %v", err)
		}
	})

	t.Run("still running keeps status running", func(t *testing.T) {
		t.Parallel()
		st := newMemState()
		j := &covJournal{}
		o := New(covNewRunContainer(covRunOpts{stream: "{}\n", agentRunning: true}), st, covQuietLogger())
		o.SetJournal(j)
		o.SetDetachedExecMonitoring(50*time.Millisecond, 5*time.Millisecond)
		err := o.RunAgent(context.Background(), covRunReq(), nil)
		if err == nil || !errors.Is(err, ErrDetachedStillRunning) {
			t.Fatalf("still-running exec must return ErrDetachedStillRunning (#2626), got: %v", err)
		}
		if got := covRunStatus(t, st, covRunID); got != "running" {
			t.Errorf("run status = %q, want running", got)
		}
	})
}

// ---- exec inspect outcome (the ExecInspect-error fix) ----
//
// Regression coverage for the bug where the terminal
// `o.container.ExecInspect` call's error was discarded: `running` and
// `exitCode` silently kept their zero values, exitCode==0 fell into the
// "completed" branch, and an inspection that could not run was reported as
// a run that SUCCEEDED. The three cases below are the full decision table
// for that call site: a clean exit, a failed exit, and — the one that
// matters — the inspect call itself erroring.
func TestRunAgent_ExecInspectOutcome(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		opts covRunOpts
		// wantStatus is the persisted RunState.Status after the run.
		wantStatus string
		// wantErr, if non-empty, must be a substring of the returned error.
		// Empty means RunAgent must return nil.
		wantErr string
		// wantOutcome, if set, must match the exec.command journal entry's
		// "outcome" payload field (only set on the inspect-error path).
		wantOutcome string
	}{
		{
			// Symptom this prevents: none — this is the control case. A
			// clean inspect (no error) with exit 0 must still read as a
			// normal successful run once the new error-handling branch is
			// in place, so the fix does not regress the common path.
			name:       "inspect succeeds, exit 0 reads as completed",
			opts:       covRunOpts{stream: "{}\n", agentExit: 0},
			wantStatus: "completed",
			wantErr:    "",
		},
		{
			// Symptom this prevents: none — control case for the existing
			// non-zero-exit branch, to pin it down before touching the
			// inspect-error branch right above it in the source.
			name:       "inspect succeeds, non-zero exit reads as error",
			opts:       covRunOpts{stream: "{}\n", agentExit: 7},
			wantStatus: "error",
			wantErr:    "agent exited with code 7",
		},
		{
			// THE case that matters. Before the fix: ExecInspect's error was
			// assigned to `_`, exitCode defaulted to 0, running defaulted to
			// false, and the run below was reported "completed" — a daemon
			// that could not even be asked for the exit code came back
			// looking like a clean success. Assert the opposite: the run
			// must NOT be "completed", must persist a status the caller can
			// see is not success, must return a non-nil error naming the
			// real cause, and the Crow's Nest exec.command entry must say
			// the outcome is unknown rather than reading as a normal pass
			// or fail.
			name:        "inspect errors: outcome must not read as success",
			opts:        covRunOpts{stream: "{}\n", agentInspectErr: errors.New("dial unix docker.sock: connection refused")},
			wantStatus:  "error",
			wantErr:     "exec inspect failed",
			wantOutcome: "unknown",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := newMemState()
			j := &covJournal{}
			o := New(covNewRunContainer(tc.opts), st, covQuietLogger())
			o.SetJournal(j)

			err := o.RunAgent(context.Background(), covRunReq(), nil)

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("RunAgent: unexpected error: %v", err)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("RunAgent error = %v, want substring %q", err, tc.wantErr)
				}
			}

			if got := covRunStatus(t, st, covRunID); got != tc.wantStatus {
				t.Errorf("run status = %q, want %q", got, tc.wantStatus)
			}
			// The one assertion that would have failed before the fix: a
			// run whose outcome could not be determined must never be
			// recorded as "completed".
			if got := covRunStatus(t, st, covRunID); got == "completed" && tc.name == "inspect errors: outcome must not read as success" {
				t.Fatalf("inspect error was reported as a successful run (status=completed) — the exact regression this test guards against")
			}

			if tc.wantOutcome != "" {
				entries := j.byType("exec.command")
				if len(entries) == 0 {
					t.Fatal("expected an exec.command journal entry")
				}
				last := entries[len(entries)-1]
				if last.Severity != "warn" {
					t.Errorf("exec.command severity = %q, want warn", last.Severity)
				}
				if outcome, _ := last.Payload["outcome"].(string); outcome != tc.wantOutcome {
					t.Errorf("exec.command payload[outcome] = %v, want %q", last.Payload["outcome"], tc.wantOutcome)
				}
			}
		})
	}
}

// ---- response journal tap ----

func TestRunAgent_ResponseJournalCapAndToolTap(t *testing.T) {
	t.Parallel()
	bigA := strings.Repeat("a", 8000)
	bigB := strings.Repeat("b", 2000)
	line := func(text string) string {
		b, _ := json.Marshal(map[string]any{
			"type": "stream_event",
			"event": map[string]any{
				"type":  "delta",
				"delta": map[string]any{"type": "text_delta", "text": text},
			},
		})
		return string(b)
	}
	stream := line(bigA) + "\n" + line(bigB) + "\n" +
		`{"type":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}` + "\n"

	j := &covJournal{}
	c := covNewRunContainer(covRunOpts{stream: stream})
	o := New(c, newMemState(), covQuietLogger())
	o.SetJournal(j)

	var events []AgentEvent
	var evMu sync.Mutex
	handler := func(e AgentEvent) {
		evMu.Lock()
		events = append(events, e)
		evMu.Unlock()
	}
	if err := o.RunAgent(context.Background(), covRunReq(), handler); err != nil {
		t.Fatalf("RunAgent: %v", err)
	}

	resp := j.byType("chat.agent_response")
	if len(resp) != 1 {
		t.Fatalf("want 1 chat.agent_response entry, got %d", len(resp))
	}
	if resp[0].Payload["truncated"] != true {
		t.Errorf("response over 8KB must be flagged truncated: %v", resp[0].Payload["truncated"])
	}
	if !strings.HasSuffix(resp[0].Summary, "…") {
		t.Errorf("summary must be capped at 240 chars with ellipsis: len=%d", len(resp[0].Summary))
	}
	content, _ := resp[0].Payload["content"].(string)
	if len(content) != 8192 {
		t.Errorf("captured content must be capped at 8192 bytes, got %d", len(content))
	}

	// The handler still receives the full event flow (text + tool_call).
	evMu.Lock()
	defer evMu.Unlock()
	var sawText, sawTool bool
	for _, e := range events {
		if e.Type == "text" {
			sawText = true
		}
		if e.Type == "tool_call" && e.Content == "Bash" {
			sawTool = true
		}
	}
	if !sawText || !sawTool {
		t.Errorf("handler missed events: text=%v tool=%v", sawText, sawTool)
	}

	// exec.command journal entries must bracket the run (start + end phases).
	execEntries := j.byType("exec.command")
	if len(execEntries) < 2 {
		t.Fatalf("want start+end exec.command entries, got %d", len(execEntries))
	}
	if execEntries[0].Payload["phase"] != "start" {
		t.Errorf("first exec.command phase = %v, want start", execEntries[0].Payload["phase"])
	}
	last := execEntries[len(execEntries)-1]
	if last.Payload["phase"] != "end" || last.Payload["exit_code"] != 0 {
		t.Errorf("closing exec.command wrong: %v", last.Payload)
	}
}

// TestRunAgent_EmptySlugRejectedBeforeSidecarMemoryConfig pins the ordering
// that internal/sidecar/memory_guard.go's fail-closed empty-boot-slug comment
// cites. The sidecar's legacy-route guard refuses when its boot slug is empty;
// the reason that case cannot be reached in production is that
// assembleSystemPrompt validates req.AgentSlug (empty fails validSlugRe) and
// aborts the run BEFORE ensureSidecar builds SidecarMemoryConfig from the same
// field. Moving or dropping that check would start a sidecar whose memory
// config names no agent — so assert not just the error, but that no sidecar
// exec was ever issued.
func TestRunAgent_EmptySlugRejectedBeforeSidecarMemoryConfig(t *testing.T) {
	t.Parallel()
	c := covNewRunContainer(covRunOpts{stream: "{}\n"})
	o := New(c, newMemState(), covQuietLogger())
	o.SetSidecarEnabled(true)
	req := covRunReq()
	req.AgentSlug = ""
	req.MemoryEnabled = true

	err := o.RunAgent(context.Background(), req, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid agent slug") {
		t.Fatalf("expected empty slug rejection, got %v", err)
	}
	// The launch script (including "crewship-sidecar --addr") rides stdin,
	// not argv, so scan the combined Cmd+stdin text snapshotScripts builds.
	for _, script := range c.snapshotScripts() {
		if strings.Contains(script, "crewship-sidecar --addr") {
			t.Fatal("sidecar started with an empty agent slug: the slug check no longer " +
				"precedes SidecarMemoryConfig construction, so memory_guard.go's comment is stale")
		}
	}
}

// A lone non-lead still needs IPC for usage accounting and credential reaping.
func TestRunAgent_SoloAgentCarriesIPC(t *testing.T) {
	t.Parallel()
	c := covNewRunContainer(covRunOpts{stream: "{}\n", health: `{"status":"ok","network_mode":"free"}`})
	o := New(c, newMemState(), covQuietLogger())
	o.SetSidecarEnabled(true)
	o.SetIPCConfig("http://gw:9000", "master-secret")
	req := covRunReq()
	req.AgentRole = "AGENT"
	req.CrewMembers = nil
	req.NetworkMode = "restricted"
	req.AllowedDomains = []string{"api.z.ai"}
	if err := o.RunAgent(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	for _, script := range c.snapshotScripts() {
		if !strings.Contains(script, "crewship-sidecar --addr") {
			continue
		}
		input := covDecodeSidecarInput(t, script)
		ipc, _ := input["ipc"].(map[string]any)
		if ipc == nil {
			t.Fatal("solo agent must carry IPC for usage and credential reaping")
		}
		if ipc["agent_id"] != req.AgentID || ipc["workspace_id"] != req.WorkspaceID {
			t.Fatalf("incorrect IPC scope: %v", ipc)
		}
		token, _ := ipc["token"].(string)
		if token == "" || token == "master-secret" {
			t.Fatal("IPC must use a nonempty scope-bound token")
		}
		return
	}
	t.Fatal("sidecar launch was not captured")
}

func TestRunAgent_RegrantedCredentialRestartsReapedSidecar(t *testing.T) {
	t.Parallel()
	creds := []Credential{{ID: "plan", Type: "PROVIDER_LOGIN", Provider: "ZAI_CODING_PLAN", EnvVarName: "ZAI_CODING_PLAN_API_KEY", PlainValue: "fixture"}}
	fp := sidecarConfigFingerprint("master-secret", creds)
	for _, count := range []int{0, 1} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			health := fmt.Sprintf(`{"status":"ok","network_mode":"free","config_fingerprint":%q,"provider_creds":{"ZAI_CODING_PLAN":%d}}`, fp, count)
			c := covNewRunContainer(covRunOpts{stream: "{}\n", health: health})
			o := New(c, newMemState(), covQuietLogger())
			o.SetSidecarEnabled(true)
			o.SetIPCConfig("http://gw:9000", "master-secret")
			req := covRunReq()
			req.Credentials = creds
			if err := o.RunAgent(context.Background(), req, nil); err != nil {
				t.Fatal(err)
			}
			restarted := false
			for _, script := range c.snapshotScripts() {
				if strings.Contains(script, "crewship-sidecar --addr") {
					restarted = true
				}
			}
			if restarted != (count == 0) {
				t.Fatalf("count=%d restarted=%v", count, restarted)
			}
		})
	}
}

// Requested sync can be auto-tuned to async. The actual decision controls flow.
func TestRunAgent_ActualAsyncReviewProceeds(t *testing.T) {
	t.Parallel()
	st := newMemState()
	container := covNewRunContainer(covRunOpts{stream: "{}\n"})
	o := New(container, st, covQuietLogger())
	gate := &covGate{dec: ApprovalDecision{Required: true, Pending: true, EffectiveMode: "async", RequestID: "review"}}
	o.SetApprovalGate(gate)
	req := covRunReq()
	req.ApprovalMode = "sync"
	if err := o.RunAgent(context.Background(), req, nil); err != nil {
		t.Fatalf("nonblocking review halted execution: %v", err)
	}
	if got := covRunStatus(t, st, covRunID); got != "completed" {
		t.Fatalf("status=%s", got)
	}
	container.mu.Lock()
	effects := 0
	for _, call := range container.calls {
		if len(call.Cmd) > 0 && call.Cmd[0] == "stdbuf" {
			effects++
		}
	}
	container.mu.Unlock()
	if effects != 1 {
		t.Fatalf("paid execution count=%d", effects)
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if len(gate.got) != 1 || gate.got[0].Correlation["run_id"] != covRunID {
		t.Fatalf("expected one gate with actual run identity: %+v", gate.got)
	}
}

func TestApprovalRunCorrelationRequiresHostProvenance(t *testing.T) {
	req := AgentRunRequest{RunID: "run", ChatID: "chat", WorkspaceID: "ws", AgentID: "agent"}
	r := &chataudience.Receipt{ChatID: "chat", WorkspaceID: "ws", AgentID: "agent"}
	for _, tc := range []struct {
		name    string
		receipt *chataudience.Receipt
		trigger string
		visible bool
	}{
		{"bootstrap", nil, "", false}, {"no trigger", r, "", false},
		{"host chat", r, "message", true},
		{"other agent", &chataudience.Receipt{ChatID: "chat", WorkspaceID: "ws", AgentID: "other"}, "message", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := runauthority.WithTriggerMessage(chataudience.WithReceipt(context.Background(), tc.receipt), tc.trigger)
			got := approvalRunCorrelation(ctx, req)
			if got["run_id"] != "run" {
				t.Fatal(got)
			}
			if _, ok := got["chat_id"]; ok != tc.visible {
				t.Fatalf("untrusted correlation: %+v", got)
			}
		})
	}
}
