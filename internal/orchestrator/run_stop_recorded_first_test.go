package orchestrator

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/ws"
)

// slowStopState takes its time to store, as a disk may.
type slowStopState struct {
	*memState
	mu sync.Mutex
}

func (s *slowStopState) Get(ctx context.Context, bucket, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memState.Get(ctx, bucket, key)
}

func (s *slowStopState) List(ctx context.Context, bucket string) (map[string][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]byte{}
	for k, v := range s.data[bucket] {
		out[k] = v
	}
	return out, nil
}

func (s *slowStopState) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	time.Sleep(200 * time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memState.Update(ctx, bucket, key, fn)
}

// Routines end as soon as the request is known. A server that dies right then
// must have stored it, or the next one continues what the person had stopped.
func TestStopIsStoredBeforeAnythingEndsBecauseOfIt(t *testing.T) {
	for _, origin := range []string{ChatStopOrigin, "agent_stop"} {
		t.Run(origin, func(t *testing.T) {
			state := &slowStopState{memState: newMemState()}
			raw, _ := json.Marshal(RunState{ID: "run", AgentID: "agent", Status: "running"})
			_ = state.Set(t.Context(), "agent_runs", "run", raw)
			o := New(&mockContainer{}, state, covQuietLogger())
			chat, stopChat := context.WithCancelCause(context.Background())
			defer stopChat(nil)
			req := AgentRunRequest{RunID: "run", AgentID: "agent", AgentSlug: "agent", ContainerID: "container"}
			_, release, err := o.trackAgentRun(chat, &req)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if err := req.ExecGate(context.Background()); err != nil {
				t.Fatal(err)
			}
			if stopped, err := o.StopRecorded(t.Context(), "run"); err != nil || stopped {
				t.Fatalf("before the stop: %v %v", stopped, err)
			}
			if origin == ChatStopOrigin {
				stopChat(ws.ErrExplicitStopRequested)
			} else {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				go func() { _, _ = o.StopAgentOutcome(ctx, "agent") }()
			}
			select {
			case <-o.RunStopRequested("run"):
			case <-time.After(5 * time.Second):
				t.Fatal("the request was not announced")
			}
			if stopped, err := o.StopRecorded(t.Context(), "run"); err != nil || !stopped {
				t.Fatalf("announced, and not stored: %v %v", stopped, err)
			}
		})
	}
	if stopped, err := New(&mockContainer{}, newMemState(), covQuietLogger()).StopRecorded(t.Context(), "nobody"); err != nil || stopped {
		t.Fatalf("an unknown run: %v %v", stopped, err)
	}
}
