package server

import (
	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/deckcraft"
)

// DeckCraft is registered before its package is installed, like FigCraft (craft_agents_figcraft.go). No
// release includes the package yet. The workspace flag craft_agent_tools_deckcraft is on by default.
func init() {
	craftAgentBuilders = append(craftAgentBuilders, func(goapi.CraftNativeHTTPConfig) craftagent.Adapter {
		return &deckcraft.Adapter{Engine: craftagent.ContextEngine}
	})
}
