package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// `chat list --states`, `chat state` and the queue reply matcher behind
// `chat queue` (shapes from agent_chats_rename.go chatResponse,
// chatrunstate.State and internal/ws/chat_queue.go).

func TestChatListCmd_StatesAddsTheStateColumn(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]any{{"id": cardAgentID, "slug": "atlas"}}))
	var sawStates []string
	stub.OnGet("/api/v1/agents/"+cardAgentID+"/chats", func(r *http.Request, _ []byte) (int, []byte, string) {
		sawStates = append(sawStates, r.URL.Query().Get("states"))
		body, _ := json.Marshal([]map[string]any{
			{"id": "c_run", "kind": "direct", "status": "active", "running": true, "pending_ask": false, "pending_approval": false},
			{"id": "c_ask", "kind": "direct", "status": "active", "running": false, "pending_ask": true, "pending_approval": false},
			{"id": "c_held", "kind": "direct", "status": "active", "running": false, "pending_ask": false, "pending_approval": false, "held": "missing_credential"},
			{"id": "c_cut", "kind": "direct", "status": "active", "running": false, "pending_ask": false, "pending_approval": false, "interrupted_at": "2026-12-03T09:00:00Z"},
		})
		return 200, body, "application/json"
	})
	t.Cleanup(func() { _ = chatListCmd.Flags().Set("states", "false") })
	if err := chatListCmd.Flags().Set("states", "true"); err != nil {
		t.Fatal(err)
	}

	out := humanOut(t, func() error { return chatListCmd.RunE(chatListCmd, []string{"atlas"}) })
	for _, want := range []string{"STATE", "running", "needs answer", "held: no credential", "interrupted"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	doc, ok := jsonOut(t, func() error { return chatListCmd.RunE(chatListCmd, []string{"atlas"}) }).([]any)
	if !ok || len(doc) != 4 {
		t.Fatalf("json output = %#v", doc)
	}
	if row := doc[2].(map[string]any); row["held"] != "missing_credential" || row["running"] != false {
		t.Errorf("held row = %#v", row)
	}
	if len(sawStates) != 2 || sawStates[0] != "1" || sawStates[1] != "1" {
		t.Errorf("states query = %q, want 1 on every call", sawStates)
	}
}

func TestChatStateCmd_DescribesAStoppedRun(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/chats/c_abc123/messages", clitest.JSONResponse(200, map[string]any{
		"chat_id": "c_abc123", "messages": []any{}, "revision": 7,
		"run_state": map[string]any{"status": "stopped", "run_id": "run_9", "revision": 7, "partial_saved": true,
			"interrupt_cause": "stopped_by_person", "interrupted_at": "2026-12-03T09:00:00Z", "stopped_by": "user_1"},
	}))

	out := humanOut(t, func() error { return chatStateCmd.RunE(chatStateCmd, []string{"c_abc123"}) })
	for _, want := range []string{"was stopped", "by user user_1", "run_9", "partial answer was saved"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	doc, ok := jsonOut(t, func() error { return chatStateCmd.RunE(chatStateCmd, []string{"c_abc123"}) }).(map[string]any)
	st, _ := doc["run_state"].(map[string]any)
	if !ok || doc["chat_id"] != "c_abc123" || st["interrupt_cause"] != "stopped_by_person" || st["stopped_by"] != "user_1" {
		t.Errorf("json output = %#v", doc)
	}
}

// The run state has no word for a failed run or for a message that never ran;
// "finished" told the person that the work was done.
func TestChatStateCmd_DoesNotCallAFailureFinished(t *testing.T) {
	for name, tc := range map[string]struct {
		state map[string]any
		run   map[string]any
		want  []string
	}{
		"time limit": {
			map[string]any{"status": "completed", "run_id": "run_9", "last_message_id": "m_1"},
			map[string]any{"id": "run_9", "status": "FAILED", "error_message": "The agent exceeded its time limit (1 min)."},
			[]string{"failed", "run_9", "time limit (1 min)"},
		},
		"did not run": {
			map[string]any{"status": "completed", "last_message_id": "notrun-msg_1"},
			nil,
			[]string{"did not run", "crewship chat c_abc123"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub := covSetupCli5(t)
			stub.OnGet("/api/v1/chats/c_abc123/messages", clitest.JSONResponse(200, map[string]any{"chat_id": "c_abc123", "messages": []any{}, "run_state": tc.state}))
			stub.OnGet("/api/v1/runs/run_9", clitest.JSONResponse(200, tc.run))
			out := humanOut(t, func() error { return chatStateCmd.RunE(chatStateCmd, []string{"c_abc123"}) })
			if strings.Contains(out, "finished") {
				t.Errorf("reported as finished: %s", out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q: %s", want, out)
				}
			}
		})
	}
}

func TestDescribeChatRunState_NamesTheCause(t *testing.T) {
	got := describeChatRunState("c_1", &chatRunState{Status: "interrupted", InterruptCause: "server_restart"})
	if !strings.Contains(got, "interrupted: the server restarted") {
		t.Errorf("interrupted = %q", got)
	}
	if got := describeChatRunState("c_1", &chatRunState{Status: "idle"}); !strings.HasPrefix(got, "No agent run") {
		t.Errorf("idle = %q", got)
	}
}

// A turn the server lost track of is never reported as finished: chat state
// names the work item and the commands that show and end it.
func TestDescribeChatRunState_HeldTurnNamesTheWorkItem(t *testing.T) {
	got := describeChatRunState("c_9", &chatRunState{Status: "running", RunID: "run_1", HeldReason: "needs_reconciliation", WorkID: "w_1"})
	for _, want := range []string{"not finished", "run_1", "crewship work get w_1", "can stop it with `crewship chat stop c_9`"} {
		if !strings.Contains(got, want) {
			t.Errorf("held = %q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "finished (") || strings.HasPrefix(got, "The last run finished") {
		t.Errorf("held turn reported as finished: %q", got)
	}
}

func TestDescribeChatRunState_SaysWhatBecameOfTheStop(t *testing.T) {
	held := chatRunState{Status: "running", RunID: "run_1", HeldReason: "needs_reconciliation", WorkID: "w_1", StopState: "refused"}
	if got := describeChatRunState("c_9", &held); !strings.Contains(got, "did not reach the agent") || !strings.Contains(got, "crewship chat stop c_9") || strings.Contains(got, "lost track") {
		t.Errorf("refused = %q", got)
	}
	stopped := chatRunState{Status: "stopped", StopState: "command_may_finish"}
	if got := describeChatRunState("c_9", &stopped); !strings.Contains(got, "was stopped") || !strings.Contains(got, "may still finish") {
		t.Errorf("command may finish = %q", got)
	}
}

func queueFrame(kind, channel string, payload map[string]any) *cli.WSMessage {
	b, _ := json.Marshal(payload)
	return &cli.WSMessage{Type: kind, Channel: channel, Payload: b}
}

func TestAwaitQueueFrame_MatchesTheRightAnswer(t *testing.T) {
	// A list answer is the chat's queue_updated; another chat's is skipped.
	src := newFakeEventSource(io.EOF)
	src.msgs = []*cli.WSMessage{
		queueFrame("queue_updated", "session:other", map[string]any{"chat_id": "other"}),
		queueFrame("queue_updated", "session:c1", map[string]any{"chat_id": "c1", "paused": true}),
	}
	raw, err := awaitQueueFrame(src, "c1", "", time.Second)
	if err != nil || !strings.Contains(string(raw), `"paused":true`) {
		t.Fatalf("list answer = %s, %v", raw, err)
	}

	// An action answer is the queue_action_result with this request id.
	src = newFakeEventSource(io.EOF)
	src.msgs = []*cli.WSMessage{
		queueFrame("queue_updated", "session:c1", map[string]any{"chat_id": "c1"}),
		queueFrame("queue_action_result", "session:c1", map[string]any{"request_id": "other", "ok": true}),
		queueFrame("queue_action_result", "session:c1", map[string]any{"request_id": "r1", "ok": false, "error": "not_author", "item_id": "cq_1"}),
	}
	raw, err = awaitQueueFrame(src, "c1", "r1", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var res chatQueueResult
	_ = json.Unmarshal(raw, &res)
	if res.OK || res.Error != "not_author" {
		t.Fatalf("action answer = %+v", res)
	}
	if msg := queueActionErrorText(res).Error(); !strings.Contains(msg, "only the person who queued") {
		t.Errorf("not_author text = %q", msg)
	}

	// An error frame for the chat ends the wait with its reason.
	src = newFakeEventSource(io.EOF)
	src.msgs = []*cli.WSMessage{queueFrame("error", "session:c1", map[string]any{"message": "access denied"})}
	if _, err = awaitQueueFrame(src, "c1", "r1", time.Second); err == nil || !strings.Contains(err.Error(), "access denied") {
		t.Fatalf("error frame = %v", err)
	}

	// No answer: the wait ends at the timeout.
	src = newFakeEventSource(nil)
	if _, err = awaitQueueFrame(src, "c1", "r1", 20*time.Millisecond); !errors.Is(err, errChatQueueNoAnswer) {
		t.Fatalf("timeout = %v", err)
	}
}

func TestDescribeChatRunStateOfAnAgentThatOutlivedTheServer(t *testing.T) {
	st := chatRunState{Status: "running", RunID: "r_1", WorkID: "w_1", HeldReason: "needs_reconciliation", Survived: "reply_lost"}
	if got := describeChatRunState("c_1", &st); !strings.Contains(got, "still working (run r_1)") || !strings.Contains(got, "reply will be lost") || !strings.Contains(got, "crewship chat stop c_1") {
		t.Fatalf("lost: %s", got)
	}
	st.Survived = "reply_unknown"
	if got := describeChatRunState("c_1", &st); strings.Contains(got, "will be lost") || !strings.Contains(got, "may be incomplete or lost") {
		t.Fatalf("unknown: %s", got)
	}
	st.StopState = "refused"
	if got := describeChatRunState("c_1", &st); strings.Contains(got, "may be incomplete or lost") {
		t.Fatalf("the stop says more: %s", got)
	}
}
