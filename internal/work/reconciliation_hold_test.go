package work

import (
	"strings"
	"testing"
	"time"
)

// A turn parked for reconciliation after a restart is named by both lookups,
// so a busy refusal and chat state can point at `work get` and `chat stop`.
// A turn whose runtime is confirmed gone no longer holds anything.
func TestReconciliationHoldNamesParkedChatTurn(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	if h, err := s.AgentReconciliationHold(ctx, "a1"); err != nil || h != nil {
		t.Fatalf("hold before any turn: %+v %v", h, err)
	}
	r := hostChatRequest("msg_held")
	if _, _, err := s.BeginHostChat(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.HostChatPhase(ctx, r.RunID, "request"); err != nil {
		t.Fatal(err)
	}
	// A running turn is busy, not held for reconciliation.
	if h, err := s.SessionReconciliationHold(ctx, r.ChatID); err != nil || h != nil {
		t.Fatalf("hold of a live turn: %+v %v", h, err)
	}
	clock.Advance(LeaseDuration + time.Second)
	if _, err := s.RecoverExpiredLeases(ctx); err != nil {
		t.Fatal(err)
	}
	b, _, err := s.HostChatAttempt(ctx, r.RunID)
	if err != nil || b.State != StateNeedsReconciliation {
		t.Fatalf("parked turn: %+v %v", b, err)
	}
	for name, lookup := range map[string]func() (*ReconciliationHold, error){
		"agent":   func() (*ReconciliationHold, error) { return s.AgentReconciliationHold(ctx, r.AgentID) },
		"session": func() (*ReconciliationHold, error) { return s.SessionReconciliationHold(ctx, r.ChatID) },
	} {
		h, err := lookup()
		if err != nil || h == nil {
			t.Fatalf("%s hold: %+v %v", name, h, err)
		}
		if h.WorkID != b.WorkID || h.SessionID != r.ChatID || !h.HostChat || h.RunID != r.RunID || !strings.Contains(h.Reason, "lease expired") || h.AuthorizedBy != r.UserID || h.AdminOnly {
			t.Errorf("%s hold = %+v, want work %s of chat %s, run %s", name, h, b.WorkID, r.ChatID, r.RunID)
		}
	}
	if h, err := s.AgentReconciliationHold(ctx, "other-agent"); err != nil || h != nil {
		t.Fatalf("another agent's hold: %+v %v", h, err)
	}
	// Once the runtime is confirmed absent the turn closes and holds nothing.
	if ok, err := s.SettleInterruptedHostChat(ctx, r.RunID); err != nil || !ok {
		t.Fatalf("settle: %v %v", ok, err)
	}
	if h, err := s.AgentReconciliationHold(ctx, r.AgentID); err != nil || h != nil {
		t.Fatalf("hold after settlement: %+v %v", h, err)
	}
	if h, err := s.SessionReconciliationHold(ctx, r.ChatID); err != nil || h != nil {
		t.Fatalf("session hold after settlement: %+v %v", h, err)
	}
}
