package devcontainer

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCatalogCLISelections(t *testing.T) {
	for _, tc := range []struct{ adapter, output string }{
		{"CLAUDE_CODE", "2.1.346 (Claude Code)"},
		{"CODEX_CLI", "codex-cli 0.177.4"},
		{"OPENCODE", "opencode v2.5.1"},
		{"GEMINI_CLI", "0.73.0"},
		{"CURSOR_CLI", "2026.12.10-bbb5732"},
	} {
		t.Run(tc.adapter, func(t *testing.T) {
			cli, _ := AdapterCLIFor(tc.adapter)
			plan, err := EnsureAdapterCLIs(&Config{}, `{"tools":{"`+cli.MiseTool+`":"latest"}}`, []string{tc.adapter})
			if err != nil || len(plan.Catalog) != 1 || miseTools(t, plan.MiseConfig)[cli.MiseTool] != cli.Version {
				t.Fatalf("selection: %+v %v", plan, err)
			}
			version := ObservedToolVersion(cli.Binary, tc.output+"\n")
			require.Equal(t, cli.Version, version)
			id := "sha256:" + strings.Repeat("a", 64)
			inv := &ToolchainInventory{SchemaVersion: 1, Status: "recorded", ImageID: id, Tools: []ToolchainTool{{Binary: cli.Binary, Path: "/bin/" + cli.Binary, Version: version, Status: "observed"}}}
			result := ProvisionResult{CachedImage: id, Requirements: AggregatedRequirements{Toolchain: inv}}
			require.NoError(t, result.CheckCatalogSelection(plan))
			for _, wrong := range []string{"", "1.0.0", version + "-extra"} {
				inv.Tools[0].Version = wrong
				require.ErrorContains(t, result.CheckCatalogSelection(plan), "expected "+version)
			}
			inv.Tools[0].Version = version
			inv.ImageID = "sha256:" + strings.Repeat("b", 64)
			require.Error(t, result.CheckCatalogSelection(plan), "accepted foreign inventory")
			inv.ImageID = id
			inv.Qualification = &ToolchainQualification{Status: "instance_failed"}
			require.NoError(t, result.CheckCatalogSelection(plan))
			inv.Qualification.Tools = []ToolchainProbe{{Binary: cli.Binary, Status: "version_mismatch"}}
			require.Error(t, result.CheckCatalogSelection(plan), "ignored conflicting observation")
			inv.Qualification = nil
			inv.Tools = append(inv.Tools, inv.Tools[0])
			require.Error(t, result.CheckCatalogSelection(plan), "ambiguous inventory accepted")

			dir := t.TempDir()
			check := strings.ReplaceAll(catalogBuildCheck(plan.Catalog), toolchainDirectory, dir)
			put := func(suffix, body string) {
				t.Helper()
				require.NoError(t, os.WriteFile(filepath.Join(dir, cli.Binary+suffix), []byte(body), 0600))
			}
			put(".status", "0\n")
			put(".version", tc.output+"\n")
			require.NoError(t, exec.Command("sh", "-c", check).Run())
			put(".version", tc.output+"\nuntrusted diagnostic")
			if out, err := exec.Command("sh", "-c", check).CombinedOutput(); err == nil || strings.Contains(string(out), "untrusted") {
				t.Fatal("accepted or leaked diagnostic")
			}
			put(".status", "1")
			put(".version", tc.output)
			require.Error(t, exec.Command("sh", "-c", check).Run(), "ignored probe failure")
		})
	}
}

func TestCatalogCLICustomerChoices(t *testing.T) {
	claude, _ := AdapterCLIFor("CLAUDE_CODE")
	cfg := &Config{Features: map[string]map[string]any{"ghcr.io/devcontainers-extra/features/claude-code:2": {"version": claude.Version}}}
	for _, implicit := range []bool{false, true} {
		plan, err := PlanCrewCLIs(cfg, "", []string{claude.Adapter}, implicit)
		require.NoError(t, err)
		require.Equal(t, implicit, includesSelection(plan.Catalog, claude))
	}
	locked, _ := json.Marshal(MiseConfig{Tools: map[string]string{"codex": "latest"}, Lock: &MiseLockBundle{SchemaVersion: 1, Files: map[string]string{"mise.lock": "lockfile_version = 3\n[[tools.codex]]\nversion = \"0.152.0\"\n"}}})
	for _, input := range []string{string(locked), `{"tools":{"codex":"0.152.0"}}`, `{"tools":{"codex":"0.16"}}`} {
		cfg := &Config{Features: map[string]map[string]any{"ghcr.io/devcontainers-extra/features/claude-code:2": {"version": "2.1.325"}}}
		plan, err := EnsureAdapterCLIs(cfg, input, []string{"CLAUDE_CODE", "CODEX_CLI", "FACTORY_DROID"})
		if err != nil || len(plan.Catalog) != 0 || plan.MiseConfig != input {
			t.Fatalf("customer choice changed: %+v %v", plan, err)
		}
	}
}

func TestCatalogCLIBuildOnly(t *testing.T) {
	cfg := &Config{Image: "debian:12"}
	plan, err := EnsureAdapterCLIs(cfg, "", []string{"CODEX_CLI"})
	require.NoError(t, err)
	b := &probingBuilder{recordingBuilder: recordingBuilder{available: true}, exists: true}
	p := NewBuildOnlyProvisioner(b, nil, nil)
	build := func() (*ProvisionResult, error) {
		return p.ProvisionByBuild(t.Context(), cfg.Image, cfg, plan.MiseConfig, WithRequiredBinaries(plan.Binaries), WithCatalogSelection(plan))
	}
	result, err := build()
	if err != nil || b.calls != 1 || !strings.Contains(b.dockerfile, "codex expected "+plan.Catalog[0].Version) || result.CheckCatalogSelection(plan) != nil {
		t.Fatalf("missing build check: %v, calls=%d", err, b.calls)
	}
	b.err = errors.New("version assertion failed")
	_, err = build()
	require.Error(t, err, "old tag masked a failed build")
}

func TestCatalogCLICacheHitChecksInventory(t *testing.T) {
	cfg := &Config{Image: offlineBaseImage}
	plan, err := EnsureAdapterCLIs(cfg, "", []string{"CURSOR_CLI"})
	require.NoError(t, err)
	hash := configHash(cfg.Image, cfg, plan.MiseConfig, dockerfileGenFingerprint(cfg.Image, cfg)+requiredBinariesHashSalt(plan.Binaries))
	for _, version := range []string{"2026.12.10-bbb5732", "2026.12.10-bbb5733", "2025.09.12-4852336"} {
		docker := &inventoryDocker{archive: toolchainArchive(t, map[string]string{"schema": "1", "cursor-agent.path": "/opt/mise/data/shims/cursor-agent", "cursor-agent.status": "0", "cursor-agent.version": version + "\n"})}
		docker.existingImages = []string{cfg.Image, cacheImageTag(hash)}
		p := NewProvisioner(docker, nil, nil, testLogger())
		result, err := p.Provision(t.Context(), cfg.Image, cfg, plan.MiseConfig, WithRequiredBinaries(plan.Binaries), WithCatalogSelection(plan))
		if err != nil || len(docker.startedIDs) != 0 || len(docker.commitRefs) != 0 {
			t.Fatalf("expected cache hit: %v", err)
		}
		require.Equal(t, version == plan.Catalog[0].Version, result.CheckCatalogSelection(plan) == nil, version)
	}
}

func TestCatalogCLIMixedRetention(t *testing.T) {
	id := "sha256:" + strings.Repeat("a", 64)
	bins := []string{"codex", "gemini"}
	req := AggregatedRequirements{AdapterBinaries: bins, AdapterReleasePolicy: AdapterReleasePolicy(bins), Toolchain: &ToolchainInventory{SchemaVersion: 1, Status: "recorded", ImageID: id}}
	req.AdapterReleasePolicy["codex"] = "0.176.0"
	for _, b := range bins {
		req.Toolchain.Tools = append(req.Toolchain.Tools, ToolchainTool{Binary: b, Path: "/bin/" + b, Status: "observed", Version: req.AdapterReleasePolicy[b]})
	}
	config := `{"image":"ubuntu","githubMCPServer":true}`
	req.RetainedCLI = RetentionKey(&req, id, config, "", "", false)
	require.NotEmpty(t, req.RetainedCLI)
	req.Toolchain.Tools[1].Version = "0.72.1"
	require.Empty(t, RetentionKey(&req, id, config, "", "", false))
	require.False(t, SelectedImageCovers(&req, "gemini", id, config, "", ""))
}
