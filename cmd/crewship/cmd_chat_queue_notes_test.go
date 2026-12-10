package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// `chat queue list` reads the server's queue_updated snapshot. These tests
// marshal the server's own QueueState so a field the server adds or renames
// shows up here, and pin the sentences printed under the table.

func TestChatQueueState_ReadsTheServerSnapshot(t *testing.T) {
	at := time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC)
	server := chatbridge.QueueState{
		ChatID: "c1",
		Items: []chatqueue.Item{
			{ID: "cq_1", ChatID: "c1", UserID: "u1", Content: "first", Position: 1, State: chatqueue.StateQueued, CreatedAt: at, ClientMessageID: "cm-1", AgentID: "a1", Authority: `{"secret":true}`},
			{ID: "cq_2", ChatID: "c1", UserID: "u2", Content: "second", Position: 2, State: chatqueue.StatePaused, CreatedAt: at, NotRunReason: chatqueue.NotRunAuthorityRevoked},
		},
		Paused:          true,
		CredentialWaits: []chatqueue.Wait{{ChatID: "c1", MessageID: "m9", UserID: "u1", AgentID: "a1", Provider: "anthropic", State: "waiting", CreatedAt: at}},
		HeldReason:      "model_credential_missing",
	}
	raw, err := json.Marshal(server)
	if err != nil {
		t.Fatal(err)
	}
	var q chatQueueState
	if err := json.Unmarshal(raw, &q); err != nil {
		t.Fatal(err)
	}
	if q.HeldReason != "model_credential_missing" || !q.Paused || len(q.Items) != 2 || len(q.CredentialWaits) != 1 {
		t.Fatalf("snapshot = %+v", q)
	}
	if it := q.Items[0]; it.ClientMessageID != "cm-1" || it.State != "queued" || it.Position != 1 || it.CreatedAt == "" {
		t.Errorf("item 0 = %+v", it)
	}
	if q.Items[1].NotRunReason != "authority_revoked" {
		t.Errorf("item 1 not_run_reason = %q", q.Items[1].NotRunReason)
	}
	if w := q.CredentialWaits[0]; w.AgentID != "a1" || w.UserID != "u1" || w.Provider != "anthropic" {
		t.Errorf("wait = %+v", w)
	}

	// --format json re-emits what the server sent, held_reason included,
	// and never anything the server keeps private.
	out, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"held_reason":"model_credential_missing"`, `"client_message_id":"cm-1"`, `"not_run_reason":"authority_revoked"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("json output lacks %s: %s", want, out)
		}
	}
	if strings.Contains(string(out), "secret") {
		t.Errorf("json output leaks the authority receipt: %s", out)
	}
}

func TestChatQueueNotes_ExplainsHeldPausedAndWaitingMessages(t *testing.T) {
	q := chatQueueState{
		ChatID:     "c1",
		Paused:     true,
		HeldReason: "model_credential_missing",
		Items: []chatQueueItem{
			{ID: "cq_1", State: "queued"},
			{ID: "cq_2", State: "paused", NotRunReason: "author_busy"},
			{ID: "cq_3", State: "paused", NotRunReason: "future_reason\x1b[31m"},
		},
		CredentialWaits: []chatQueueWait{{MessageID: "m9", State: "waiting"}},
	}
	got := strings.Join(chatQueueNotes(q), "\n")
	for _, want := range []string{
		"Queued messages are held: they run after the chat's message that waits for a model credential.",
		"Message cq_2 did not start: its author's previous message was still running.",
		"Message cq_3 did not start: future_reason",
		"The queue is paused. Run `crewship chat queue send-now c1 <id>` to continue.",
		"Message m9 waits for a model credential (waiting); it runs once one is added.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("notes lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") {
		t.Errorf("notes print a control character: %q", got)
	}
	if strings.Contains(got, "cq_1") {
		t.Errorf("a plain queued item gets a note: %s", got)
	}

	// An unknown held reason is still named, not dropped.
	if notes := chatQueueNotes(chatQueueState{ChatID: "c1", HeldReason: "agent_busy"}); len(notes) != 1 || !strings.Contains(notes[0], "agent_busy") {
		t.Errorf("unknown held reason notes = %v", notes)
	}
	// An idle, empty queue has nothing to say.
	if notes := chatQueueNotes(chatQueueState{ChatID: "c1"}); len(notes) != 0 {
		t.Errorf("empty queue notes = %v", notes)
	}
}

func TestChatQueueCmd_CancelIsRemove(t *testing.T) {
	for _, name := range []string{"remove", "rm", "delete", "cancel"} {
		cmd, _, err := chatQueueCmd.Find([]string{name, "c1", "cq_1"})
		if err != nil || cmd != chatQueueRemoveCmd {
			t.Errorf("chat queue %s resolves to %v, %v; want remove", name, cmd, err)
		}
	}
	if err := chatQueueRemoveCmd.Args(chatQueueRemoveCmd, []string{"c1"}); err == nil {
		t.Error("chat queue cancel accepts a missing item id")
	}
}
