package ws

import "testing"

// A new chat is opened only when its first message is saved, after the build
// notice was streamed and the send has returned: nothing of it is replayed.
func TestResume_TellsTheAuthorOfAMessageThatWaitsForTheEnvironment(t *testing.T) {
	t.Parallel()
	const notice = "The environment is being built."
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	hub.SetRunStateProvider(&fakeRunStateProvider{revision: 1, status: "idle"})
	hub.SetEnvironmentWaits(func(userID, chatID string) (EnvironmentWait, bool) {
		if userID != "author" || chatID != "c1" {
			return EnvironmentWait{}, false
		}
		return EnvironmentWait{CrewID: "crew", CrewSlug: "slug", Status: "running", Content: notice}, true
	})
	run := hub.BeginSessionRun("c1")
	run.Emit(ChatEvent{Type: CrewProvisioningEventType, Content: notice})
	run.Emit(ChatEvent{Type: "done"})
	run.End()

	resume := func(user, chat string) map[string]any {
		c := newClient(t, hub, user)
		c.handleResume(resumeFrame(t, chat, 0))
		frames := readUntilRunState(t, c)
		if len(frames) != 1 {
			t.Fatalf("frames = %+v, want only run_state", frames)
		}
		return runStatePayload(t, frames[0])
	}
	state := resume("author", "c1")
	wait, _ := state["environment_wait"].(map[string]any)
	if wait["content"] != notice || wait["crew_id"] != "crew" || wait["crew_slug"] != "slug" || wait["status"] != "running" {
		t.Errorf("environment_wait = %+v", state["environment_wait"])
	}
	if state["status"] != "idle" || state["revision"] != float64(1) || state["session_id"] != "c1" {
		t.Errorf("the rest of run_state changed: %+v", state)
	}
	for _, other := range [][2]string{{"teammate", "c1"}, {"author", "c2"}} {
		if state := resume(other[0], other[1]); state["environment_wait"] != nil {
			t.Errorf("%v was told of the wait: %+v", other, state)
		}
	}

	// A run that is going on speaks for itself.
	live := hub.BeginSessionRun("c1")
	defer live.End()
	c := newClient(t, hub, "author")
	c.handleResume(resumeFrame(t, "c1", 0))
	frames := readUntilRunState(t, c)
	if state := runStatePayload(t, frames[len(frames)-1]); state["status"] != "running" || state["environment_wait"] != nil {
		t.Errorf("run_state during a run = %+v", state)
	}
}
