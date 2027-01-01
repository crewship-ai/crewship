package ws

import (
	"encoding/json"
	"testing"
	"time"
)

// An open page learns the id of the run that works before the run says anything.
func TestAnnounceRunReachesOnlyOpenPagesOfARunningChat(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	page, other := newClient(t, hub, "u1"), newClient(t, hub, "u1")
	page.subscribe("session:c1")
	other.subscribe("session:c2")
	states := func(c *Client) (got []map[string]any) {
		for {
			select {
			case raw := <-c.send:
				var msg struct {
					Type    string         `json:"type"`
					Payload map[string]any `json:"payload"`
				}
				if err := json.Unmarshal(raw, &msg); err != nil {
					t.Fatal(err)
				}
				if msg.Type == "run_state" {
					got = append(got, msg.Payload)
				}
			case <-time.After(200 * time.Millisecond):
				return got
			}
		}
	}
	hub.AnnounceRun("c1", "r0")
	if got := states(page); len(got) != 0 {
		t.Fatalf("announced a run that does not stream: %v", got)
	}
	run := hub.BeginSessionRun("c1")
	hub.AnnounceRun("c1", "r1")
	run.Emit(ChatEvent{Type: "done"})
	run.End()
	hub.AnnounceRun("c1", "r1")
	got := states(page)
	if len(got) != 1 || got[0]["status"] != "running" || got[0]["run_id"] != "r1" || got[0]["session_id"] != "c1" {
		t.Fatalf("run states = %v, want one naming r1", got)
	}
	if _, has := got[0]["revision"]; has {
		t.Fatal("a revision would make the page reload after the run")
	}
	if got := states(other); len(got) != 0 {
		t.Fatalf("another chat heard %v", got)
	}
}
