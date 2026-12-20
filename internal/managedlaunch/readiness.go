package managedlaunch

import (
	"errors"
	"net/url"
	"os"
	"strings"
)

func WithTools(adapter, profile string) bool { return adapter == "CODEX_CLI" && profile != "MINIMAL" }

// This is a release support decision. It makes no claim about kernel namespaces
// or about native installations with the same numeric UID.
var ErrCodexDocker = errors.New("Crewship 1.0 does not support Codex with tools on the default Docker server (UID 1001). Choose Claude Code, use Codex with MINIMAL, or use a qualified native installation.")

func CodexHostError() error {
	return codexHostError(os.Geteuid(), os.Stat)
}
func codexHostError(uid int, stat func(string) (os.FileInfo, error)) error {
	if uid == 1001 {
		for _, marker := range []string{"/usr/local/bin/crewship-entrypoint", "/.dockerenv", "/run/.containerenv"} {
			if _, err := stat(marker); err == nil {
				return ErrCodexDocker
			}
		}
	}
	return nil
}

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
	// Only the legacy override depends on consent. Host blocks always apply.
	RequiresConsent bool     `json:"requires_consent,omitempty"`
	State           string   `json:"state"`
	Reasons         []string `json:"reasons,omitempty"`
}

const Blocked = "blocked"

func (r *Readiness) Summary() string {
	if r != nil && r.State == Blocked {
		return "Codex shell blocked. " + strings.Join(r.Reasons, " ")
	}
	return "Codex shell unknown. Server support alone does not verify shell execution."
}

// CheckCodexHost rejects unsupported runs before provisioning or approvals.
func CheckCodexHost(adapter, profile string) error {
	if WithTools(adapter, profile) {
		return CodexHostError()
	}
	return nil
}
