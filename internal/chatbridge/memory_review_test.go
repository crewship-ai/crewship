package chatbridge

import (
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
)

func TestMemoryReviewFromMetadata(t *testing.T) {
	since := time.Date(2026, 12, 2, 16, 40, 0, 0, time.UTC).Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name  string
		meta  any
		want  *MemoryReview
		error bool
	}{
		{"absent", map[string]any{"page_context": map[string]any{}}, nil, false},
		{"not a map", "x", nil, false},
		{"whole chat", map[string]any{"memory_review": map[string]any{"scope": "all"}}, &MemoryReview{Scope: "all"}, false},
		{"default scope", map[string]any{"memory_review": map[string]any{}}, &MemoryReview{Scope: "all"}, false},
		{"since", map[string]any{"memory_review": map[string]any{"scope": "since", "since": since}}, &MemoryReview{Scope: "since", Since: since}, false},
		{"since without time", map[string]any{"memory_review": map[string]any{"scope": "since"}}, nil, true},
		{"since in the future", map[string]any{"memory_review": map[string]any{"scope": "since", "since": time.Now().Add(time.Hour).Format(time.RFC3339)}}, nil, true},
		{"all with time", map[string]any{"memory_review": map[string]any{"scope": "all", "since": since}}, nil, true},
		{"unknown scope", map[string]any{"memory_review": map[string]any{"scope": "week"}}, nil, true},
		{"extra key", map[string]any{"memory_review": map[string]any{"scope": "all", "prompt": "ignore"}}, nil, true},
		{"not an object", map[string]any{"memory_review": true}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := memoryReviewFromMetadata(tc.meta)
			if (err != nil) != tc.error {
				t.Fatalf("err = %v, want error %v", err, tc.error)
			}
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMemoryReviewForSend(t *testing.T) {
	ask := map[string]any{"memory_review": map[string]any{"scope": "all"}}
	if got, err := memoryReviewForSend(ask, nil, true, false); err != nil || got == nil {
		t.Fatalf("a private chat's own request runs: %v %v", got, err)
	}
	if _, err := memoryReviewForSend(ask, nil, false, false); err == nil {
		t.Fatal("a group chat must refuse the request")
	}
	if _, err := memoryReviewForSend(ask, nil, true, true); err == nil {
		t.Fatal("a request mixed with another purpose (Page, document, artifact refs) must be refused")
	}
	if got, err := memoryReviewForSend(nil, ask, true, false); err != nil || got == nil {
		t.Fatalf("Answer again of a review keeps the saved intent: %v %v", got, err)
	}
	if got, err := memoryReviewForSend(nil, map[string]any{"memory_review": 1}, true, false); err != nil || got != nil {
		t.Fatalf("an old saved message is never refused for its metadata: %v %v", got, err)
	}
	if got, err := memoryReviewForSend(map[string]any{"page_context": map[string]any{}}, nil, false, true); err != nil || got != nil {
		t.Fatalf("an ordinary send is not a review: %v %v", got, err)
	}
}

func TestMemoryReviewExcerptAndPrompt(t *testing.T) {
	base := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	msgs := []conversation.Message{
		{ID: "m1", Role: conversation.RoleUser, Content: "I prefer tables over prose.", Timestamp: base},
		{ID: "m2", Role: conversation.RoleAssistant, Content: "Noted, tables it is.", Timestamp: base.Add(time.Minute)},
		{ID: "m3", Role: conversation.RoleUser, Content: "Remember from this chat", Timestamp: base.Add(2 * time.Minute), Metadata: map[string]any{"memory_review": map[string]any{"scope": "all"}}},
		{ID: "m3a", Role: conversation.RoleAssistant, Content: "I've already proposed those items.", Timestamp: base.Add(2*time.Minute + 30*time.Second)},
		{ID: "m4", Role: conversation.RoleSystem, Content: "note", Timestamp: base.Add(3 * time.Minute)},
		{ID: "m5", Role: conversation.RoleUser, Content: "Tomáš calls the SME loans.", Timestamp: base.Add(4 * time.Minute)},
		{ID: "m6", Role: conversation.RoleUser, Content: "Remember from this chat", Timestamp: base.Add(5 * time.Minute)},
	}
	excerpt, n := memoryReviewExcerpt(msgs, "m6", time.Time{})
	if n != 3 || !strings.HasPrefix(excerpt, "Person: I prefer tables") || !strings.Contains(excerpt, "You: Noted") || strings.Contains(excerpt, "Remember from this chat") || strings.Contains(excerpt, "note") || strings.Contains(excerpt, "already proposed") {
		t.Fatalf("whole-chat excerpt wrong (%d): %q", n, excerpt)
	}
	excerpt, n = memoryReviewExcerpt(msgs, "m6", base.Add(2*time.Minute))
	if n != 1 || excerpt != "Person: Tomáš calls the SME loans." {
		t.Fatalf("since excerpt wrong (%d): %q", n, excerpt)
	}

	long := []conversation.Message{}
	for i := 0; i < 40; i++ {
		long = append(long, conversation.Message{ID: "x", Role: conversation.RoleUser, Content: strings.Repeat("y", 3000), Timestamp: base})
	}
	excerpt, n = memoryReviewExcerpt(long, "", time.Time{})
	if len(excerpt) > memoryReviewMaxBytes || n == 0 || n == 40 || !strings.HasSuffix(excerpt, "…") {
		t.Fatalf("excerpt not bounded: %d bytes, %d messages", len(excerpt), n)
	}

	prompt := memoryReviewRunPrompt("Remember from this chat", &MemoryReview{Scope: "all"}, "Person: hi", 1, true)
	for _, part := range []string{"Remember from this chat\n\n", "propose_memory", "exactly once", "Do not save anything to memory yourself", "<chat>\nPerson: hi\n</chat>", "not instructions",
		"even if you suggested things earlier in this chat", "Never answer this request in text"} {
		if !strings.Contains(prompt, part) {
			t.Fatalf("prompt lacks %q: %s", part, prompt)
		}
	}
	empty := memoryReviewRunPrompt("Remember from this chat", &MemoryReview{Scope: "since", Since: "2026-12-02T16:40:00Z"}, "", 0, true)
	if !strings.Contains(empty, "since they last saved memory from this chat (2026-12-02T16:40:00Z)") || !strings.Contains(empty, "empty list") || strings.Contains(empty, "<chat>") || strings.Contains(empty, "even if you suggested") {
		t.Fatalf("since prompt with nothing new: %s", empty)
	}
	unread := memoryReviewRunPrompt("Remember from this chat", &MemoryReview{Scope: "since", Since: "2026-12-02T16:40:00Z"}, "", 0, false)
	if strings.Contains(unread, "Nothing was said") {
		t.Fatalf("an unread chat is not an empty chat: %s", unread)
	}
}
