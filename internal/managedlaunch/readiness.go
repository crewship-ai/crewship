package managedlaunch

import (
	"fmt"
	"net/url"
	"strings"
)

// Readiness describes observed evidence. It never grants launch authority.
type Readiness struct {
	AgentID             string   `json:"agent_id,omitempty"`
	State               string   `json:"state"`
	Path                string   `json:"path"`
	Installed           bool     `json:"installed"`
	OfflineStartup      bool     `json:"offline_startup"`
	Consent             bool     `json:"consent"`
	ManagedRequirements []string `json:"managed_requirements,omitempty"`
	Reasons             []string `json:"reasons,omitempty"`
	Next                []string `json:"next_steps,omitempty"`
}

const (
	Unknown        = "unknown"
	Installed      = "installed"
	OfflineStartup = "offline_startup"
	ShellVerified  = "shell_verified"
	Blocked        = "blocked"
)

func WithTools(adapter, profile string) bool { return adapter == "CODEX_CLI" && profile != "MINIMAL" }

func ReadinessPath(crew string) string {
	return "/api/v1/crews/" + url.PathEscape(crew) + "?codex_readiness=1"
}

type CrewReadiness struct {
	Codex *Readiness `json:"codex_readiness"`
}

func (r *Readiness) Summary() string {
	if r == nil || r.State == "" {
		return "Codex shell unknown. Provision the crew and check the server with crewship doctor --codex-crew <crew-id>."
	}
	parts := append([]string{fmt.Sprintf("Codex %s (%s).", r.State, r.Path)}, r.Reasons...)
	if len(r.ManagedRequirements) > 0 {
		parts = append(parts, "Managed launch requirements include "+strings.Join(r.ManagedRequirements, ", ")+".")
	}
	return strings.Join(append(parts, r.Next...), " ")
}

func ServerUIDError(uid int) error {
	if uid == 1001 || uid == 1002 {
		return fmt.Errorf("managed launch: server UID %d collides with agent/sidecar UID; use a dedicated server UID with the managed Docker overlay or a host-native installation", uid)
	}
	return nil
}
