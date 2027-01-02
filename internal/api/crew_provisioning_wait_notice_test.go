package api

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/ws"
)

func TestEnvironmentWait_LastsAsLongAsStopFindsTheMessage(t *testing.T) {
	h, _, crewID, _ := resumeTestRig(t, "")
	job := covJob(crewID)
	job.Status = "running"
	h.mu.Lock()
	h.jobs[crewID] = job
	h.mu.Unlock()
	msg := chatbridge.PendingChatMessage{UserID: "author", ChatID: "c1", Content: "hi",
		Notice: ws.EnvironmentWait{CrewID: crewID, Status: "running", Content: "being built"}}
	if _, ok := h.environmentWait("author", "c1"); ok {
		t.Fatal("a wait before any message")
	}
	if !h.AttachPendingMessage(crewID, msg) {
		t.Fatal("not attached")
	}
	if got, ok := h.environmentWait("author", "c1"); !ok || got != msg.Notice {
		t.Fatalf("wait = %+v %v", got, ok)
	}
	for _, other := range [][2]string{{"teammate", "c1"}, {"author", "c2"}} {
		if _, ok := h.environmentWait(other[0], other[1]); ok {
			t.Errorf("%v is told of the author's wait", other)
		}
	}

	// The build is over and the message waits for its turn.
	h.mu.Lock()
	job.Pending = nil
	waiting := h.waitLocked(msg)[0]
	h.mu.Unlock()
	if _, ok := h.environmentWait("author", "c1"); !ok {
		t.Error("the wait ended before the message ran")
	}
	if waiting.ctx.Err() != nil || waiting.stop.Requested() {
		t.Fatal("asking about the wait stopped the message")
	}
	if err := waiting.stop.Request(); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.environmentWait("author", "c1"); ok {
		t.Error("a stopped message still waits")
	}
	h.endWait(waiting)
}
