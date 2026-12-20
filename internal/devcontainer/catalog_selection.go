package devcontainer

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// CatalogCaptureError carries only the inputs needed to compare a previous
// revision after the pinned Claude feature failed its pre-commit check.
type CatalogCaptureError struct {
	Err    error
	Inputs ProvisionResult
}

func (e *CatalogCaptureError) Error() string { return e.Err.Error() }
func (e *CatalogCaptureError) Unwrap() error { return e.Err }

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
		fmt.Fprintf(&script, `test "$(cat %s.status)" = 0 || { echo %s >&2; exit 1; }
case "$(cat %s.version)" in %s) ;; *) echo %s >&2; exit 1 ;; esac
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

// PreviousCLIHash reconstructs the existing image key with only the catalog
// versions substituted. A different tool profile, recipe, feature graph,
// base image or bootstrap must not acquire permission to reuse an old image.
func (r *ProvisionResult) PreviousCLIHash(cfg *Config, mise string, adapters []string, old *AggregatedRequirements, implicit bool) string {
	recipes := RequiredAdapterCLIs(adapters)
	plan, ok := previousPlan(cfg, mise, recipes, old, implicit)
	if _, err := cfg.NormalizeDeclaredAgentUser(); !ok || err != nil {
		return ""
	}
	return configHash(cfg.Image, cfg, plan.MiseConfig, dockerfileGenFingerprint(cfg.Image, cfg)+binariesHashSalt(plan.Binaries, recipes)+r.graphSalt)
}

// Verify every catalog choice, including unchanged siblings. Explicit choices
// retain their own rules and cannot authorize a different release policy.
func previousPlan(cfg *Config, mise string, recipes []AdapterCLI, old *AggregatedRequirements, implicit bool) (AdapterCLIPlan, bool) {
	changed := false
	for i, cli := range recipes {
		recipes[i].Version = old.AdapterReleasePolicy[cli.Binary]
		changed = changed || recipes[i].Version != cli.Version
	}
	plan, err := planAdapterCLIs(cfg, mise, recipes, implicit)
	if err != nil || !changed || old.Toolchain == nil {
		return plan, false
	}
	for _, cli := range recipes {
		entry, ok := componentcatalog.Effective().CLIFor(cli.Adapter)
		if ok && entry.Version == cli.Version && !includesSelection(plan.Catalog, cli) {
			continue
		}
		if !ok || !entry.Managed || entry.Accepts(cli.Version) != nil || observedRelease(old.Toolchain, old.Toolchain.ImageID, cli.Binary) != cli.Version {
			return plan, false
		}
	}
	return plan, true
}

// RetentionKey binds a rejection to this exact selected image and the
// current target policy. A later catalog or definition edit retries normally.
func RetentionKey(req *AggregatedRequirements, image, config, mise, runtime string, implicit bool) string {
	if req == nil || req.Toolchain == nil || req.Toolchain.ImageID != image || !dockerutil.IsLocalImageID(image) {
		return ""
	}
	cfg, err := ParseBytes([]byte(config))
	if err != nil {
		return ""
	}
	if runtime != "" {
		cfg.Image = runtime
	}
	if _, ok := previousPlan(cfg, mise, RequiredAdapterCLIs(req.AdapterBinaries), req, implicit); !ok {
		return ""
	}
	if _, err := cfg.NormalizeDeclaredAgentUser(); err != nil {
		return ""
	}
	data, _ := json.Marshal([]any{image, config, mise, runtime, req.AdapterReleasePolicy, req.Toolchain, requiredBinariesHashSalt(req.AdapterBinaries), miseBootstrapVersion, miseBootstrapSHA256})
	key := configHash(cfg.Image, cfg, mise, dockerfileGenFingerprint(cfg.Image, cfg)+string(data))
	if implicit {
		return "default:" + key
	}
	return key
}

func SelectedImageCovers(req *AggregatedRequirements, adapter, image, config, mise, runtime string) bool {
	if req == nil || req.RetainedCLI == "" {
		// A current sibling cannot authorize a crew image with stale policy.
		return ImageCoversAdapter(req, adapter) && (req == nil || ImageCoversAdapters(req, req.AdapterBinaries))
	}
	if req.RetainedCLI != RetentionKey(req, image, config, mise, runtime, strings.HasPrefix(req.RetainedCLI, "default:")) {
		return false
	}
	cli, ok := AdapterCLIFor(adapter)
	return !ok || slices.Contains(req.AdapterBinaries, cli.Binary)
}
