package api

import "github.com/crewship-ai/crewship/internal/managedlaunch"

// codexReport keeps the codex_readiness read contract for existing clients.
// Tool-enabled Codex runs inside the crew container boundary on every
// supported server, so the report never blocks a selection.
func codexReport() *managedlaunch.Readiness {
	return &managedlaunch.Readiness{State: managedlaunch.Supported}
}
