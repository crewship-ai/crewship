package server

import (
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/work"
)

// A restart while the runtime may still live keeps the chat turn parked for
// reconciliation (#6001). Chat state then used to read the transcript and
// say "the last run finished" while the chat and its agent stayed held. It
// now reports the turn as running and names the holding work item.
func TestChatStateNamesTurnHeldForReconciliation(t *testing.T) {
	s, store, _ := restartedChatServer(t, "PRESENT", true)
	s.recoverOrphanedRuns(t.Context())
	attempt, _, err := store.HostChatAttempt(t.Context(), interruptedRun)
	if err != nil || attempt.State != work.StateNeedsReconciliation {
		t.Fatalf("turn state=%s err=%v, want it parked", attempt.State, err)
	}
	// An earlier answer ends the transcript, so the transcript alone reads
	// as a finished run.
	if err := s.convStore.Append(t.Context(), "chat", conversation.Message{ID: "old-answer", RunID: "old-run", Role: conversation.RoleAssistant, Content: "done", Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	raw, err := s.ChatRunState(t.Context(), "chat", false)
	if err != nil {
		t.Fatal(err)
	}
	st := raw.(chatRunStateFrame).State
	if st.Status != chatrunstate.Running || st.HeldReason != chatrunstate.HeldNeedsReconciliation || st.WorkID != attempt.WorkID || st.RunID != interruptedRun {
		t.Fatalf("run state = %+v, want running, held for reconciliation by %s", st, attempt.WorkID)
	}

	// Once the turn is settled the transcript speaks again.
	if ok, err := store.SettleInterruptedHostChat(t.Context(), interruptedRun); err != nil || !ok {
		t.Fatalf("settle: %v %v", ok, err)
	}
	raw, err = s.ChatRunState(t.Context(), "chat", false)
	if err != nil {
		t.Fatal(err)
	}
	if st := raw.(chatRunStateFrame).State; st.HeldReason != "" || st.WorkID != "" || st.Status == chatrunstate.Running {
		t.Fatalf("run state after settlement = %+v", st)
	}
}
