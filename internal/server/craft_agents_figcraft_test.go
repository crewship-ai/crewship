package server

import (
	"testing"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// FigCraft's adapter is there before its package is: an administrator who
// installs FigCraft while the server runs must not need a restart for agents.
func TestFigCraftAgentToolsRegisterWithoutAStartupProfile(t *testing.T) {
	for name, cfg := range map[string]goapi.CraftNativeHTTPConfig{
		"no profile":   {},
		"with profile": {Profiles: map[string]goapi.CraftNativeDocumentProfile{craftapps.Fig: {Application: craftapps.Fig}}},
	} {
		a, ok := craftAgentRegistry(cfg, nil).Lookup(craftapps.Fig)
		if !ok || a.App() != craftapps.Fig || a.Handoff(craftagent.Document{}) != craftagent.HandoffLease {
			t.Fatalf("%s: %v %v", name, a, ok)
		}
	}
}

func TestCraftAgentRegistryBeforeAutoInstall(t *testing.T) {
	reg := craftAgentRegistry(goapi.CraftNativeHTTPConfig{}, nil)
	for _, app := range craftapps.Applications {
		if known, _ := craftapps.Lookup(app); app == craftapps.Sheet || known.NoAgents {
			continue
		}
		a, ok := reg.Lookup(app)
		if !ok || a.App() != app {
			t.Fatalf("missing adapter for %s", app)
		}
		if _, err := a.EngineTools(t.Context(), craftagent.Document{App: app}); err == nil {
			t.Errorf("%s served tools without an engine", app)
		}
	}
}
