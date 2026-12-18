package server

import (
	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/figcraft"
)

// FigCraft is registered whether or not its package is installed at start:
// the host resolves the document's qualified profile and its packaged engine
// on every call (bindCraftAgentGeneric → resolveDocument → EngineScoped), so a
// package an administrator installs while the server runs serves agents at
// once, and a document whose profile is missing is refused (feature_off).
// The tools stay off until the workspace flag craft_agent_tools_figcraft is on.
func init() {
	craftAgentBuilders = append(craftAgentBuilders, func(goapi.CraftNativeHTTPConfig) craftagent.Adapter {
		return &figcraft.Adapter{Engine: craftagent.ContextEngine}
	})
}
