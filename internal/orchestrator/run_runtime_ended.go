package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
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

// SettleLostCapture ends the record of a protected run whose result can never
// be read, and leaves its history to the drain of confirmed stops. The caller
// has proven with RunRuntimeEnded that nothing of the run is left. A stop that
// was under way is what ended it; otherwise its result is unknown.
func (o *Orchestrator) SettleLostCapture(ctx context.Context, run RunState) error {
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
		current.Status, current.StopOrigin = "error", DetachedConfirmedGoneOrigin
		if current.StopUnderWay() && current.StopRequest.Origin != "" {
			current.Status, current.StopOrigin = "cancelled", current.StopRequest.Origin
		}
		current.StopJournalPending, current.CommandMayFinish = true, false
		current.Output.Unprojected = LostCaptureReason
		current.LastActivity = time.Now()
		return json.Marshal(current)
	})
}
