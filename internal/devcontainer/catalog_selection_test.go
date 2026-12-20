package devcontainer

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
			if version != cli.Version {
				t.Fatalf("observed %q", version)
			}
			id := "sha256:" + strings.Repeat("a", 64)
			inv := &ToolchainInventory{SchemaVersion: 1, Status: "recorded", ImageID: id, Tools: []ToolchainTool{{Binary: cli.Binary, Path: "/bin/" + cli.Binary, Version: version, Status: "observed"}}}
			result := ProvisionResult{CachedImage: id, Requirements: AggregatedRequirements{Toolchain: inv}}
			if err := result.CheckCatalogSelection(plan); err != nil {
				t.Fatal(err)
			}
			for _, wrong := range []string{"", "1.0.0", version + "-extra"} {
				inv.Tools[0].Version = wrong
				if err := result.CheckCatalogSelection(plan); err == nil || !strings.Contains(err.Error(), "expected "+version) {
					t.Fatalf("wrong version %q: %v", wrong, err)
				}
			}
			inv.Tools[0].Version = version
			inv.ImageID = "sha256:" + strings.Repeat("b", 64)
			if result.CheckCatalogSelection(plan) == nil {
				t.Fatal("accepted foreign inventory")
			}
			inv.ImageID = id
			inv.Qualification = &ToolchainQualification{Status: "instance_failed"}
			if err := result.CheckCatalogSelection(plan); err != nil {
				t.Fatal(err)
			}
			inv.Qualification.Tools = []ToolchainProbe{{Binary: cli.Binary, Status: "version_mismatch"}}
			if result.CheckCatalogSelection(plan) == nil {
				t.Fatal("ignored conflicting observation")
			}
			inv.Qualification = nil
			inv.Tools = append(inv.Tools, inv.Tools[0])
			if result.CheckCatalogSelection(plan) == nil {
				t.Fatal("ambiguous inventory accepted")
			}

			dir := t.TempDir()
			check := strings.ReplaceAll(catalogBuildCheck(plan.Catalog), toolchainDirectory, dir)
			put := func(suffix, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, cli.Binary+suffix), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			put(".status", "0\n")
			put(".version", tc.output+"\n")
			if err := exec.Command("sh", "-c", check).Run(); err != nil {
				t.Fatal(err)
			}
			put(".version", tc.output+"\nuntrusted diagnostic")
			if out, err := exec.Command("sh", "-c", check).CombinedOutput(); err == nil || strings.Contains(string(out), "untrusted") {
				t.Fatal("accepted or leaked diagnostic")
			}
			put(".status", "1")
			put(".version", tc.output)
			if exec.Command("sh", "-c", check).Run() == nil {
				t.Fatal("ignored probe failure")
			}
		})
	}
}

func TestCatalogCLICustomerChoices(t *testing.T) {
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
	if err != nil {
		t.Fatal(err)
	}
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
	if _, err := build(); err == nil {
		t.Fatal("old tag masked a failed build")
	}
}

func TestCatalogCLICacheHitChecksInventory(t *testing.T) {
	cfg := &Config{Image: offlineBaseImage}
	plan, err := EnsureAdapterCLIs(cfg, "", []string{"CURSOR_CLI"})
	if err != nil {
		t.Fatal(err)
	}
	hash := configHash(cfg.Image, cfg, plan.MiseConfig, dockerfileGenFingerprint(cfg.Image, cfg)+requiredBinariesHashSalt(plan.Binaries))
	for _, version := range []string{"2026.12.10-bbb5732", "2026.12.10-bbb5733", "2025.09.12-4852336"} {
		docker := &inventoryDocker{archive: toolchainArchive(t, map[string]string{"schema": "1", "cursor-agent.path": "/opt/mise/data/shims/cursor-agent", "cursor-agent.status": "0", "cursor-agent.version": version + "\n"})}
		docker.existingImages = []string{cfg.Image, cacheImageTag(hash)}
		p := NewProvisioner(docker, nil, nil, testLogger())
		result, err := p.Provision(t.Context(), cfg.Image, cfg, plan.MiseConfig, WithRequiredBinaries(plan.Binaries), WithCatalogSelection(plan))
		if err != nil || len(docker.startedIDs) != 0 || len(docker.commitRefs) != 0 {
			t.Fatalf("expected cache hit: %v", err)
		}
		if got := result.CheckCatalogSelection(plan); (got == nil) != (version == plan.Catalog[0].Version) {
			t.Fatalf("cached %q: %v", version, got)
		}
	}
}
