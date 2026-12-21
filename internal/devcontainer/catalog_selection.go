package devcontainer

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// WithCatalogSelection carries the pre-merge decision into a build-only
// backend. A literal customer pin can look identical after mise expansion.
func WithCatalogSelection(plan AdapterCLIPlan) ProvisionOption {
	return func(o *provisionOpts) { o.catalog = plan.Catalog }
}

// Read the already captured probe files in the Dockerfile. A build-only
// engine has no stopped-container reader. Never fabricate an inventory or
// mark the optional offline qualification as passed on this path.
func catalogBuildCheck(selection []AdapterCLI) string {
	var script strings.Builder
	for _, cli := range selection {
		forms := []string{cli.Version, "v" + cli.Version}
		switch cli.Binary {
		case "codex", "opencode":
			prefix := map[string]string{"codex": "codex-cli ", "opencode": "opencode "}[cli.Binary]
			forms = append(forms, prefix+cli.Version, prefix+"v"+cli.Version)
		case "claude":
			forms = append(forms, cli.Version+" (Claude Code)", "v"+cli.Version+" (Claude Code)")
		}
		for i, s := range forms {
			forms[i] = shellQuote(s)
		}
		file := shellQuote(toolchainDirectory + "/" + cli.Binary)
		message := shellQuote(fmt.Sprintf("%s expected %s, observed unknown or different version. Check the installer and rebuild the environment.", cli.Binary, cli.Version))
		// Trim surrounding whitespace (including a CR) the way the Go
		// inventory parser does; a multi-line value still matches nothing.
		fmt.Fprintf(&script, `test "$(cat %s.status)" = 0 || { echo %s >&2; exit 1; }
v=$(cat %s.version); v=${v%%"${v##*[![:space:]]}"}; v=${v#"${v%%%%[![:space:]]*}"}
case "$v" in %s) ;; *) echo %s >&2; exit 1 ;; esac
`, file, message, file, strings.Join(forms, "|"), message)
	}
	return script.String()
}

func observedRelease(inv *ToolchainInventory, image, binary string) string {
	if !dockerutil.IsLocalImageID(image) || inv == nil || inv.ImageID != image || inv.SchemaVersion != 1 || inv.Status != "recorded" {
		return ""
	}
	if q := inv.Qualification; q != nil {
		for _, probe := range q.Tools {
			if probe.Binary == binary && probe.Status == "version_mismatch" {
				return ""
			}
		}
	}
	version := ""
	for _, tool := range inv.Tools {
		if tool.Binary != binary {
			continue
		}
		if version != "" || tool.Status != "observed" || !path.IsAbs(tool.Path) || tool.Version == "" || ObservedToolVersion(binary, tool.Version) != tool.Version {
			return ""
		}
		if tool.ManagedVersion != "" && tool.ManagedVersion != tool.Version {
			return ""
		}
		version = tool.Version
	}
	return version
}

// CheckCatalogSelection validates only Crewship's own selections. The
// native lock, custom features and explicit selectors retain their existing
// validation and do not gain any catalog qualification.
func (r *ProvisionResult) CheckCatalogSelection(plan AdapterCLIPlan) error {
	for _, cli := range plan.Catalog {
		entry, ok := componentcatalog.Effective().CLIFor(cli.Adapter)
		observed := observedRelease(r.Requirements.Toolchain, r.CachedImage, cli.Binary)
		if ok && entry.Managed && entry.Version == cli.Version && entry.Accepts(cli.Version) == nil {
			if observed == cli.Version {
				continue
			}
			if !dockerutil.IsLocalImageID(r.CachedImage) && r.CachedImage != "" && includesSelection(r.buildChecked, cli) {
				continue
			}
		}
		if observed == "" {
			observed = "unknown"
		}
		return fmt.Errorf("CLI version check failed for %s: expected %s, observed %s. Check the installer and PATH, then rebuild the environment without cache", cli.Binary, cli.Version, observed)
	}
	return nil
}

func includesSelection(checked []AdapterCLI, want AdapterCLI) bool {
	return slices.ContainsFunc(checked, func(cli AdapterCLI) bool { return cli.Binary == want.Binary && cli.Version == want.Version })
}
