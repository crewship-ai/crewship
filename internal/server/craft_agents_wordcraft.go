package server

import (
	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/wordcraft"
)

// WordCraft runs on the engine the document's pin names; the host binds it
// to every call (craftagent.EngineScoped) and passes the head's bytes.
func init() {
	craftAgentBuilders = append(craftAgentBuilders, func(goapi.CraftNativeHTTPConfig) craftagent.Adapter {
		return &wordcraft.Adapter{Engine: craftagent.ContextEngine}
	})
}
