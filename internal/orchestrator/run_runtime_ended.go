package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/runoutput"
)

// hostCaptureStarts is implemented by a provider that can tell one start of a
// container from the next.
type hostCaptureStarts interface {
	HostCaptureStartEnded(ctx context.Context, authority json.RawMessage, containerID string) (bool, error)
}

// RunRuntimeEnded reports whether no process of run can be left: its container
// is gone, or the start it was launched into has ended and the container runs
// again. Only a protected run knows its start. An error is no evidence.
func RunRuntimeEnded(ctx context.Context, container provider.ContainerProvider, run RunState) (bool, error) {
	if container == nil || run.ContainerID == "" {
		return false, nil
	}
	absent, err := ContainerRuntimeAbsent(ctx, container, run.ContainerID)
	if err != nil || absent || run.Output == nil || run.Output.Version != 2 || len(run.Output.Authority) == 0 {
		return absent, err
	}
	starts, ok := container.(hostCaptureStarts)
	if !ok {
		return false, nil
	}
	return starts.HostCaptureStartEnded(ctx, run.Output.Authority, run.ContainerID)
}

// LostCaptureReason is recorded for a protected run that ended without a result
// anybody can read.
const LostCaptureReason = "capture_lost"

// CaptureUnreadable reports whether err only kept a capture from being read, so
// that a later attempt may succeed: no permission, no free file, a failing disk.
// A missing or damaged file is no such error.
func CaptureUnreadable(err error) bool {
	var path *fs.PathError
	return errors.As(err, &path) && !errors.Is(err, fs.ErrNotExist)
}

// ErrEndedCaptureUnreadable reports a stop that found the run ended, but could
// not read whether it left a finished reply.
var ErrEndedCaptureUnreadable = errors.New("the run has ended, but its result cannot be read now")

// RunEndedWithoutCapture reports whether the agent of a protected run has ended
// although its capture is unreadable, damaged or missing. The runtime has to say that its exact
// execution is over. One that was stopped by force needs the confirmed end of
// its process tree as well, as the capture itself would. What the agent had left
// running is not ruled out. Without a usable identity file the execution is the
// one the run record names; a file that names another one proves nothing.
//
// A stop may have been refused, as some hosts do with its signal. It is never
// confirmed then, and the agent works on until it ends by itself. So the end of
// its execution counts as well, but only when a look finds nothing of the run.
func (o *Orchestrator) RunEndedWithoutCapture(ctx context.Context, run RunState) (bool, error) {
	ended, _, err := o.runEndedWithoutCapture(ctx, run, false)
	return ended, err
}

// runEndedWithoutCapture also says why a run is not known to have ended. once is
// for a caller that asks again later: what was just ended gets no time to go.
func (o *Orchestrator) runEndedWithoutCapture(ctx context.Context, run RunState, once bool) (ended bool, why string, err error) {
	directory, err := o.hostRunDirectoryInRoot(run)
	if err != nil {
		return false, "", err
	}
	execID := run.ExecID
	identity, err := runoutput.ReadHostIdentity(directory)
	if err == nil {
		if !hostIdentityMatches(identity, run) {
			return false, "", errors.New("retained host provider identity mismatched")
		}
		execID = identity.ExecID
	}
	capability, ok := o.container.(hostCaptureProvider)
	if execID == "" || !ok {
		return false, "its execution is not recorded", nil
	}
	_, confirmed, err := hostStop(directory, execID)
	if err != nil || confirmed {
		return confirmed, "", err
	}
	running := false
	observer, closer, err := capability.RestoreHostCapture(hostRestoreInput(directory, run), execID)
	if err == nil {
		running, _, err = observer.Inspect(ctx, execID)
		_ = closer.Close()
	}
	if errors.Is(err, provider.ErrExecNotFound) {
		if gone, goneErr := o.forgottenRunEnded(ctx, run, once); !gone {
			return false, "", errors.Join(err, goneErr)
		}
		err = nil
	}
	if err != nil || running {
		return false, agentStillRuns, err
	}
	// Read again: a stop that began meanwhile may have killed only the leader,
	// like one that is not confirmed.
	requested, confirmed, err := hostStop(directory, execID)
	if err != nil || confirmed || !requested {
		return err == nil, "", err
	}
	if !ValidRunID(run.ID) || !o.runLookFindsNothing(ctx, run, once) {
		return false, "its stop is not confirmed, and " + heldByLook, nil
	}
	return true, "", nil
}

// hostStop reads whether a stop of the execution was requested and confirmed.
func hostStop(directory, execID string) (requested, confirmed bool, err error) {
	if requested, err = runoutput.HostStopRequested(directory); err != nil || !requested {
		return false, false, err
	}
	confirmed, err = runoutput.HostStopConfirmed(directory, execID)
	return true, confirmed, err
}

const agentStillRuns = "its agent still runs"

const heldByLook = "a look into its container did not rule out that something of it still runs"

// runLookFindsNothing looks into the container of run for any process that could
// be of it.
func (o *Orchestrator) runLookFindsNothing(ctx context.Context, run RunState, once bool) bool {
	ctx, cancel := context.WithTimeout(ctx, leftoverLookTimeout)
	defer cancel()
	look := lookAtExecs + LeftProcessProbe(run.ID, "/proc")
	if once {
		out, err := o.probeExec(ctx, run.ContainerID, look)
		return err == nil && strings.TrimSpace(out) == "NOTHING"
	}
	return o.lookFindsNothing(ctx, run.ContainerID, look)
}

// RunEndedLeavingNothing is RunEndedWithoutCapture for a run in a container that
// runs on, with a look that must also find no process it could have left. why
// tells a person what keeps a run from being over.
func (o *Orchestrator) RunEndedLeavingNothing(ctx context.Context, run RunState) (ended bool, why string, err error) {
	if !ValidRunID(run.ID) {
		return false, "its record names no run", nil
	}
	if ended, why, err := o.runEndedWithoutCapture(ctx, run, true); err != nil || !ended {
		return false, why, err
	}
	if !o.runLookFindsNothing(ctx, run, true) {
		return false, heldByLook, nil
	}
	return true, "", nil
}

// forgottenRunEnded reports whether a protected run has ended whose execution the
// runtime no longer knows. That alone proves nothing, as a restarted daemon may
// forget one that still runs. So the start the run was launched into has to run
// still, and a look into it must find no process that could be of the run.
func (o *Orchestrator) forgottenRunEnded(ctx context.Context, run RunState, once bool) (bool, error) {
	starts, ok := o.container.(hostCaptureStarts)
	if !ok || !ValidRunID(run.ID) {
		return false, nil
	}
	status, err := o.container.ContainerStatus(ctx, run.ContainerID)
	if err != nil || status == nil || status.ID != run.ContainerID || status.State != "running" {
		return false, err
	}
	if over, err := starts.HostCaptureStartEnded(ctx, run.Output.Authority, run.ContainerID); err != nil || over {
		return false, err
	}
	return o.runLookFindsNothing(ctx, run, once), nil
}

// SettleLostCapture ends the record of a protected run whose result can never
// be read, and leaves its history to the drain of confirmed stops. The caller
// has proven the end of the agent; mayFinish says that something it had started
// may still run. A stop that
// was under way is what ended it; otherwise its result is unknown.
func (o *Orchestrator) SettleLostCapture(ctx context.Context, run RunState, mayFinish bool) error {
	return o.endCaptureRecord(ctx, run, func(current *RunState) {
		current.Status, current.StopOrigin = "error", DetachedConfirmedGoneOrigin
		if current.StopUnderWay() && current.StopRequest.Origin != "" {
			current.Status, current.StopOrigin = "cancelled", current.StopRequest.Origin
		}
		current.StopJournalPending, current.CommandMayFinish = true, mayFinish
		current.Output.Unprojected = LostCaptureReason
	})
}

// EndUnverifiedCapture ends the record of a protected run that left no result
// and whose owner cannot be verified, for reason. It leaves no history: nobody
// can say whose that would be. The caller has proven the end of the run.
func (o *Orchestrator) EndUnverifiedCapture(ctx context.Context, run RunState, reason string) error {
	return o.endCaptureRecord(ctx, run, func(current *RunState) {
		if current.Status == "running" {
			current.Status = "error"
		}
		if current.Output.Unprojected == "" {
			current.Output.Unprojected = reason
		}
	})
}

func (o *Orchestrator) endCaptureRecord(ctx context.Context, run RunState, end func(*RunState)) error {
	o.runRecoveryMu.Lock()
	defer o.runRecoveryMu.Unlock()
	if _, owned := o.agentRuns.Load(run.ID); owned {
		return fmt.Errorf("%w: local invocation still owns outcome", ErrHostCaptureUnconfirmed)
	}
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return errors.New("settling a lost capture requires atomic state")
	}
	return atomic.Update(ctx, "agent_runs", run.ID, func(raw []byte) ([]byte, error) {
		if len(raw) == 0 {
			return nil, errors.New("protected run disappeared before settlement")
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if !SameRecoveredIdentity(current, run) {
			return nil, errors.New("protected run changed before settlement")
		}
		end(&current)
		current.LastActivity = time.Now()
		return json.Marshal(current)
	})
}
