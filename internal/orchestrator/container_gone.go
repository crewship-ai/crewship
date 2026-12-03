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
// seen not running after the agent's exec exited with exitCode. Only a
// stopped or dead container, or one the provider no longer knows, counts. A
// running container, an inspect error or a missing provider is "not gone":
// a stop is never claimed without evidence.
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
		if status.State == "stopped" || status.State == "error" {
			return true
		}
	}
	return false
}

// lostExecStillAlive settles an exec whose stream ended with an inspect that
// says "not running" but carries no real exit status (a negative code). Podman
// answers that way once it has lost track of an exec session, for example
// after the container's network was disconnected and reconnected, while the
// agent CLI keeps running inside. Taking that answer as an exit released the
// run's slot and left the process working unobserved next to the next run.
//
// The run's own liveness probe decides: alive, or unable to tell, is "still
// running", which sends the caller down the path that stops the process and
// confirms it. Only a positive "absent" lets the unknown exit stand.
func (o *Orchestrator) lostExecStillAlive(ctx context.Context, location RunLocation) bool {
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	alive, err := o.RunIsAliveAt(probeCtx, location)
	return alive || err != nil
}
