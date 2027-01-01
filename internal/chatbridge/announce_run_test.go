package chatbridge

import (
	"context"
	"errors"
	"testing"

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
