package devcontainer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
		message := shellQuote(fmt.Sprintf("%s %s expected %s, observed unknown or different version. Check the installer and rebuild the environment.", catalogCheckMarker, cli.Binary, cli.Version))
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
			if inv := r.Requirements.Toolchain; inv != nil && inv.Unread {
				return fmt.Errorf("%w: %s", ErrCLIVersionUnread, cli.Binary)
			}
			observed = "unknown"
		}
		return &CatalogVersionError{Err: fmt.Errorf("CLI version check failed for %s: expected %s, observed %s. Check the installer and PATH, then rebuild the environment without cache (crewship crew rebuild, or Rebuild in the crew's environment)", cli.Binary, cli.Version, observed)}
	}
	return nil
}

func includesSelection(checked []AdapterCLI, want AdapterCLI) bool {
	return slices.ContainsFunc(checked, func(cli AdapterCLI) bool { return cli.Binary == want.Binary && cli.Version == want.Version })
}

// catalogCheckMarker prefixes the in-build check's failure line so the
// build-only path can tell a version rejection from any other build failure.
const catalogCheckMarker = "crewship-catalog-check:"

// ErrCLIVersionUnread is an image whose record of CLI versions could not be
// read because the engine gave no answer. It says nothing about the CLI, so it
// is no rejection: the next message reads the same image again.
var ErrCLIVersionUnread = errors.New("installed CLI version could not be read")

// CatalogVersionError marks a build whose catalog-selected CLI reported a
// different or unknown version. The provisioning handler records the
// rejection for these inputs so chat stops requesting the same build.
type CatalogVersionError struct{ Err error }

func (e *CatalogVersionError) Error() string { return e.Err.Error() }
func (e *CatalogVersionError) Unwrap() error { return e.Err }

// CatalogRejectionKey names the inputs a rejected catalog update was built
// from: the effective definition and the catalog releases Crewship would
// select for the image's CLIs. Any change to them (a definition edit, a new
// catalog release) yields a different key, so the next chat tries again.
func CatalogRejectionKey(config, mise, runtime string, binaries []string) string {
	data, _ := json.Marshal([]any{config, mise, runtime, SortedBinaries(binaries), AdapterReleasePolicy(binaries)})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SelectedImageCovers reports whether the selected image can run adapter.
// Besides the normal coverage check it accepts an image whose catalog update
// was rejected for exactly the current inputs, when the image already has the
// adapter's CLI and its recorded release is still inside the supported range.
// The crew then keeps running on its current revision instead of requesting
// the same failing build on every message; a rebuild without cache retries.
func SelectedImageCovers(req *AggregatedRequirements, adapter, config, mise, runtime string) bool {
	if ImageCoversAdapter(req, adapter) {
		return true
	}
	if req == nil || req.CatalogRejected == "" {
		return false
	}
	cli, ok := AdapterCLIFor(adapter)
	if !ok || !slices.Contains(req.AdapterBinaries, cli.Binary) {
		return false
	}
	if req.CatalogRejected != CatalogRejectionKey(config, mise, runtime, req.AdapterBinaries) {
		return false
	}
	for _, binary := range req.AdapterBinaries {
		recipe, ok := adapterCLIForBinary(binary)
		if !ok {
			continue
		}
		entry, ok := componentcatalog.Effective().CLIFor(recipe.Adapter)
		if !ok || !entry.Managed {
			continue
		}
		if prior := req.AdapterReleasePolicy[binary]; prior == "" || entry.Accepts(prior) != nil {
			return false
		}
	}
	return true
}

func adapterCLIForBinary(binary string) (AdapterCLI, bool) {
	for _, cli := range adapterCLIs {
		if cli.Binary == binary {
			return cli, true
		}
	}
	return AdapterCLI{}, false
}
