package api

import (
	"path"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

func TestAuditGeneratedConfigPolicy(t *testing.T) {
	for _, name := range ProtectedAgentConfigRelPaths() {
		t.Run(name, func(t *testing.T) {
			for _, scope := range []string{"", path.Join(orchestrator.ContainerRunOutputSegment, "audit-a")} {
				candidate := path.Join("crew", "writer", scope, name)
				if !isProtectedAgentConfigPath("crew", "writer", candidate) {
					t.Errorf("agent policy missed %q", scope)
				}
				if !IsProtectedCrewConfigPath("crew", candidate) {
					t.Errorf("crew policy missed %q", scope)
				}
			}
			ordinary := path.Join("crew", "writer", "runs", "audit-a", "docs", name)
			if isProtectedAgentConfigPath("crew", "writer", ordinary) || IsProtectedCrewConfigPath("crew", ordinary) {
				t.Error("ordinary document was classified as generated")
			}
		})
	}
}
