package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// WithoutMemory is for a run a human message bound to attached artifacts, and
// for a run without a person that may reach artifacts (WithArtifactRun): it
// reads no memory (agent, crew, workspace, episodic recall) and is offered no
// memory tools, so what it reads in those artifacts cannot become memory that
// another person's chat later sees. The chat itself is unchanged: its stream,
// history and answer. The server refuses such a run's memory writes as well;
// this is the half that does not offer them.
func (r AgentRunRequest) WithoutMemory() AgentRunRequest {
	r.withoutMemory = true
	r.agentMemory = r.agentMemory || r.MemoryEnabled
	r.MemoryEnabled = false
	return r
}

// WithArtifactRun hands a run without a person the artifact capability the host
// minted for it. Such a run reads no memory: whoever may write to the agent's or
// the crew's memory could otherwise steer what it does with another person's
// access. "" (it reaches no artifact) changes nothing.
func (r AgentRunRequest) WithArtifactRun(capability string) AgentRunRequest {
	if capability == "" {
		return r
	}
	r.ArtifactRunCapability = capability
	return r.WithoutMemory()
}

type memoryWithheldKey struct{}

// memoryWithheld reports whether the run in ctx is offered no memory.
func memoryWithheld(ctx context.Context) bool {
	v, _ := ctx.Value(memoryWithheldKey{}).(bool)
	return v
}

// memoryContext carries the choice to everything the run sets up from ctx
// (the MCP writers ask memorySinkReady).
func (r AgentRunRequest) memoryContext(ctx context.Context) context.Context {
	if !r.withoutMemory {
		return ctx
	}
	return context.WithValue(ctx, memoryWithheldKey{}, true)
}

// SetChatWithArtifacts installs the check whether a run's chat worked with
// artifacts, asked when its prompt is assembled.
func (o *Orchestrator) SetChatWithArtifacts(check func(ctx context.Context, runID string) (bool, error)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.chatWithArtifacts = check
}

// savesMemoryOnRequest reports whether the run is told to save to memory only
// what a person asks for: its chat worked with artifacts, or that cannot be
// told. Without an installed check (tests, tools) the ordinary text applies.
func (o *Orchestrator) savesMemoryOnRequest(ctx context.Context, req AgentRunRequest) bool {
	o.mu.RLock()
	check := o.chatWithArtifacts
	o.mu.RUnlock()
	if check == nil {
		return false
	}
	if req.RunID == "" {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	worked, err := check(ctx, req.RunID)
	if err != nil {
		o.loggerForRun(req).Warn("chat artifact lookup failed; memory is saved only on request", "error", err)
		return true
	}
	return worked
}

// RunMemoryRevision returns the immutable permission captured at dispatch.
// Zero never grants access, including for records from before this field existed.
func (o *Orchestrator) RunMemoryRevision(ctx context.Context, workspaceID, agentID, runID string) (int64, error) {
	if o.state == nil || runID == "" {
		return 0, errors.New("run state unavailable")
	}
	raw, err := o.state.Get(ctx, "agent_runs", runID)
	if err != nil {
		return 0, err
	}
	var r RunState
	if err := json.Unmarshal(raw, &r); err != nil {
		return 0, err
	}
	if r.ID != runID || r.AgentID != agentID || r.WorkspaceID != workspaceID {
		return 0, errors.New("memory run identity mismatch")
	}
	if !r.MemoryAllowed {
		return 0, nil
	}
	return r.MemoryRevision, nil
}
