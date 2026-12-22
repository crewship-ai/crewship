package chatbridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/ws"
)

// refsByMessage is an artifact reference recorder that remembers which
// messages hold references.
type refsByMessage struct{ held map[string]bool }

func (r *refsByMessage) ArtifactRefsEnabled(context.Context, string) (bool, error) { return true, nil }
func (r *refsByMessage) CheckArtifactRefVersions(context.Context, *chataudience.Receipt, []string, map[string]int64) error {
	return nil
}
func (r *refsByMessage) RecordArtifactRefVersions(context.Context, *chataudience.Receipt, string, []string, map[string]int64) error {
	return nil
}
func (r *refsByMessage) MessageHasArtifactRefs(_ context.Context, _, message string) (bool, error) {
	return r.held[message], nil
}

func pageTurn(t *testing.T, b *Bridge, chat string) (answer string, revision *int64) {
	t.Helper()
	var rec recorded
	opt := ws.ChatMessageOption{Metadata: map[string]any{"page_context": map[string]any{"slug": "fleet"}}}
	if err := b.HandleChatMessage(context.Background(), "user-1", chat, "What changed?", rec.fn, opt); err != nil {
		t.Fatalf("page turn: %v", err)
	}
	done := rec.last("done")
	answer, _ = done["message_id"].(string)
	rev, _ := done["revision"].(int64)
	return answer, &rev
}

func pageBridge(t *testing.T) (*Bridge, *pageResolverStub) {
	t.Helper()
	b, _, _ := rerunBridge(t, baseInfo())
	resolver := &pageResolverStub{page: PageChatContext{WorkspaceID: "ws-1", PageID: "page-1", Slug: "fleet", Name: "Fleet", SnapshotAt: "2026-12-01T00:00:00Z"}}
	b.SetPageChatContextResolver(resolver)
	return b, resolver
}

// Review of #5732, finding 1: a rerun of a Page-context message resolves the
// Page again with a new send's access checks, and is refused, with nothing
// superseded, when the Page is no longer available.
func TestRerun_PageContextIsResolvedAgain(t *testing.T) {
	b, resolver := pageBridge(t)
	store := b.convStore
	const chat = "chat-page-again"
	answer, revision := pageTurn(t, b, chat)
	if resolver.calls != 1 || answer == "" {
		t.Fatalf("first send: calls=%d answer=%q", resolver.calls, answer)
	}

	plan, err := b.planRerun(context.Background(), baseInfo(), "user-1", chat, &ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answer})
	if err != nil || plan.page == nil || *plan.page != (pageRequest{slug: "fleet"}) || plan.question != "What changed?" {
		t.Fatalf("the plan must split the question from its saved Page block: %+v, %v", plan, err)
	}

	resolver.page.SnapshotAt = "2026-12-02T00:00:00Z"
	admission, _, err := doRerun(t, b, chat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answer, ExpectedRevision: revision})
	if err != nil || admission == nil {
		t.Fatalf("answer again: %v", err)
	}
	if resolver.calls != 2 {
		t.Fatalf("answer again must resolve the Page again, calls=%d", resolver.calls)
	}
	live, _ := store.ReadTranscript(context.Background(), chat)
	if len(live) != 2 || strings.Count(live[0].Content, "[Page context") != 1 {
		t.Fatalf("the saved question keeps exactly its own Page block: %+v", live)
	}

	// Access lost: refused before anything is superseded.
	resolver.err = errors.New("no access")
	before, _ := store.ReadTranscriptView(context.Background(), chat, true)
	if _, _, err := doRerun(t, b, chat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: admission.RunID}); err == nil {
		t.Fatal("a rerun without access to its Page must fail")
	}
	after, _ := store.ReadTranscriptView(context.Background(), chat, true)
	if after.Revision != before.Revision {
		t.Fatalf("a refused rerun changed the transcript: %d → %d", before.Revision, after.Revision)
	}

	// An edit keeps the Page too: the edited message is sent with it, resolved again.
	resolver.err = nil
	edit, _, err := doRerun(t, b, chat, "What changed today?", ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: live[0].ID})
	if err != nil || edit == nil {
		t.Fatalf("edit: %v", err)
	}
	live, _ = store.ReadTranscript(context.Background(), chat)
	meta, _ := live[0].Metadata.(map[string]any)
	if !strings.HasPrefix(live[0].Content, "What changed today?") || !strings.Contains(live[0].Content, "snapshot 2026-12-02") || meta["page_context"] == nil {
		t.Fatalf("the edited message must carry the current Page: %+v", live[0])
	}
}

// A saved Page block that does not match its metadata cannot be separated
// from the question: refused, never rerun with a stale snapshot.
func TestRerun_UnseparablePageBlockIsRefused(t *testing.T) {
	if _, ok := savedPageContext(map[string]any{"slug": ""}); ok {
		t.Fatal("a Page context without a slug is not one")
	}
	b, _ := pageBridge(t)
	const chat = "chat-page-broken"
	answer, _ := pageTurn(t, b, chat)
	live, _ := b.convStore.ReadTranscript(context.Background(), chat)
	tampered := live[0]
	tampered.ID = "msg-tampered"
	tampered.Metadata = map[string]any{"page_context": map[string]any{"slug": "fleet", "page_id": "page-1", "name": "Fleet", "snapshot_at": "1999-01-01T00:00:00Z"}}
	const other = "chat-page-tampered"
	if err := b.convStore.Append(context.Background(), other, tampered); err != nil {
		t.Fatal(err)
	}
	if _, err := b.planRerun(context.Background(), baseInfo(), "user-1", other, &ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: tampered.ID}); !isRefusal(err, ws.RerunUnsupportedTurn) {
		t.Fatalf("unseparable Page block: %v", err)
	}
	if answer == "" {
		t.Fatal("no answer")
	}
}

// An edit of a message with recorded Sheet references is refused: the new
// message would run without the references the person consented to.
func TestRerun_EditOfReferencedMessageIsRefused(t *testing.T) {
	b, store, _ := rerunBridge(t, baseInfo())
	refs := &refsByMessage{held: map[string]bool{}}
	b.SetArtifactRefRecorder(refs)
	const chat = "chat-refs"
	answer, _ := firstTurn(t, b, chat)
	live, _ := store.ReadTranscript(context.Background(), chat)
	refs.held[live[0].ID] = true

	if _, _, err := doRerun(t, b, chat, "changed", ws.RerunRequest{Kind: ws.RerunEditLast, TurnID: live[0].ID}); !isRefusal(err, ws.RerunUnsupportedTurn) {
		t.Fatalf("edit of a referenced message: %v", err)
	}
	// Answer again keeps the message and so its references.
	if a, _, err := doRerun(t, b, chat, "", ws.RerunRequest{Kind: ws.RerunAnswerAgain, TurnID: answer}); err != nil || a == nil {
		t.Fatalf("answer again of a referenced message: %v", err)
	}
}
