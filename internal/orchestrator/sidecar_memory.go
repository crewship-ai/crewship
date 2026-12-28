package orchestrator

import (
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/memory"
)

// crewServiceMemory is the memory configuration the crew's shared sidecar is
// started with. The sidecar outlives the run that starts it and serves every
// member, so this follows the crew: memory is on when any member has it on,
// even if the starting run itself may use none (attached artifacts, a private
// run) or its agent has memory off. What one run may use is decided for that
// run: its tools by sidecarContext, its direct calls by the host.
func crewServiceMemory(req AgentRunRequest) *SidecarMemoryConfig {
	on := req.MemoryEnabled || req.agentMemory
	for _, m := range req.CrewMembers {
		on = on || m.MemoryEnabled
	}
	if !on {
		return nil
	}
	cfg := &SidecarMemoryConfig{
		TrustedStorageRoot: "/crew",
		Enabled:            true,
		SkipAgentIndex:     !req.MemoryEnabled && !req.agentMemory,
		BasePath:           path.Join("/crew", "agents", req.AgentSlug, ".memory"),
		AgentSlug:          req.AgentSlug,
		AgentRole:          strings.ToLower(req.AgentRole),
	}
	if req.CrewID != "" {
		// Container path: handed to the in-container sidecar.
		cfg.CrewMemoryPath = memory.ContainerCrewMemoryRoot
	}
	return cfg
}
