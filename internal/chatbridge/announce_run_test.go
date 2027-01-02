package chatbridge

import (
	"context"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

type announceHost struct {
	releaseHookHost
	announced func(chatID, runID string)
}

func (h *announceHost) AnnounceRun(chatID, runID string) { h.announced(chatID, runID) }

// The chat is told the id of a run once the run is recorded, and never that of
// a message which did not start one.
func TestRunIsAnnouncedOnlyAfterItWasRecorded(t *testing.T) {
	for _, refused := range []error{nil, errors.New("journal locked")} {
		resolver := &capResolver{info: baseInfo(), createRunErr: refused}
		b := testBridgeWithContainer(t, resolver, &scriptedContainer{agentExecErr: errors.New("no agent in this test")})
		var got []string
		b.queueHost = &announceHost{announced: func(chatID, runID string) {
			if chatID != "sess-announce" || len(resolver.runCreates) != 1 || resolver.runCreates[0] != runID {
				t.Errorf("announced %s in %s, recorded %v", runID, chatID, resolver.runCreates)
			}
			got = append(got, runID)
		}}
		_ = b.HandleChatMessage(context.Background(), "user-1", "sess-announce", "hi", func(ws.ChatEvent) {})
		want := 1
		if refused != nil {
			want = 0
		}
		if len(got) != want {
			t.Errorf("refused=%v: announced %v, want %d", refused, got, want)
		}
	}
}

type noRuntimeContainer struct{ scriptedContainer }

func (*noRuntimeContainer) EnsureCrewRuntime(context.Context, provider.CrewConfig) (string, error) {
	return "", errors.New("image cannot be pulled")
}

// A message that starts no run has no id to announce: an open page would offer
// Stop for something that does not exist.
func TestMessageThatStartsNoRunAnnouncesNone(t *testing.T) {
	check := func(t *testing.T, b *Bridge, chatID string, opts ...ws.ChatMessageOption) {
		t.Helper()
		b.queueHost = &announceHost{announced: func(_, runID string) { t.Errorf("announced %q", runID) }}
		failed := false
		if err := b.HandleChatMessage(t.Context(), "user-1", chatID, "hi", func(e ws.ChatEvent) { failed = failed || e.Type == "error" }, opts...); err == nil || !failed {
			t.Fatalf("err = %v, told = %v", err, failed)
		}
		if b.runInFlight(chatID) {
			t.Fatal("the chat is still busy")
		}
	}
	t.Run("the container does not start", func(t *testing.T) {
		resolver := &capResolver{info: baseInfo()}
		check(t, testBridgeWithContainer(t, resolver, &noRuntimeContainer{}), "sess-no-runtime")
		if len(resolver.runCreates) != 0 {
			t.Fatalf("recorded %v", resolver.runCreates)
		}
	})
	t.Run("the login has expired", func(t *testing.T) {
		info := queueChatInfo()
		info.Credentials = nil
		info.ExpiredLogins = []orchestrator.ExpiredLogin{expiredCodexLogin}
		b, _, _, _, _ := queueBridge(t, info)
		check(t, b, queueChat, ws.ChatMessageOption{DeferOnMissingCredential: true})
	})
}
