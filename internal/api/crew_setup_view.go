package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"sort"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// A crew's devcontainer_config and mise_config hold commands, environment
// values and feature options as free text, and any of them can carry a secret.
// Of the people, only those who may change the crew's settings are given them.
// Everyone who can see the crew gets crewEnvironmentSummary instead. This does
// not cover the internal token of the crew itself, which reads all of it.

// crewEnvironmentSummary is what a reader needs to know about a crew's
// environment. It is built from known fields and never quotes a command, an
// environment value, a feature option or a mount.
type crewEnvironmentSummary struct {
	// ConfigurationVisible is false when the full configuration was left out
	// of this response. A missing field alone could also mean "not set".
	ConfigurationVisible bool `json:"configuration_visible"`
	// Configured is false when the crew runs on the server's default.
	Configured bool              `json:"configured"`
	Privileged bool              `json:"privileged"`
	Features   []string          `json:"features"`
	Tools      []crewSummaryTool `json:"tools"`
}

type crewSummaryTool struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

var (
	plainFeatureRef  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9._-]+)+(:[A-Za-z0-9._-]+)?(@sha256:[a-f0-9]{64})?$`)
	plainToolName    = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9@:/._-]{0,127}$`)
	plainToolVersion = regexp.MustCompile(`^[0-9]+([.][0-9A-Za-z]+)*([-+][0-9A-Za-z.]+)?$|^(latest|lts|stable|nightly)$`)
)

// readableFeatureRef keeps an ordinary registry reference. A local path or an
// address says only that it is a custom feature, not where it comes from.
func readableFeatureRef(ref string) string {
	if plainFeatureRef.MatchString(ref) {
		return ref
	}
	return "custom feature"
}

func summarizeCrewEnvironment(config, mise *string, visible bool) *crewEnvironmentSummary {
	raw := derefStr(config)
	out := &crewEnvironmentSummary{ConfigurationVisible: visible, Configured: !database.CrewDevcontainerIsDefaulted(raw, config != nil),
		Features: []string{}, Tools: []crewSummaryTool{}}
	effective := database.EffectiveCrewDevcontainerConfig(raw, config != nil)
	// The same reading the runtime uses to start the container.
	out.Privileged = devcontainer.ParseConfigSecurity(effective).Privileged
	if cfg, err := devcontainer.ParseBytes([]byte(effective)); err == nil {
		for ref := range cfg.Features {
			out.Features = append(out.Features, readableFeatureRef(ref))
		}
		sort.Strings(out.Features)
	}
	if m := derefStr(mise); m != "" {
		if cfg, err := devcontainer.ParseMiseConfig(m); err == nil {
			for name, version := range cfg.Tools {
				if !plainToolName.MatchString(name) {
					name = "custom tool"
				}
				if !plainToolVersion.MatchString(version) {
					version = ""
				}
				out.Tools = append(out.Tools, crewSummaryTool{Name: name, Version: version})
			}
			sort.Slice(out.Tools, func(i, j int) bool { return out.Tools[i].Name < out.Tools[j].Name })
		}
	}
	return out
}

// show fills the public fields from the stored ones. A response that skips it
// carries no configuration at all.
func (c *crewResponse) showEnvironment(visible bool) {
	c.Environment = summarizeCrewEnvironment(c.storedDevcontainer, c.storedMise, visible)
	c.DevcontainerConfig, c.MiseConfig = nil, nil
	if visible {
		c.DevcontainerConfig, c.MiseConfig = c.storedDevcontainer, c.storedMise
	}
}

// mayReadCrewSetup is the gate of PATCH /crews/{crewId}: OWNER and ADMIN, or a
// person who was given this crew to manage.
func mayReadCrewSetup(ctx context.Context, db *sql.DB, r *http.Request, crewID string) (bool, error) {
	if canRole(RoleFromContext(r.Context()), "manage") {
		return true, nil
	}
	u := UserFromContext(r.Context())
	if u == nil {
		return false, nil
	}
	err := (access.Store{DB: db}).CrewManage(ctx, u.ID, WorkspaceIDFromContext(r.Context()), crewID)
	if errors.Is(err, access.ErrDenied) {
		return false, nil
	}
	return err == nil, err
}
