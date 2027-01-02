package server

import (
	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftagent/pdfcraft"
)

// PdfCraft runs on the engine the document's pin names; the host binds it to
// every call (craftagent.EngineScoped) and passes the head's bytes. Its tools
// stay off until the workspace flag craft_agent_tools_pdfcraft is on.
func init() {
	craftAgentBuilders = append(craftAgentBuilders, func(goapi.CraftNativeHTTPConfig) craftagent.Adapter {
		return &pdfcraft.Adapter{Engine: craftagent.ContextEngine}
	})
}
