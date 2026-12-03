package chatbridge

import (
	"context"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/ws"
)

type recordingDeliverer struct {
	mu    sync.Mutex
	calls [][2]string
}

func (d *recordingDeliverer) Deliver(_ context.Context, crewID, containerID string) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, [2]string{crewID, containerID})
	return 1, nil
}

// V15/B8: attachments staged while the crew container was down are delivered
// once the container is up, before the turn runs — on a cold start and on a
// warm one.
func TestBridge_DeliversStagedUploadsAtRunStart(t *testing.T) {
	for _, warm := range []bool{false, true} {
		resolver := &mockResolver{info: &ChatInfo{
			AgentID: "agent-1", AgentSlug: "valid-slug", CrewID: "crew-stage", CrewSlug: "ops",
			CLIAdapter: "CLAUDE_CODE", ToolProfile: "CODING", TimeoutSecs: 30, MemoryMB: 4096,
		}}
		b, _ := bridgeWithCapturingContainer(t, resolver, BridgeConfig{})
		if warm {
			b.containerMu.Lock()
			b.containerCache["crew-stage"] = "captured-container-id"
			b.containerMu.Unlock()
		}
		d := &recordingDeliverer{}
		b.SetStagedUploadDeliverer(d)
		_ = b.HandleChatMessage(context.Background(), "u", "sess-stage", "look at this", func(ws.ChatEvent) {})
		if len(d.calls) != 1 || d.calls[0] != [2]string{"crew-stage", "captured-container-id"} {
			t.Fatalf("warm=%v: deliveries %v, want one into the crew's container", warm, d.calls)
		}
	}
}
