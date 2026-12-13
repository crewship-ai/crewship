package crewstart

import (
	"context"
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// The gate runs on every start, with the started container, before the ready
// hook and the services; a gate that refuses fails the start and hands the
// caller no container to execute in.
func TestStartRunsTheRuntimeGateAndHonoursItsRefusal(t *testing.T) {
	t.Cleanup(func() { SetRuntimeGate(nil); SetRuntimeReadyHook(nil) })
	var gated []string
	var refuse error
	SetRuntimeGate(func(_ context.Context, crewID, containerID string) error {
		gated = append(gated, crewID+"@"+containerID)
		return refuse
	})
	readyRan := false
	SetRuntimeReadyHook(func(context.Context, string, string) { readyRan = true })

	f := &fakeRuntime{}
	ctr := &sidecarRuntime{fakeRuntime: f}
	if _, err := New(ctr, nil, nil).Start(context.Background(), redisConfig()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(gated) != 1 || gated[0] != "crew-1@container-crew-1" || !readyRan {
		t.Fatalf("gate calls = %v, ready ran = %v", gated, readyRan)
	}

	refuse = errors.New("a withdrawn credential is still in the container")
	readyRan = false
	f.calls = nil
	use, _, err := New(ctr, nil, nil).StartUse(context.Background(), redisConfig(), nil)
	if !errors.Is(err, ErrRuntimeGate) {
		t.Fatalf("err = %v, want ErrRuntimeGate", err)
	}
	if use.ContainerID() != "" {
		t.Errorf("a refused start handed out container %q", use.ContainerID())
	}
	if readyRan || len(f.calls) != 1 || f.calls[0] != "runtime" {
		t.Errorf("after a refusal: ready ran = %v, calls = %v (want the runtime only)", readyRan, f.calls)
	}
	id, err := New(ctr, nil, nil).Start(context.Background(), provider.CrewConfig{ID: "crew-2"})
	if err == nil || id != "" {
		t.Fatalf("Start = %q, %v; want a refusal with no container", id, err)
	}
}
