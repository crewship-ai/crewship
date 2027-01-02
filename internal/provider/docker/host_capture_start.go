package docker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/moby/moby/client"
)

// HostCaptureStartEnded reports whether the container start that authority was
// issued for is over, because the same container has been started again since.
// Every process of the earlier start ended with it. Stopping alone does not
// change the start, and neither does a pause. Anything that leaves the start in
// doubt is an error, never an end.
func (p *Provider) HostCaptureStartEnded(ctx context.Context, authority json.RawMessage, containerID string) (bool, error) {
	var a hostCaptureAuthority
	if err := json.Unmarshal(authority, &a); err != nil || a.Version != 1 || a.ContainerID == "" || a.ContainerID != containerID {
		return false, errors.New("host capture authority does not match the container")
	}
	admitted, ok := containerStart(a.StartedAt)
	if !ok {
		return false, errors.New("host capture authority names no container start")
	}
	insp, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return false, err
	}
	if insp.Container.ID != a.ContainerID || insp.Container.State == nil {
		return false, errors.New("inspected container is not the one of the host capture")
	}
	current, ok := containerStart(insp.Container.State.StartedAt)
	if !ok {
		return false, errors.New("container reports no start")
	}
	return !current.Equal(admitted), nil
}

// containerStart parses a reported start. A container that never started has
// the zero time, which names none.
func containerStart(value string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, value)
	return at, err == nil && at.Year() > 1
}
