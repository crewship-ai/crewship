package chatbridge

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

// rerunBridge is a bridge whose orchestrator composes context from the same
// store, the way production wires them.
func rerunBridge(t *testing.T, info *ChatInfo) (*Bridge, *conversation.Store, *capResolver) {
	t.Helper()
	dir := t.TempDir()
	logger := slog.Default()
	store := conversation.NewStore(dir, logger)
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(0)}
	orch := orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger)
	orch.SetConversationStore(store)
	resolver := &capResolver{info: info}
	return New(orch, ctr, store, logcollector.NewWriter(dir, logger), resolver, BridgeConfig{}, logger), store, resolver
}

type recorded struct{ events []ws.ChatEvent }

func (r *recorded) fn(e ws.ChatEvent) { r.events = append(r.events, e) }
func (r *recorded) last(kind string) map[string]any {
	for i := len(r.events) - 1; i >= 0; i-- {
		if r.events[i].Type == kind {
			m, _ := r.events[i].Metadata.(map[string]any)
			return m
		}
	}
	return nil
}

func firstTurn(t *testing.T, b *Bridge, chat string) (answerID string, revision *int64) {
	t.Helper()
	var rec recorded
	if err := b.HandleChatMessage(context.Background(), "user-1", chat, "what colour is the zeppelin", rec.fn); err != nil {
		t.Fatalf("first turn: %v", err)
	}
	done := rec.last("done")
	answerID, _ = done["message_id"].(string)
	rev, ok := done["revision"].(int64)
	revision = &rev
	if answerID == "" || !ok || rev == 0 {
		t.Fatalf("done must carry the durable message id and the revision: %+v", done)
	}
	if rec.last(ContextReportEventType) == nil {
		t.Fatal("a chat run must report its composed context")
	}
	return answerID, revision
}

func doRerun(t *testing.T, b *Bridge, chat, content string, req ws.RerunRequest) (*ws.RerunAdmission, *recorded, error) {
	t.Helper()
	var admission *ws.RerunAdmission
	var rec recorded
	r := req
	r.OnAdmit(func(a ws.RerunAdmission) { admission = &a })
	err := b.HandleChatMessage(context.Background(), "user-1", chat, content, rec.fn, ws.ChatMessageOption{Rerun: &r})
	return admission, &rec, err
}

func TestRerun_AnswerAgainReplacesOnlyTheLastAnswer(t *testing.T) {
	b, store, _ := rerunBridge(t, baseInfo())
	const chat = "chat-again"
	answerID, revision := firstTurn(t, b, chat)

	admission, rec, err := doRerun(t, b, chat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answerID, ExpectedRevision: revision})
	if err != nil || admission == nil {
		t.Fatalf("answer again: admission=%v err=%v", admission, err)
	}
	if len(admission.SupersededMessageIDs) != 1 || admission.SupersededMessageIDs[0] != answerID || admission.RunID == "" || admission.Revision <= *revision {
		t.Fatalf("admission = %+v", admission)
	}
	if rec.last("user_message") != nil {
		t.Fatal("answer again must not post the question a second time")
	}
	sup := rec.last(TurnSupersededEventType)
	if sup == nil || sup["by_run_id"] != admission.RunID {
		t.Fatalf("turn_superseded event = %+v", sup)
	}

	live, err := store.ReadTranscript(context.Background(), chat)
	if err != nil || len(live) != 2 || live[0].Role != conversation.RoleUser || live[1].RunID != admission.RunID {
		t.Fatalf("live transcript = %+v, %v", live, err)
	}
	if live[0].ID != admission.TriggerMessageID {
		t.Fatalf("the rerun must answer the saved question %s, trigger %s", live[0].ID, admission.TriggerMessageID)
	}
	meta, _ := live[1].Metadata.(map[string]any)
	if meta == nil || meta["context"] == nil {
		t.Fatalf("saved answer must carry the context report: %+v", live[1].Metadata)
	}
	view, err := store.ReadTranscriptView(context.Background(), chat, true)
	if err != nil || len(view.Messages) != 3 || view.Messages[1].ID != answerID || view.Messages[1].Superseded == nil || view.Messages[1].Superseded.ByRunID != admission.RunID {
		t.Fatalf("versions view = %+v, %v", view.Messages, err)
	}

	// The replaced answer is no longer the last turn.
	if _, _, err = doRerun(t, b, chat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answerID}); !isRefusal(err, ws.RerunNotLastTurn) {
		t.Fatalf("answer again of the older version: %v", err)
	}
	// The run id addresses the turn as well.
	if a, _, err := doRerun(t, b, chat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: admission.RunID}); err != nil || a == nil {
		t.Fatalf("answer again by run id: %v", err)
	}
}

func isRefusal(err error, reason string) bool {
	var refusal *ws.RerunRefusal
	return errors.As(err, &refusal) && refusal.Reason == reason
}

func TestRerun_RefusalsChangeNothing(t *testing.T) {
	b, store, _ := rerunBridge(t, baseInfo())
	const chat = "chat-refuse"
	answerID, revision := firstTurn(t, b, chat)
	user, _ := store.ReadTranscript(context.Background(), chat)
	before, _ := store.Revision(context.Background(), chat)

	cases := map[string]struct {
		req    ws.RerunRequest
		setup  func()
		undo   func()
		reason string
	}{
		"stale revision":      {req: ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answerID, ExpectedRevision: ptr(int64(1))}, reason: ws.RerunConversationChanged},
		"unknown turn":        {req: ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: "msg_nope", ExpectedRevision: revision}, reason: ws.RerunNotLastTurn},
		"question with reply": {req: ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: user[0].ID}, reason: ws.RerunNotLastTurn},
		"edit someone else":   {req: ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: answerID}, reason: ws.RerunNotLastTurn},
		"run active": {req: ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answerID},
			setup: func() { b.tryMarkRunStart(chat) }, undo: func() { b.markRunEnd(chat) }, reason: ws.RerunRunActive},
		"agent busy elsewhere": {req: ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answerID},
			setup: func() { b.AgentRunLock().TryStart("agent-1") }, undo: func() { b.AgentRunLock().End("agent-1") }, reason: ws.RerunAgentBusy},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if c.setup != nil {
				c.setup()
				defer c.undo()
			}
			admission, rec, err := doRerun(t, b, chat, "edited", c.req)
			if !isRefusal(err, c.reason) || admission != nil {
				t.Fatalf("got admission=%v err=%v, want refusal %s", admission, err, c.reason)
			}
			for _, e := range rec.events {
				if e.Type == TurnSupersededEventType || e.Type == "user_message" {
					t.Fatalf("a refused rerun must not announce anything: %+v", e)
				}
			}
			if after, _ := store.Revision(context.Background(), chat); after != before {
				t.Fatalf("refusal changed the transcript: %d -> %d", before, after)
			}
		})
	}

	group := baseInfo()
	group.Visibility = "group"
	g, _, _ := rerunBridge(t, group)
	if _, _, err := doRerun(t, g, chat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answerID}); !isRefusal(err, ws.RerunUnsupportedChat) {
		t.Fatalf("group chat: %v", err)
	}
}

func TestRerun_EditLastSupersedesQuestionAndAnswer(t *testing.T) {
	b, store, _ := rerunBridge(t, baseInfo())
	const chat = "chat-edit"
	answerID, revision := firstTurn(t, b, chat)
	live, _ := store.ReadTranscript(context.Background(), chat)
	questionID := live[0].ID

	admission, rec, err := doRerun(t, b, chat, "what colour is the blimp", ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: questionID, ExpectedRevision: revision})
	if err != nil || admission == nil {
		t.Fatalf("edit: %v", err)
	}
	if strings.Join(admission.SupersededMessageIDs, ",") != questionID+","+answerID || admission.TriggerMessageID == questionID {
		t.Fatalf("admission = %+v", admission)
	}
	echo := rec.last("user_message")
	if echo == nil || echo["edit_of"] != questionID || echo["message_id"] != admission.TriggerMessageID {
		t.Fatalf("user_message echo = %+v", echo)
	}
	live, _ = store.ReadTranscript(context.Background(), chat)
	if len(live) != 2 || live[0].Content != "what colour is the blimp" || live[0].ID != admission.TriggerMessageID {
		t.Fatalf("live transcript = %+v", live)
	}
	if meta, _ := live[0].Metadata.(map[string]any); meta["edit_of"] != questionID {
		t.Fatalf("edited copy metadata = %+v", live[0].Metadata)
	}
	// An older message cannot be edited.
	if _, _, err := doRerun(t, b, chat, "x", ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: questionID}); !isRefusal(err, ws.RerunNotLastTurn) {
		t.Fatalf("edit of a replaced message: %v", err)
	}
}

// An edit whose new message cannot be saved changes nothing: the older
// version is marked only after the new turn is in the transcript, so the
// last question and answer never vanish.
func TestRerun_EditThatCannotBeSavedKeepsTheLastTurn(t *testing.T) {
	b, store, _ := rerunBridge(t, baseInfo())
	const chat = "chat-edit-fail"
	answerID, revision := firstTurn(t, b, chat)
	before, _ := store.ReadTranscript(context.Background(), chat)
	questionID := before[0].ID

	// Larger than the store accepts for one message.
	huge := strings.Repeat("x", 16*1024*1024+1)
	admission, _, err := doRerun(t, b, chat, huge, ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: questionID, ExpectedRevision: revision})
	if err == nil || admission != nil {
		t.Fatalf("an unsaved edit was admitted: %v %+v", err, admission)
	}
	live, _ := store.ReadTranscript(context.Background(), chat)
	if len(live) != 2 || live[0].ID != questionID || live[1].ID != answerID {
		t.Fatalf("live transcript after a failed edit = %+v", live)
	}
}

// Chat v5 B2: a stopped reply is saved with Metadata.interrupted and the
// live view learns its durable id.
func TestStop_SavesPartialReplyAsInterrupted(t *testing.T) {
	resolver := &capResolver{info: baseInfo()}
	ctr := &scriptedContainer{agentOutput: claudeSuccessOutput(0)}
	b := testBridgeWithContainer(t, resolver, ctr)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	var rec recorded
	err := b.HandleChatMessage(ctx, "user-1", "sess-stop", "hi", func(e ws.ChatEvent) {
		if e.Type == "text" {
			cancel(ws.ErrExplicitStopRequested)
		}
		rec.fn(e)
	})
	if !errors.Is(err, ws.ErrRunCancelled) {
		t.Fatalf("stop: %v", err)
	}
	msgs, _ := b.convStore.Read(context.Background(), "sess-stop", 0, 0)
	if len(msgs) != 2 {
		t.Fatalf("messages = %+v", msgs)
	}
	meta, _ := msgs[1].Metadata.(map[string]any)
	if meta[InterruptedMetadataKey] != true || msgs[1].Content == "" {
		t.Fatalf("partial reply must be readable and flagged interrupted: %+v", msgs[1])
	}
	saved := rec.last(MessageSavedEventType)
	if saved == nil || saved["message_id"] != msgs[1].ID || saved[InterruptedMetadataKey] != true || saved["revision"] == nil {
		t.Fatalf("message_saved event = %+v", saved)
	}
	// The stopped reply is the last finished turn: it can be answered again.
	if a, _, err := doRerun(t, b, "sess-stop", "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: msgs[1].ID}); a == nil {
		t.Fatalf("answer again after stop was not admitted: %v", err)
	}
}

func TestContextReportMetadata(t *testing.T) {
	m := contextReportMetadata(orchestrator.ContextReport{HistoryMessages: 4, SummarizedMessages: 12, Summarized: true, HistoryTokens: 900, HistoryBudgetTokens: 18000, PromptTokens: 5000, WindowTokens: 200000, Model: "claude-x", Summary: "secret body", SummaryPersistable: true})
	if m["summarized_messages"] != 12 || m["summary_available"] != true || m["window_tokens"] != 200000 || m["prompt_tokens"] != 5000 {
		t.Fatalf("metadata = %+v", m)
	}
	for _, v := range m {
		if s, ok := v.(string); ok && strings.Contains(s, "secret body") {
			t.Fatal("the summary body never rides on the event")
		}
	}
	if m := contextReportMetadata(orchestrator.ContextReport{Summarized: true, Summary: "x"}); m["summary_available"] != false {
		t.Fatal("a summary under strict privacy is not available")
	}
}

func ptr[T any](v T) *T { return &v }

// B5/V14: the runtime-reported context rides beside the estimate; a repeat
// of the same figure is not streamed again, and the streamed map is not mutated.
func TestWithMeasuredContext(t *testing.T) {
	first := map[string]any{"prompt_tokens": 5000}
	next, changed := withMeasuredContext(first, 9312, "call", false)
	if !changed || next["measured_tokens"] != 9312 || next["measured_scope"] != "call" || next["prompt_tokens"] != 5000 {
		t.Fatalf("merged %v", next)
	}
	if _, ok := first["measured_tokens"]; ok {
		t.Fatalf("original report mutated: %v", first)
	}
	if _, changed = withMeasuredContext(next, 9312, "call", false); changed {
		t.Fatal("same figure reported as a change")
	}
	if again, changed := withMeasuredContext(next, 12000, "call", false); !changed || again["measured_tokens"] != 12000 {
		t.Fatalf("new figure %v", again)
	}
}

// dev3: within a run the measured context never drops. A later call that
// reports less (it did not read the whole conversation) leaves the figure.
func TestWithMeasuredContext_MonotonicWithinRun(t *testing.T) {
	run := map[string]any{"prompt_tokens": 30000}
	full, _ := withMeasuredContext(run, 34000, "call", false)
	if same, changed := withMeasuredContext(full, 4100, "call", false); changed || same["measured_tokens"] != 34000 {
		t.Fatalf("measured context fell to %v", same["measured_tokens"])
	}
	if grown, changed := withMeasuredContext(full, 36000, "call", false); !changed || grown["measured_tokens"] != 36000 {
		t.Fatalf("growth not reported: %v", grown)
	}
	// A new run starts from its own report: its first figure stands.
	if fresh, changed := withMeasuredContext(map[string]any{"prompt_tokens": 31000}, 35000, "call", false); !changed || fresh["measured_tokens"] != 35000 {
		t.Fatalf("new run %v", fresh)
	}
}

// After the runtime compacts the conversation (Claude Code compact_boundary)
// the smaller measured context is real and replaces the larger one.
func TestWithMeasuredContext_DropsAfterCompaction(t *testing.T) {
	full, _ := withMeasuredContext(map[string]any{"prompt_tokens": 30000}, 150000, "call", false)
	compacted, changed := withMeasuredContext(full, 22000, "call", true)
	if !changed || compacted["measured_tokens"] != 22000 {
		t.Fatalf("compacted context not reported: %v", compacted["measured_tokens"])
	}
	if same, changed := withMeasuredContext(compacted, 22000, "call", true); changed || same["measured_tokens"] != 22000 {
		t.Fatalf("same figure after compaction reported as a change: %v", same)
	}
}
