package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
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

// A message stopped while its crew was being built comes back with that stop. It
// starts nothing, and the chat shows it as stopped.
func TestStoppedDeferredMessageStartsNothing(t *testing.T) {
	info := baseInfo()
	info.CachedImage = ""
	info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: "sess-1", MemberID: "m", MemberRevision: 1}
	info.DevcontainerConfig = `{"image":"x","features":{"ghcr.io/devcontainers/features/go:1":{}}}`
	b, _ := testBridge(t, &mockResolver{info: info})
	builds := &buildQueue{}
	b.SetProvisioningEnqueuer(builds)
	if err := b.HandleChatMessage(t.Context(), "user-1", "sess-1", "hello", func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrCrewProvisioning) || len(builds.attached) != 1 {
		t.Fatalf("deferred %d, %v", len(builds.attached), err)
	}
	msg := builds.attached[0]
	msg.Opts.HumanResume = true
	ctx, stop := ws.NewRunStop(t.Context())
	defer stop.End()
	if err := stop.Request(); err != nil {
		t.Fatal(err)
	}
	err := b.HandleChatMessage(ctx, msg.UserID, msg.ChatID, msg.Content, func(ev ws.ChatEvent) {
		if ev.Type == "error" {
			t.Errorf("error shown: %q", ev.Content)
		}
	}, msg.Opts)
	if !errors.Is(err, ws.ErrRunCancelled) || len(builds.attached) != 1 {
		t.Fatalf("deferred %d, %v", len(builds.attached), err)
	}
	msgs, readErr := b.convStore.Read(t.Context(), "sess-1", 0, 0)
	if readErr != nil || len(msgs) != 2 || msgs[0].Content != "hello" || !strings.Contains(fmt.Sprint(msgs[1].Metadata), InterruptedMetadataKey+":true") {
		t.Fatalf("history %+v, %v", msgs, readErr)
	}
}
