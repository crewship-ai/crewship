package server

import (
	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
)

// CadCraft runs on the engine the document's pin names; the host binds it to
// every call (craftagent.EngineScoped). Its tools stay off until the
// workspace flag craft_agent_tools_cadcraft is on.
func init() {
	craftAgentBuilders = append(craftAgentBuilders, func(goapi.CraftNativeHTTPConfig) craftagent.Adapter {
		return &cadcraft.Adapter{Engine: craftagent.ContextEngine}
	})
}
