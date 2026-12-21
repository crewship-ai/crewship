package managedlaunch

import (
	"net/url"
	"strings"
)

func WithTools(adapter, profile string) bool { return adapter == "CODEX_CLI" && profile != "MINIMAL" }

func ReadinessPath(crew string) string {
	if crew == "" {
		return "/api/v1/crews?codex_readiness=new"
	}
	return "/api/v1/crews/" + url.PathEscape(crew) + "?codex_readiness=1"
}

type CrewReadiness struct {
	Codex *Readiness `json:"codex_readiness"`
}
type Readiness struct {
	// Set only by older servers that required crew consent for Codex tools;
	// servers with the crew container boundary never set it. Clients still
	// honour it when they talk to an older server.
	RequiresConsent bool     `json:"requires_consent,omitempty"`
	State           string   `json:"state"`
	Reasons         []string `json:"reasons,omitempty"`
}

// Blocked is still reported by servers released before the crew container
// boundary; clients keep handling it. Supported is the current server answer.
const (
	Blocked   = "blocked"
	Supported = "supported"
)

func (r *Readiness) Summary() string {
	if r != nil && r.State == Blocked {
		return "Codex shell blocked. " + strings.Join(r.Reasons, " ")
	}
	if r != nil && r.State == Supported {
		return "Codex runs tools inside the crew container, like Claude Code."
	}
	return "Codex shell unknown. Server support alone does not verify shell execution."
}
