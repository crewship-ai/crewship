package server

import (
	"log/slog"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftagent"
)

// Register adapters before automatic package installation. The host resolves
// the document's qualified profile and binds its engine on every call, so a
// missing or disabled package cannot be used even with a registered adapter.
type craftAgentBuilder func(cfg goapi.CraftNativeHTTPConfig) craftagent.Adapter

var craftAgentBuilders []craftAgentBuilder

// craftAgentRegistry registers every adapter that builds. GridCraft has no
// builder: its host path is bound per call (internal/api/craft_agent_tools.go).
func craftAgentRegistry(cfg goapi.CraftNativeHTTPConfig, logger *slog.Logger) *craftagent.Registry {
	reg := &craftagent.Registry{}
	for _, build := range craftAgentBuilders {
		adapter := build(cfg)
		if adapter == nil {
			continue
		}
		if err := reg.Register(adapter); err != nil && logger != nil {
			logger.Error("craft agent adapter not registered", "app", adapter.App(), "error", err)
		}
	}
	return reg
}
