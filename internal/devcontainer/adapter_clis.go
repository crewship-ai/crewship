package devcontainer

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
)

// An agent's CLI adapter needs a binary in the crew's container image, and
// nothing used to guarantee it was there. Whether `claude` existed depended on
// the operator remembering the claude-code feature or the `claude` mise tool;
// a wizard-built crew with neither answered every chat message with
// "stdbuf: failed to run command 'claude'". The customer who hits that does
// not open a devcontainer.json — they leave.
//
// This file is the one place that knows which binary each adapter execs and
// how to install it. The provisioning job derives the required set from the
// crew's agents, folds the install recipe into the build, and verifies the
// binaries resolve before the image is called ready (verifyRequiredBinaries).

// AdapterCLI describes the command-line tool one CLI adapter execs.
type AdapterCLI struct {
	// Adapter is the agents.cli_adapter value (CLAUDE_CODE, CODEX_CLI, …).
	Adapter string
	// Binary is the executable the adapter runs (adapter_*.go).
	Binary string
	// MiseTool is the tool name in the mise registry that installs Binary,
	// empty when mise has none.
	MiseTool string
	// Version records the selected stable release. Mise recipes pin it;
	// script recipes retain their installer channel. Empty uses latest.
	// Explicit compatible customer pins remain authoritative.
	Version string
	// FeatureIDs are devcontainer feature ids (the last path segment of the
	// feature ref, before the version) that already install Binary; when the
	// crew declares one, no mise tool is added.
	FeatureIDs []string
	// InstallCommand installs Binary when there is no mise tool. Run as the
	// agent user through postCreateCommand.
	InstallCommand string
}

// adapterCLIs is the catalogue, in adapter order. The install recipes live
// here; the versions come from internal/componentcatalog. The struct is hashed
// into every image config (configHash), so its shape must not change. The mise tool names are the
// ones `crewship runtimes list` shows under the "tools" category; the droid
// installer is the one cmd/crewship/seeddata/builtin/crews.yaml runs.
var adapterCLIs = []AdapterCLI{
	{Adapter: "CLAUDE_CODE", Binary: "claude", MiseTool: "claude", Version: catalogCLIVersion("CLAUDE_CODE"), FeatureIDs: []string{"claude-code"}},
	{Adapter: "CODEX_CLI", Binary: "codex", MiseTool: "codex", Version: catalogCLIVersion("CODEX_CLI")},
	{Adapter: "GEMINI_CLI", Binary: "gemini", MiseTool: "gemini-cli", Version: catalogCLIVersion("GEMINI_CLI")},
	{Adapter: "OPENCODE", Binary: "opencode", MiseTool: "opencode", Version: catalogCLIVersion("OPENCODE")},
	{Adapter: "CURSOR_CLI", Binary: "cursor-agent", MiseTool: "cursor-agent", Version: catalogCLIVersion("CURSOR_CLI")},
	// The Factory installer copies the binary to $HOME/.local/bin, which is
	// under the home volume and therefore invisible at runtime; it is run
	// with a throwaway HOME and the binary moved to the image-resident,
	// agent-owned AgentBinDir (agent_home.go), which is on the agent's PATH.
	{Adapter: "FACTORY_DROID", Binary: "droid", Version: catalogCLIVersion("FACTORY_DROID"), InstallCommand: "curl -fsSL https://app.factory.ai/cli -o /tmp/droid-install.sh" +
		" && HOME=/tmp/droid-home sh /tmp/droid-install.sh" +
		" && install -m 0755 /tmp/droid-home/.local/bin/droid " + AgentBinDir + "/droid" +
		" && rm -rf /tmp/droid-install.sh /tmp/droid-home"},
}

// catalogCLIVersion is the version the component catalog selects for an
// adapter. Every recipe here must have a catalog entry: a missing one is a
// build defect, refused at start like an invalid catalog.
func catalogCLIVersion(adapter string) string {
	cli, ok := componentcatalog.Effective().CLIFor(adapter)
	if !ok || cli.Version == "" {
		panic(fmt.Sprintf("component catalog: no version for adapter %s", adapter))
	}
	return cli.Version
}

// AdapterCLIFor returns the CLI an adapter execs. ok is false for an adapter
// this build does not know, which the caller treats as "nothing to install"
// rather than an error: an unknown adapter is rejected earlier, by the agent
// handlers' validCLIAdapters.
func AdapterCLIFor(adapter string) (AdapterCLI, bool) {
	adapter = strings.ToUpper(strings.TrimSpace(adapter))
	switch adapter {
	case "CURSOR":
		adapter = "CURSOR_CLI"
	case "FACTORY", "FACTORY-DROID":
		adapter = "FACTORY_DROID"
	case "CODEX-CLI":
		adapter = "CODEX_CLI"
	}
	for _, a := range adapterCLIs {
		if a.Adapter == adapter || strings.EqualFold(a.Binary, adapter) || (a.MiseTool != "" && strings.EqualFold(a.MiseTool, adapter)) {
			return a, true
		}
	}
	return AdapterCLI{}, false
}

// RequiredAdapterCLIs maps a crew's agents' adapters to the distinct CLIs
// they need, in catalogue order. Unknown and empty adapters are skipped.
func RequiredAdapterCLIs(adapters []string) []AdapterCLI {
	want := map[string]bool{}
	for _, a := range adapters {
		if cli, ok := AdapterCLIFor(a); ok {
			want[cli.Adapter] = true
		}
	}
	var out []AdapterCLI
	for _, a := range adapterCLIs {
		if want[a.Adapter] {
			out = append(out, a)
		}
	}
	return out
}

// AdapterCLIPlan is what EnsureAdapterCLIs decided for one crew.
type AdapterCLIPlan struct {
	// Catalog contains only selections made by Crewship, before mise defaults
	// are folded into the build inputs. User selectors remain independent.
	Catalog []AdapterCLI
	// MiseConfig is the crew's mise config with the adapter tools added,
	// always JSON (a TOML input is re-encoded). Equal to the input when
	// nothing had to be added and the input was already JSON.
	MiseConfig string
	// AddedTools are the mise tools this call added, in catalogue order.
	AddedTools []string
	// AddedCommands are the postCreateCommand lines this call appended to
	// cfg for CLIs mise cannot install.
	AddedCommands []string
	// Binaries are every required binary, in catalogue order — the set
	// verifyRequiredBinaries checks after the build, whether the install
	// came from a feature, a mise tool, this call or the base image.
	Binaries []string
}

// EnsureAdapterCLIs folds the install recipes of the given adapters into a
// crew's build inputs: a mise tool is added for every required CLI that no
// declared feature already provides, an install command for the CLIs mise
// does not carry. cfg is modified in place (postCreateCommand only); the mise
// config is returned rather than mutated because the caller holds it as a
// string column.
//
// Idempotent: a tool or command that is already present is not added twice,
// so re-provisioning a crew produces the same inputs and the same config hash.
func EnsureAdapterCLIs(cfg *Config, miseConfig string, adapters []string) (AdapterCLIPlan, error) {
	return PlanCrewCLIs(cfg, miseConfig, adapters, false)
}

// PlanCrewCLIs distinguishes a generated feature from a customer declaration
// even when both currently select the same release.
func PlanCrewCLIs(cfg *Config, miseConfig string, adapters []string, implicit bool) (AdapterCLIPlan, error) {
	return planAdapterCLIs(cfg, miseConfig, RequiredAdapterCLIs(adapters), implicit)
}

func planAdapterCLIs(cfg *Config, miseConfig string, required []AdapterCLI, implicit bool) (AdapterCLIPlan, error) {
	plan := AdapterCLIPlan{MiseConfig: miseConfig}
	if len(required) == 0 {
		return plan, nil
	}
	var mise *MiseConfig
	if strings.TrimSpace(miseConfig) != "" {
		parsed, err := ParseMiseConfig(miseConfig)
		if err != nil {
			return plan, fmt.Errorf("adapter clis: mise config: %w", err)
		}
		mise = parsed
	} else {
		mise = &MiseConfig{Tools: map[string]string{}}
	}
	if mise.Tools == nil {
		mise.Tools = map[string]string{}
	}
	existingCommands := map[string]bool{}
	if cfg != nil {
		for _, c := range cfg.NormalizedPostCreateCommands() {
			existingCommands[c] = true
		}
	}
	miseChanged := false
	for _, a := range required {
		plan.Binaries = append(plan.Binaries, a.Binary)
		// The V2 adapter uses a private server and native V2 configuration.
		// Keep customer pins intact, but refuse an incompatible major rather
		// than build an image that fails only at its first model request.
		if a.Adapter == "OPENCODE" {
			version := mise.Tools[a.MiseTool]
			if mise.Lock != nil {
				locked, err := LockedToolVersion(mise.Lock, a.MiseTool)
				if err != nil {
					return plan, fmt.Errorf("OpenCode 2 requires a readable version in the mise lock; resolve the toolchain again: %w", err)
				}
				version = locked
			}
			if normalized := strings.TrimPrefix(version, "v"); normalized == "1" || strings.HasPrefix(normalized, "1.") {
				return plan, fmt.Errorf("OpenCode 2 is required; change the opencode tool pin %q to %s and reprovision", version, a.Version)
			}
		}
		if cfg != nil && featureProvidesBinary(cfg, a) {
			if implicit && a.Binary == "claude" && mise.Tools[a.MiseTool] == "" {
				plan.Catalog = append(plan.Catalog, a)
			}
			continue
		}
		switch {
		case a.MiseTool != "":
			version, has := mise.Tools[a.MiseTool]
			if has && (version != "latest" || a.Version == "" || mise.Lock != nil) {
				continue
			}
			plan.Catalog = append(plan.Catalog, a)
			version = a.Version
			if version == "" {
				version = "latest"
			}
			mise.Tools[a.MiseTool] = version
			if !has {
				plan.AddedTools = append(plan.AddedTools, a.MiseTool)
			}
			miseChanged = true
		case a.InstallCommand != "":
			if cfg == nil || existingCommands[a.InstallCommand] {
				continue
			}
			cfg.PostCreateCommand = append(cfg.NormalizedPostCreateCommands(), a.InstallCommand)
			existingCommands[a.InstallCommand] = true
			plan.AddedCommands = append(plan.AddedCommands, a.InstallCommand)
		}
	}
	if miseChanged || (mise != nil && strings.TrimSpace(miseConfig) != "" && !strings.HasPrefix(strings.TrimLeft(miseConfig, " \t\r\n"), "{")) {
		// Re-encode as JSON so the stored TOML and the derived tools travel
		// in the one form ParseMiseConfig and the UI both read.
		b, err := json.Marshal(mise)
		if err != nil {
			return plan, fmt.Errorf("adapter clis: encode mise config: %w", err)
		}
		plan.MiseConfig = string(b)
	}
	return plan, nil
}

// featureProvidesBinary reports whether one of the crew's declared features is
// known to install the adapter's binary. Matched on the feature id (the ref's
// last path segment without its version), so any registry that publishes
// "…/claude-code:2" counts.
func featureProvidesBinary(cfg *Config, a AdapterCLI) bool {
	if len(a.FeatureIDs) == 0 || cfg == nil {
		return false
	}
	for ref := range cfg.Features {
		id := featureLeafID(ref)
		for _, want := range a.FeatureIDs {
			if id == want {
				return true
			}
		}
	}
	return false
}

// ImageCoversAdapter reports whether an image whose verified binaries are
// req.AdapterBinaries can run an agent on the given adapter. An unknown or
// empty adapter has nothing to install and counts as covered; a nil req (no
// build yet, or one from before adapter verification existed) covers nothing.
func ImageCoversAdapter(req *AggregatedRequirements, adapter string) bool {
	cli, ok := AdapterCLIFor(adapter)
	if !ok {
		return true
	}
	if req == nil {
		return false
	}
	for _, b := range req.AdapterBinaries {
		if b == cli.Binary {
			return cli.Version == "" || req.AdapterReleasePolicy[b] == cli.Version
		}
	}
	return false
}

// ImageCoversAdapters is ImageCoversAdapter over a crew's agents.
func ImageCoversAdapters(req *AggregatedRequirements, adapters []string) bool {
	for _, a := range adapters {
		if !ImageCoversAdapter(req, a) {
			return false
		}
	}
	return true
}

// SortedBinaries is a small helper for callers that store the verified set.
func SortedBinaries(bins []string) []string {
	out := append([]string(nil), bins...)
	sort.Strings(out)
	return out
}

// AdapterReleasePolicy stores the catalog releases used to invalidate image
// coverage when the installation policy changes. Features and explicit mise
// selectors can install a different version. The Toolchain inventory records
// versions observed in the resulting image.
func AdapterReleasePolicy(bins []string) map[string]string {
	policy := map[string]string{}
	for _, binary := range bins {
		for _, cli := range adapterCLIs {
			if cli.Binary == binary && cli.Version != "" {
				policy[binary] = cli.Version
			}
		}
	}
	return policy
}
