package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// Record every runtime escape hatch the save path honours (privileged, added
// capabilities, init, host/volume mounts), never the raw runtime config which
// may also contain private environments, commands or registry addresses.
// remoteUser is not recorded: Validate admits only the fixed agent user.
func crewPrivilegeAudit(raw string) map[string]any {
	facts := map[string]any{"privileged": false, "cap_add": []string{}, "init": false, "mounts": []devcontainer.FeatureMount{}}
	if strings.TrimSpace(raw) == "" {
		return facts
	}
	cfg, err := devcontainer.ParseBytes([]byte(raw))
	if err != nil {
		return map[string]any{"stored_config_invalid": true}
	}
	capabilities := make([]string, 0, len(cfg.CapAdd))
	for _, capability := range cfg.CapAdd {
		capabilities = append(capabilities, devcontainer.NormalizeCapability(capability))
	}
	sort.Strings(capabilities)
	mounts := append([]devcontainer.FeatureMount{}, cfg.Mounts...)
	sort.Slice(mounts, func(i, j int) bool {
		if mounts[i].Target != mounts[j].Target {
			return mounts[i].Target < mounts[j].Target
		}
		return mounts[i].Source < mounts[j].Source
	})
	facts["privileged"], facts["cap_add"], facts["init"], facts["mounts"] = cfg.Privileged, capabilities, cfg.Init, mounts
	return facts
}

// crewEscalation is the part of crewPrivilegeAudit that grants the crew
// container more than the default: privileged mode, added capabilities and
// mounts. init is left out; every crew container runs with an init process.
func crewEscalation(raw string) (string, bool) {
	facts := crewPrivilegeAudit(raw)
	delete(facts, "init")
	empty := facts["privileged"] == false
	if caps, ok := facts["cap_add"].([]string); !ok || len(caps) != 0 {
		empty = false
	}
	if mounts, ok := facts["mounts"].([]devcontainer.FeatureMount); !ok || len(mounts) != 0 {
		empty = false
	}
	encoded, _ := json.Marshal(facts)
	return string(encoded), empty
}

// canSetCrewEscalation reports whether the caller may store a configuration
// whose privileged mode, capabilities or mounts differ from previous (the
// stored configuration, "" for a new crew). Removing them, or leaving them
// unchanged, needs no more than the crew edit itself. Adding or changing them
// is reserved to the workspace OWNER and instance administrators: a crew
// Manage grant or the ADMIN role is not enough, because privileged mode
// reaches beyond the workspace.
func canSetCrewEscalation(r *http.Request, db *sql.DB, previous, next string) bool {
	want, empty := crewEscalation(next)
	if empty {
		return true
	}
	if have, _ := crewEscalation(previous); previous != "" && have == want {
		return true
	}
	return RoleFromContext(r.Context()) == "OWNER" || isInstanceAdmin(r, db)
}
