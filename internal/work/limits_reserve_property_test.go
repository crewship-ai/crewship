package work

import (
	"sync"
	"testing"
)

// Chat reserve clamps for the caps operators actually configure, plus the
// shape every total must keep: background + reserve == total, at least one
// background place, a reserve of ceil(total/4) clamped to total-1.
func TestLimitsForServerTotal_ReserveClamps(t *testing.T) {
	for _, c := range []struct{ total, reserve, background int }{
		{1, 0, 1},
		{2, 1, 1},
		{3, 1, 2},
		{5, 2, 3},
		{8, 2, 6},
		{16, 4, 12},
		{17, 5, 12},
		{128, 32, 96},
	} {
		l := LimitsForServerTotal(c.total)
		if l.ServerTotal != c.total || l.ServerChatReserv != c.reserve || l.ServerBackground != c.background {
			t.Errorf("LimitsForServerTotal(%d) = %d/%d/%d, want total %d background %d reserve %d",
				c.total, l.ServerTotal, l.ServerBackground, l.ServerChatReserv, c.total, c.background, c.reserve)
		}
	}
	for total := 1; total <= 1024; total++ {
		l := LimitsForServerTotal(total)
		want := (total + 3) / 4
		if want > total-1 {
			want = total - 1
		}
		switch {
		case l.ServerTotal != total:
			t.Fatalf("total %d: ServerTotal %d", total, l.ServerTotal)
		case l.ServerBackground+l.ServerChatReserv != total:
			t.Fatalf("total %d: background %d + reserve %d != total", total, l.ServerBackground, l.ServerChatReserv)
		case l.ServerBackground < 1:
			t.Fatalf("total %d: no background place", total)
		case l.ServerChatReserv != want:
			t.Fatalf("total %d: reserve %d, want %d", total, l.ServerChatReserv, want)
		case total >= 2 && l.ServerChatReserv < 1:
			t.Fatalf("total %d: no chat reserve", total)
		case l.AgentTotal != 2 || l.AgentChat != 1 || l.AgentBackground != 1:
			t.Fatalf("total %d: per-agent shape changed %+v", total, l)
		}
	}
}

// SerialAgentLimits follows the configured total for every cap while keeping
// the serial per-agent shape; a negative total resets to the reference.
func TestConfigureServerTotal_SerialLimitsAcrossCaps(t *testing.T) {
	t.Cleanup(func() { ConfigureServerTotal(0) })
	for _, total := range []int{1, 2, 8, 16, 128} {
		ConfigureServerTotal(total)
		s := SerialAgentLimits()
		want := LimitsForServerTotal(total)
		if s.ServerTotal != want.ServerTotal || s.ServerChatReserv != want.ServerChatReserv || s.ServerBackground != want.ServerBackground {
			t.Errorf("cap %d: serial server shape %+v, want %+v", total, s, want)
		}
		if s.AgentTotal != 1 || s.AgentChat != 1 || s.AgentBackground != 1 {
			t.Errorf("cap %d: serial per-agent shape %+v", total, s)
		}
	}
	ConfigureServerTotal(-5)
	if got := DefaultLimits(); got != LimitsForServerTotal(referenceServerTotal) {
		t.Fatalf("negative total: %+v, want the reference profile", got)
	}
}

// ConfigureServerTotal and DefaultLimits are safe to call concurrently, and a
// reader never sees a torn shape. Run with -race.
func TestConfigureServerTotal_ConcurrentReadersSeeWholeShapes(t *testing.T) {
	t.Cleanup(func() { ConfigureServerTotal(0) })
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 200 {
				ConfigureServerTotal([]int{1, 2, 8, 16, 128}[(i+j)%5])
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				l := DefaultLimits()
				if l != LimitsForServerTotal(l.ServerTotal) {
					t.Errorf("torn limits %+v", l)
					return
				}
			}
		}()
	}
	wg.Wait()
}

type countingDemand struct {
	agents   int
	forAgent map[string]bool
}

func (d countingDemand) ChatsWaiting(agentID string) (int, bool) {
	return d.agents, d.forAgent[agentID]
}

// ChatsStarting: none of the waiting chats has been admitted yet.
func (d countingDemand) ChatsStarting(string) (int, bool) { return 0, false }

func (d countingDemand) StartingAgents() []string { return nil }

// backgroundYieldsToChat, table driven: chat work never yields; background
// yields to a chat of its own agent, or when taking the place would leave the
// server short of one place per agent with a waiting chat.
func TestBackgroundYieldsToChat_Table(t *testing.T) {
	t.Cleanup(func() { SetChatDemand(nil) })
	bg := &Item{Class: ClassBackground, AgentID: "a"}
	chat := &Item{Class: ClassChat, AgentID: "a"}
	for _, c := range []struct {
		name   string
		demand ChatDemand
		it     *Item
		total  int
		live   int
		want   bool
	}{
		{"no demand hook", nil, bg, 1, 0, false},
		{"chat class never yields", countingDemand{1, map[string]bool{"a": true}}, chat, 1, 0, false},
		{"own agent waits", countingDemand{1, map[string]bool{"a": true}}, bg, 128, 0, true},
		{"nobody waits", countingDemand{0, nil}, bg, 1, 0, false},
		{"cap 1, other agent waits", countingDemand{1, nil}, bg, 1, 0, true},
		{"cap 2, room for both", countingDemand{1, nil}, bg, 2, 0, false},
		{"cap 2, one live leaves no room", countingDemand{1, nil}, bg, 2, 1, true},
		{"cap 8, three waiting, four live", countingDemand{3, nil}, bg, 8, 4, false},
		{"cap 8, three waiting, five live", countingDemand{3, nil}, bg, 8, 5, true},
		{"cap 16, exact fit", countingDemand{4, nil}, bg, 16, 11, false},
		{"cap 16, one over", countingDemand{4, nil}, bg, 16, 12, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			SetChatDemand(c.demand)
			got := backgroundYieldsToChat(c.it, LimitsForServerTotal(c.total), liveCounts{total: c.live}, false)
			if got != c.want {
				t.Fatalf("yield = %v, want %v", got, c.want)
			}
			// Aged work yields only to starting chats, and none starts here.
			if aged := backgroundYieldsToChat(c.it, LimitsForServerTotal(c.total), liveCounts{total: c.live}, true); aged {
				t.Fatal("aged background yielded to chats that only wait")
			}
		})
	}
}

// wakeAgents wakes each distinct, non-empty agent once, and does nothing
// without a waker.
func TestWakeAgents_DedupesAndSkipsEmpty(t *testing.T) {
	SetAgentWaker(nil)
	wakeAgents("a") // no waker installed: must not panic
	w := installWaker(t)
	wakeAgents("a", "", "b", "a", "b", "")
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.agents) != 2 || w.agents[0] != "a" || w.agents[1] != "b" {
		t.Fatalf("woke %v, want [a b]", w.agents)
	}
}
