package orchestrator

import (
	"context"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// containerGonePolls bounds how long a signal death waits for the runtime to
// report the container's end. An exec killed with its container returns as
// soon as the process dies, which can be a moment before inspect stops saying
// "running".
var (
	containerGonePolls    = 4
	containerGoneInterval = 250 * time.Millisecond
)

// containerGoneAfterExit reports whether the crew container was positively
// seen not running after the agent's exec exited with exitCode. A stopped or
// dead container, one that is stopping, or one the provider no longer knows
// counts. A running container, an inspect error or a missing provider is "not
// gone": a stop is never claimed without evidence.
//
// The answer only explains a run that has already failed. It is no proof that
// the container's processes ended (containerRuntimeAbsent is), which is why a
// stop still in progress is enough and its grace period is not waited out.
//
// A signal death (exit > 128: SIGKILL 137, SIGTERM 143) is the one case where
// the container may still be on its way down, so that case looks a few times.
func (o *Orchestrator) containerGoneAfterExit(ctx context.Context, containerID string, exitCode int) bool {
	if o.container == nil || containerID == "" || exitCode == 0 {
		return false
	}
	// The run's context may already be over; this is bookkeeping about how it
	// ended, so it keeps the values and drops the cancellation.
	ctx = context.WithoutCancel(ctx)
	polls := 1
	if exitCode > 128 {
		polls = containerGonePolls
	}
	for i := 0; i < polls; i++ {
		if i > 0 {
			time.Sleep(containerGoneInterval)
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		status, err := o.container.ContainerStatus(probeCtx, containerID)
		cancel()
		if errors.Is(err, provider.ErrContainerNotFound) {
			return true
		}
		if err != nil || status == nil {
			return false
		}
		if status.State == "stopping" || status.State == "stopped" || status.State == "error" {
			return true
		}
	}
	return false
}
