package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// RecordRecoveredAbsence publishes a confirmed probe result only if the same
// recovered identity is still running and no local invocation owns it. The
// caller establishes runtime absence outside the admission lock.
func (o *Orchestrator) RecordRecoveredAbsence(ctx context.Context, key string, expected RunState) (bool, error) {
	nothingLeft := expected.StopUnderWay() && o.runLeftNothing(ctx, expected)
	o.runRecoveryMu.Lock()
	defer o.runRecoveryMu.Unlock()
	if _, owned := o.agentRuns.Load(expected.ID); owned {
		return false, nil
	}
	atomic, ok := o.state.(provider.AtomicStateProvider)
	if !ok {
		return false, fmt.Errorf("state provider cannot atomically record recovered absence")
	}
	changed := false
	err := atomic.Update(ctx, "agent_runs", key, func(raw []byte) ([]byte, error) {
		if raw == nil {
			return nil, nil
		}
		var current RunState
		if err := json.Unmarshal(raw, &current); err != nil {
			return nil, err
		}
		if current.Status != "running" || current.Output != nil || !SameRecoveredIdentity(current, expected) {
			return raw, nil
		}
		current.LastActivity = time.Now()
		current.recoveredEnd(nothingLeft)
		data, err := json.Marshal(current)
		if err == nil {
			changed = true
		}
		return data, err
	})
	return changed && err == nil, err
}

// RecoveredEnd is run as RecordRecoveredAbsence records it, without a look at
// what the run may have left.
func RecoveredEnd(run RunState) RunState {
	run.recoveredEnd(false)
	return run
}

// SameRecoveredIdentity prevents an old probe from acting on a replaced record.
func SameRecoveredIdentity(a, b RunState) bool {
	return a.ID == b.ID && a.CrewID == b.CrewID && a.MissionID == b.MissionID && a.WorkspaceID == b.WorkspaceID && a.AgentID == b.AgentID && a.ContainerID == b.ContainerID &&
		a.AgentSlug == b.AgentSlug && a.StartedAt.Equal(b.StartedAt) && sameRunOutput(a.Output, b.Output)
}

func sameRunOutput(a, b *RunOutputState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Endpoint == b.Endpoint && bytes.Equal(a.Authority, b.Authority) && a.Version == b.Version && a.Directory == b.Directory && a.Adapter == b.Adapter && a.Deadline.Equal(b.Deadline)
}
