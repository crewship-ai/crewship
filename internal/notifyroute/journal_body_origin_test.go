package notifyroute

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

func TestJournalBodyLeavesOutTheRecordedOrigin(t *testing.T) {
	if got := journalBody(map[string]any{chataudience.RoutineChatKey: "chat-1", "status": "completed"}); got != "status: completed" {
		t.Errorf("notification says %q", got)
	}
}
