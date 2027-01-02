package work

import "testing"

func TestLimitsForServerTotal(t *testing.T) {
	cases := []struct {
		total, wantTotal, wantBackground, wantReserve int
	}{
		{8, 8, 6, 2}, // §6 reference profile
		{16, 16, 12, 4},
		{4, 4, 3, 1},
		{2, 2, 1, 1},
		{1, 1, 1, 0}, // reserve clamped to total-1: one slot, no reserve
		{0, 8, 6, 2}, // unset falls back to the reference profile
		{-3, 8, 6, 2},
	}
	for _, c := range cases {
		l := LimitsForServerTotal(c.total)
		if l.ServerTotal != c.wantTotal || l.ServerBackground != c.wantBackground || l.ServerChatReserv != c.wantReserve {
			t.Errorf("LimitsForServerTotal(%d) = total %d background %d reserve %d, want %d/%d/%d",
				c.total, l.ServerTotal, l.ServerBackground, l.ServerChatReserv, c.wantTotal, c.wantBackground, c.wantReserve)
		}
		if l.ServerChatReserv > l.ServerTotal-1 && l.ServerTotal > 0 {
			t.Errorf("LimitsForServerTotal(%d): reserve %d exceeds total-1", c.total, l.ServerChatReserv)
		}
		ref := DefaultLimits()
		if l.AgentTotal != ref.AgentTotal || l.AgentChat != ref.AgentChat || l.AgentBackground != ref.AgentBackground {
			t.Errorf("LimitsForServerTotal(%d) changed per-agent limits: %+v", c.total, l)
		}
	}
}

func TestConfigureServerTotal_DrivesDefaultAndSerialLimits(t *testing.T) {
	t.Cleanup(func() { ConfigureServerTotal(0) })
	ConfigureServerTotal(16)
	if got := DefaultLimits(); got != LimitsForServerTotal(16) {
		t.Fatalf("DefaultLimits after ConfigureServerTotal(16) = %+v", got)
	}
	s := SerialAgentLimits()
	if s.ServerTotal != 16 || s.ServerChatReserv != 4 || s.ServerBackground != 12 {
		t.Fatalf("SerialAgentLimits server shape = %+v, want 16/12/4", s)
	}
	if s.AgentTotal != 1 || s.AgentChat != 1 || s.AgentBackground != 1 {
		t.Fatalf("SerialAgentLimits lost serial per-agent shape: %+v", s)
	}
	ConfigureServerTotal(0)
	if got := DefaultLimits(); got.ServerTotal != 8 || got.ServerChatReserv != 2 {
		t.Fatalf("ConfigureServerTotal(0) did not restore the reference profile: %+v", got)
	}
}
