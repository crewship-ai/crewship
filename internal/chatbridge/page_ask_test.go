package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/ws"
)

type pageAskStub struct {
	pageResolverStub
	askErr   error
	version  int64
	recorded []string
}

func (s *pageAskStub) ResolvePageAsk(context.Context, *chataudience.Receipt, string, int64) (PageChatContext, error) {
	return PageChatContext{PageID: "page-1", Slug: "mine", Name: "Mine", Version: s.version}, s.askErr
}

func (s *pageAskStub) RecordPageAsk(_ context.Context, _ *chataudience.Receipt, message, page string, version int64) error {
	s.recorded = append(s.recorded, fmt.Sprintf("%s/%s@%d", message, page, version))
	return nil
}

func TestResolvePageContextFallsBackToThePersonsOwnAccess(t *testing.T) {
	private := &ChatInfo{WorkspaceID: "ws-1", AgentID: "a", Visibility: "private", HumanAuthority: &chataudience.Receipt{UserID: "user-1"}}
	for _, tc := range []struct {
		name            string
		grantErr, askEr error
		info            *ChatInfo
		ask             bool
		asked, refused  bool
	}{
		{name: "the agent's own grant", info: private},
		{name: "the person's access", grantErr: ErrPageChatAccess, info: private, asked: true},
		{name: "a question with the agent's own grant", info: private, ask: true, asked: true},
		{name: "a question in a group chat", info: &ChatInfo{Visibility: "group", HumanAuthority: private.HumanAuthority}, ask: true, refused: true},
		{name: "neither", grantErr: ErrPageChatAccess, askEr: ErrPageChatAccess, info: private, refused: true},
		{name: "a server error is not a fallback", grantErr: errors.New("db"), info: private, refused: true},
		{name: "a group chat", grantErr: ErrPageChatAccess, info: &ChatInfo{Visibility: "group", HumanAuthority: private.HumanAuthority}, refused: true},
		{name: "no human authority", grantErr: ErrPageChatAccess, info: &ChatInfo{Visibility: "private"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &Bridge{pageContextResolver: &pageAskStub{pageResolverStub: pageResolverStub{err: tc.grantErr}, askErr: tc.askEr}}
			page, err := b.resolvePageContext(t.Context(), tc.info, "user-1", pageRequest{slug: "mine", ask: tc.ask})
			asked := page.Mode == PageModeAsk
			if asked != tc.asked || (err != nil) != tc.refused {
				t.Fatalf("asked %v err %v", asked, err)
			}
		})
	}
}

// The stored message is bound to its Page only when the person's access is
// what admitted it, and the refused question reaches nobody.
func TestPageQuestionIsRecordedForItsMessage(t *testing.T) {
	for _, own := range []bool{true, false} {
		b, _, _ := nativeInstructionBridge(t)
		stub := &pageAskStub{pageResolverStub: pageResolverStub{page: PageChatContext{PageID: "page-1", Slug: "mine", Name: "Mine"}}}
		if own {
			stub.err = ErrPageChatAccess
		}
		b.SetPageChatContextResolver(stub)
		info, err := b.resolver.(HumanChatResolver).ResolveHumanChat(t.Context(), "user-1", "chat-1")
		if err != nil {
			t.Fatal(err)
		}
		if info.HumanAuthority == nil {
			info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: "chat-1"}
		}
		opt := ws.ChatMessageOption{Metadata: map[string]any{"page_context": map[string]any{"slug": "mine"}}}
		_ = b.HandleChatMessage(t.Context(), "user-1", "chat-1", "What is this?", func(ws.ChatEvent) {}, opt)
		messages, err := b.convStore.Read(t.Context(), "chat-1", 0, 0)
		if err != nil || len(messages) == 0 {
			t.Fatalf("own=%v: the question was not saved: %v", own, err)
		}
		want := []string(nil)
		if own {
			want = []string{messages[0].ID + "/page-1@0"}
		}
		if !reflect.DeepEqual(stub.recorded, want) {
			t.Fatalf("own=%v: recorded %v, want %v", own, stub.recorded, want)
		}
	}
}

func TestRequestedPageReadsAQuestion(t *testing.T) {
	read := func(raw map[string]any) (pageRequest, error) {
		page, _, err := requestedPage(map[string]any{"page_context": raw})
		return page, err
	}
	if got, err := read(map[string]any{"slug": "mine", "mode": "ask", "version": float64(3)}); err != nil || got != (pageRequest{slug: "mine", ask: true, version: 3}) {
		t.Fatalf("%+v %v", got, err)
	}
	for _, raw := range []map[string]any{
		{"slug": "mine", "version": float64(3)}, {"slug": "mine", "mode": "edit"}, {"slug": "mine", "mode": "ask", "version": 1.5},
		{"slug": "mine", "mode": "ask", "version": float64(0)}, {"slug": "mine", "mode": "ask", "version": "3"}, {"mode": "ask"},
	} {
		if _, err := read(raw); !errors.Is(err, ErrPageChatAccess) {
			t.Errorf("%v: %v", raw, err)
		}
	}
}

// A repeated question is bound again to the same message and version, and an
// edited one stays a question about that version.
func TestPageQuestionStaysOneWhenRepeated(t *testing.T) {
	info := baseInfo()
	info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: "chat-q"}
	b, store, _ := rerunBridge(t, info)
	stub := &pageAskStub{version: 3}
	b.SetPageChatContextResolver(stub)
	const chat = "chat-q"
	var rec recorded
	opt := ws.ChatMessageOption{Metadata: map[string]any{"page_context": map[string]any{"slug": "mine", "mode": "ask", "version": float64(3)}}}
	if err := b.HandleChatMessage(t.Context(), "user-1", chat, "What is this?", rec.fn, opt); err != nil {
		t.Fatal(err)
	}
	answer, _ := rec.last("done")["message_id"].(string)
	live, err := store.ReadTranscript(t.Context(), chat)
	if err != nil || len(live) != 2 || !strings.Contains(live[0].Content, "\nQuestion: about version 3; read only\n[/Page context]") {
		t.Fatalf("saved question: %+v %v", live, err)
	}
	want := live[0].ID + "/page-1@3"
	if !reflect.DeepEqual(stub.recorded, []string{want}) {
		t.Fatalf("recorded %v, want %s", stub.recorded, want)
	}
	if _, _, err := doRerun(t, b, chat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answer}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stub.recorded, []string{want, want}) {
		t.Fatalf("answer again recorded %v", stub.recorded)
	}
	if _, _, err := doRerun(t, b, chat, "And now?", ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: live[0].ID}); err != nil {
		t.Fatal(err)
	}
	if len(stub.recorded) != 3 || !strings.HasSuffix(stub.recorded[2], "/page-1@3") {
		t.Fatalf("the edited question recorded %v", stub.recorded)
	}
}

// A version that is gone is refused in words, and nothing is saved.
func TestPageQuestionAboutAGoneVersionIsRefused(t *testing.T) {
	info := baseInfo()
	info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: "chat-gone"}
	b, store, _ := rerunBridge(t, info)
	b.SetPageChatContextResolver(&pageAskStub{askErr: ErrPageAskVersion})
	var said string
	opt := ws.ChatMessageOption{Metadata: map[string]any{"page_context": map[string]any{"slug": "mine", "mode": "ask", "version": float64(3)}}}
	err := b.HandleChatMessage(t.Context(), "user-1", "chat-gone", "What is this?", func(e ws.ChatEvent) {
		if e.Type == "error" {
			said = e.Content
		}
	}, opt)
	if !errors.Is(err, ErrPageAskVersion) || !strings.Contains(said, "Version 3 of this artifact is no longer available to you") {
		t.Fatalf("%v %q", err, said)
	}
	if live, _ := store.ReadTranscript(t.Context(), "chat-gone"); len(live) != 0 {
		t.Fatalf("saved %+v", live)
	}
}
