package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/ws"
)

type stoppingEnqueuer struct {
	*stubEnqueuer
	at func(string)
}

func (s *stoppingEnqueuer) EnqueueForCrew(ctx context.Context, crewID, workspaceID string) (ProvisioningEnqueueResult, error) {
	res, err := s.stubEnqueuer.EnqueueForCrew(ctx, crewID, workspaceID)
	s.at("enqueue")
	return res, err
}

func (s *stoppingEnqueuer) AttachPendingMessage(crewID string, msg PendingChatMessage) bool {
	attached := s.stubEnqueuer.AttachPendingMessage(crewID, msg)
	s.at("attached")
	return attached
}

func TestStopDuringProvisioningHandoff(t *testing.T) {
	for _, point := range []string{"enqueue", "user_message", ws.CrewProvisioningEventType, "attached"} {
		t.Run(point, func(t *testing.T) {
			ctx, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			requested := false
			at := func(stage string) {
				if stage == point && !requested {
					requested = true
					if err := stop.Request(); err != nil {
						t.Fatal(err)
					}
				}
			}
			info := baseInfo()
			info.CachedImage = ""
			info.DevcontainerConfig = `{"image":"x","features":{"ghcr.io/devcontainers/features/go:1":{}}}`
			b, _ := testBridge(t, &mockResolver{info: info})
			enq := &stoppingEnqueuer{&stubEnqueuer{resStarted: true}, at}
			b.SetProvisioningEnqueuer(enq)
			announced := false
			err := b.HandleChatMessage(ctx, "user-1", "sess-1", "hello", func(e ws.ChatEvent) {
				if e.Type == ws.CrewProvisioningEventType {
					announced = true
				}
				at(e.Type)
			})
			if !requested {
				t.Fatal("stop point never reached")
			}
			if point == "attached" {
				if !errors.Is(err, ws.ErrCrewProvisioning) || errors.Is(err, ws.ErrRunCancelled) {
					t.Fatalf("already handed off: %v", err)
				}
				return
			}
			if enq.attachCalled || !errors.Is(err, ws.ErrRunCancelled) || announced && point != ws.CrewProvisioningEventType {
				t.Fatalf("attached=%t announced=%t result=%v", enq.attachCalled, announced, err)
			}
			msgs, readErr := b.convStore.Read(t.Context(), "sess-1", 0, 0)
			if readErr != nil || len(msgs) != 2 || msgs[0].Content != "hello" || msgs[1].Content != "" || !strings.Contains(fmt.Sprint(msgs[1].Metadata), InterruptedMetadataKey+":true") {
				t.Fatalf("history %+v, %v", msgs, readErr)
			}
		})
	}
}
