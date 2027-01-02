package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type liveEvents struct{ sent []string }

func (l *liveEvents) BroadcastWorkspace(_, eventType string, payload any) {
	raw, _ := json.Marshal(payload)
	l.sent = append(l.sent, eventType+" "+string(raw))
}

// The workspace channel says how a run is going, not what it works on.
func TestLiveRoutineEventsLeaveTheTextOut(t *testing.T) {
	live := &liveEvents{}
	c := &pipelineEmitContext{emitter: ensureEmitter(nil), ws: live, workspaceID: "w", pipelineID: "p", pipelineSlug: "p", runID: "r"}
	step := Step{ID: "s"}
	c.emitRunStarted(context.Background(), ModeRun, "ZEBRA", 1)
	c.emitStepCompleted(context.Background(), step, "ZEBRA", 7, 0)
	c.emitStepFailed(context.Background(), step, "agent", "ZEBRA")
	c.emitStepRetry(context.Background(), step, 1, 2, "ZEBRA", 0)
	c.emitValidationFailed(context.Background(), step, errors.New("ZEBRA").Error(), "")
	c.emitRunFailed(context.Background(), "s", "ZEBRA")
	if len(live.sent) != 6 {
		t.Fatalf("sent %d events: %v", len(live.sent), live.sent)
	}
	for _, event := range live.sent {
		if strings.Contains(event, "ZEBRA") || !strings.Contains(event, `"run_id":"r"`) {
			t.Errorf("event %s", event)
		}
	}
	if !strings.Contains(live.sent[1], `"duration_ms":7`) {
		t.Errorf("the progress is gone: %s", live.sent[1])
	}
}
