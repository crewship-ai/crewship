package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// runtimeEndTimeout covers the longest wait of the runtime's own call (the
// container's 30 s stop timeout and a second try). Giving up earlier would not
// help: the runtime goes on waiting, and holds the container, without us.
const runtimeEndTimeout = 45 * time.Second

// runtimeEndProof bounds the wait for a readable answer after that call.
const runtimeEndProof = 3 * time.Second

// ErrStoppedCommandMayFinish joins ErrExecutionStopConfirmed when the agent is
// gone but a command it had started could not be ended. The command may still
// finish, with its effects.
var ErrStoppedCommandMayFinish = errors.New("a command the agent had started may still finish")

// endsOnTerm lists the CLIs measured to end on SIGTERM within seconds. The
// runtime's call offers nothing stronger and holds every other exec in the
// container until the CLI is gone, so a CLI joins only after it was measured.
var endsOnTerm = map[string]bool{
	(claudeCodeAdapter{}).Name(): true,
	(opencodeAdapter{}).Name():   true,
	(codexAdapter{}).Name():      true,
}

// endRefusedRun ends the run's CLI through the runtime after the container's
// rules refused the signal from inside. It needs this server's own exec ID and
// never touches anything but that exec. mayFinish reports commands left behind.
func (o *Orchestrator) endRefusedRun(req AgentRunRequest, location RunLocation, execID string) (mayFinish bool, err error) {
	ender, ok := o.container.(provider.ExecEnder)
	if !ok || !endsOnTerm[req.CLIAdapter] || execID == "" || !o.runIsDirect(location.RunID) {
		return false, errors.Join(ErrStopUnsupported, ErrStopRefused)
	}
	ctx, cancel := context.WithTimeout(context.Background(), runtimeEndTimeout)
	defer cancel()
	o.recordStopEnding(location.RunID)
	err = ender.EndExec(ctx, location.ContainerID, execID)
	if errors.Is(err, errors.ErrUnsupported) {
		return false, errors.Join(ErrStopUnsupported, ErrStopRefused)
	}
	if err != nil {
		return false, fmt.Errorf("the runtime did not end the agent: %w", err)
	}
	// Its signal reached the agent, whatever the look below can read: an end
	// proven only later is still this stop's.
	o.noteStopDelivered(location.RunID)
	// The runtime's word is no proof. Look for the recorded process, by number
	// and start time, without sending anything.
	mayFinish, err = o.runLeftover(ctx, location)
	if mayFinish {
		o.noteCommandsLeft(location.RunID)
	}
	return mayFinish, err
}

// runLeftover reports whether commands of a run outlived its CLI. It fails
// unless the CLI is proven gone.
func (o *Orchestrator) runLeftover(ctx context.Context, location RunLocation) (bool, error) {
	for deadline := time.Now().Add(runtimeEndProof); ; {
		out, err := o.probeExec(ctx, location.ContainerID,
			runTreeStopProbe(directRunPIDFile(location.RunID), agentHomeDir(location.AgentSlug, location.RunID), noStopSignal, o.knownRunTree(location.RunID), o.knownManagedRunLocation(location))+"echo UNKNOWN")
		if err != nil {
			return false, fmt.Errorf("look for the agent's process: %w", err)
		}
		switch out = o.rememberRunTree(location.RunID, out); {
		case out == "ABSENT":
			return false, nil
		case out == "PRESENT" && !o.runCLIAlive(location.RunID):
			return true, nil
		case out == "PRESENT":
			return false, errors.New("the agent's process is still there")
		case time.Now().After(deadline):
			return false, errStopProbeUnknown
		}
		time.Sleep(100 * time.Millisecond) // an ended process may not be collected yet
	}
}

func (o *Orchestrator) runIsRecorded(runID string) bool {
	e := o.stopEscalationFor(runID)
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.recorded || e.direct
}

func (o *Orchestrator) noteRunCommand(runID string, argv []string) {
	e := o.stopEscalationFor(runID)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.direct = isDirectRunCommand(argv)
}

func (o *Orchestrator) runIsDirect(runID string) bool {
	e := o.stopEscalationFor(runID)
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.direct
}

func (o *Orchestrator) runCLIAlive(runID string) bool {
	e := o.stopEscalationFor(runID)
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cliAlive
}
