package chatbridge

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/ws"
)

type pageAskStub struct {
	pageResolverStub
	askErr   error
	recorded []string
}

func (s *pageAskStub) ResolvePageAsk(context.Context, *chataudience.Receipt, string) (PageChatContext, error) {
	return PageChatContext{PageID: "page-1", Slug: "mine", Name: "Mine"}, s.askErr
}

func (s *pageAskStub) RecordPageAsk(_ context.Context, _ *chataudience.Receipt, message, page string) error {
	s.recorded = append(s.recorded, message+"/"+page)
	return nil
}

func TestResolvePageContextFallsBackToThePersonsOwnAccess(t *testing.T) {
	private := &ChatInfo{WorkspaceID: "ws-1", AgentID: "a", Visibility: "private", HumanAuthority: &chataudience.Receipt{UserID: "user-1"}}
	for _, tc := range []struct {
		name            string
		grantErr, askEr error
		info            *ChatInfo
		asked, refused  bool
	}{
		{name: "the agent's own grant", info: private},
		{name: "the person's access", grantErr: ErrPageChatAccess, info: private, asked: true},
		{name: "neither", grantErr: ErrPageChatAccess, askEr: ErrPageChatAccess, info: private, refused: true},
		{name: "a server error is not a fallback", grantErr: errors.New("db"), info: private, refused: true},
		{name: "a group chat", grantErr: ErrPageChatAccess, info: &ChatInfo{Visibility: "group", HumanAuthority: private.HumanAuthority}, refused: true},
		{name: "no human authority", grantErr: ErrPageChatAccess, info: &ChatInfo{Visibility: "private"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &Bridge{pageContextResolver: &pageAskStub{pageResolverStub: pageResolverStub{err: tc.grantErr}, askErr: tc.askEr}}
			_, asked, err := b.resolvePageContext(t.Context(), tc.info, "user-1", "mine")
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
			want = []string{messages[0].ID + "/page-1"}
		}
		if !reflect.DeepEqual(stub.recorded, want) {
			t.Fatalf("own=%v: recorded %v, want %v", own, stub.recorded, want)
		}
	}
}
