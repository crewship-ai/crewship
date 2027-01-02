package devcontainer

import (
	"context"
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
			file := filepath.Join(dir, cli.Binary)
			require.NoError(t, os.WriteFile(file+".status", []byte("0\n"), 0600))
			require.NoError(t, os.WriteFile(file+".version", []byte(tc.output+"\n"), 0600))
			require.NoError(t, exec.Command("sh", "-c", check).Run())
			require.NoError(t, os.WriteFile(file+".version", []byte(tc.output+"\nuntrusted diagnostic"), 0600))
			if out, err := exec.Command("sh", "-c", check).CombinedOutput(); err == nil || strings.Contains(string(out), "untrusted") {
				t.Fatal("accepted or leaked diagnostic")
			}
			require.NoError(t, os.WriteFile(file+".status", []byte("1"), 0600))
			require.NoError(t, os.WriteFile(file+".version", []byte(tc.output), 0600))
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

// tagBuilder stores the tag only when its build succeeds, like a real
// build-only engine; wedge makes a successful build still return an error.
type tagBuilder struct {
	recordingBuilder
	present bool
	wedge   bool
	line    string // emitted to the build log before returning
}

func (b *tagBuilder) Build(ctx context.Context, contextDir, tag string, onLine func(string)) error {
	err := b.recordingBuilder.Build(ctx, contextDir, tag, onLine)
	if b.line != "" {
		onLine(b.line)
	}
	if err == nil {
		b.present = true
		if b.wedge {
			return errors.New("builder wedged after export")
		}
	}
	return err
}

func (b *tagBuilder) ImageExists(context.Context, string) (bool, error) { return b.present, nil }

func TestCatalogCLIBuildOnly(t *testing.T) {
	cfg := &Config{Image: "debian:12"}
	plan, err := EnsureAdapterCLIs(cfg, "", []string{"CODEX_CLI"})
	require.NoError(t, err)
	b := &tagBuilder{recordingBuilder: recordingBuilder{available: true}}
	p := NewBuildOnlyProvisioner(b, nil, nil)
	build := func(opts ...ProvisionOption) (*ProvisionResult, error) {
		return p.ProvisionByBuild(t.Context(), cfg.Image, cfg, plan.MiseConfig, append([]ProvisionOption{WithRequiredBinaries(plan.Binaries), WithCatalogSelection(plan)}, opts...)...)
	}

	// A failed version assertion produces no tag and fails the build.
	b.err = errors.New("version assertion failed")
	_, err = build()
	require.Error(t, err)
	require.False(t, b.present)

	// The first successful build carries the check in its Dockerfile.
	b.err = nil
	result, err := build()
	require.NoError(t, err)
	require.Equal(t, 2, b.calls)
	require.Contains(t, b.dockerfile, "codex expected "+plan.Catalog[0].Version)
	require.NoError(t, result.CheckCatalogSelection(plan))

	// The tag at this hash was produced by a checked build: a cache hit
	// skips the builder (#1779) and still counts as checked.
	result, err = build()
	require.NoError(t, err)
	require.Equal(t, 2, b.calls, "cache hit ran the builder")
	require.NoError(t, result.CheckCatalogSelection(plan))

	// A forced rebuild that fails is not rescued by the existing tag.
	b.err = errors.New("version assertion failed")
	_, err = build(WithForceRebuild(true))
	require.Error(t, err, "old tag masked a failed forced rebuild")
}

// A builder that wedges after producing the image is still recovered when a
// catalog version is checked: the tag did not exist before this build.
func TestCatalogCLIBuildOnlyWedgeRecovery(t *testing.T) {
	cfg := &Config{Image: "debian:12"}
	plan, err := EnsureAdapterCLIs(cfg, "", []string{"CODEX_CLI"})
	require.NoError(t, err)
	b := &tagBuilder{recordingBuilder: recordingBuilder{available: true}, wedge: true}
	p := NewBuildOnlyProvisioner(b, nil, nil)
	result, err := p.ProvisionByBuild(t.Context(), cfg.Image, cfg, plan.MiseConfig, WithRequiredBinaries(plan.Binaries), WithCatalogSelection(plan))
	require.NoError(t, err)
	require.NoError(t, result.CheckCatalogSelection(plan))
}

// The in-build shell check trims surrounding whitespace, including a CR,
// like the Go inventory parser, and rejects a different or multi-line value.
func TestCatalogBuildCheckTrimsLikeParser(t *testing.T) {
	cli, ok := AdapterCLIFor("CODEX_CLI")
	require.True(t, ok)
	for value, want := range map[string]bool{
		"codex-cli " + cli.Version + "\r\n": true,
		"  " + cli.Version + "  \n":         true,
		cli.Version + "\n":                  true,
		"codex-cli 0.1.0\n":                 false,
		cli.Version + "\nextra\n":           false,
	} {
		dir := t.TempDir()
		script := strings.ReplaceAll(catalogBuildCheck([]AdapterCLI{cli}), toolchainDirectory, dir)
		cmd := exec.Command("sh", "-c", `printf 0 > "$D/codex.status"; printf "$V" > "$D/codex.version"; `+script)
		cmd.Env = append(os.Environ(), "D="+dir, "V="+value)
		out, err := cmd.CombinedOutput()
		require.Equal(t, want, err == nil, "%q: %s", value, out)
	}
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
