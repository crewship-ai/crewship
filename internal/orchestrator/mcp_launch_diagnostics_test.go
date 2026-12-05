package orchestrator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
)

func TestMCPLaunchChecksUsesEffectiveStdioConfig(t *testing.T) {
	specs, err := normaliseMCPInputs(AgentRunRequest{
		CrewMCPConfigJSON:  `{"mcpServers":{"github":{"command":"npx"},"remote":{"url":"https://example.test/mcp"},"other":{"command":"npm","args":["exec","demo"],"env":{"NPM_CONFIG_CACHE":"/cache"}}}}`,
		AgentMCPConfigJSON: `{"mcpServers":{"github":{"command":"` + devcontainer.GitHubMCPServerPath + `","args":["stdio"]}}}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := mcpLaunchChecks{github: true, npm: true}
	if got := mcpLaunchChecksFor(specs); got != want {
		t.Fatalf("launch checks = %+v, want %+v", got, want)
	}
}

func TestMCPLaunchChecksRespectsLauncherPathOverride(t *testing.T) {
	spec := mcpSpec{Command: "npx", Transport: "stdio", Env: map[string]string{"PATH": "/custom/bin"}}
	want := mcpLaunchChecks{npmDefaultCache: true}
	if got := mcpLaunchChecksFor([]mcpSpec{spec}); got != want {
		t.Fatalf("launch checks = %+v, want %+v", got, want)
	}
}

func TestMCPLaunchProbeDefaultCacheMount(t *testing.T) {
	base := t.TempDir()
	mountInfo := filepath.Join(base, "mountinfo")
	if err := os.WriteFile(mountInfo, []byte("24 1 0:1 / / rw - overlay overlay rw\n25 24 0:2 / /crew rw,noexec - tmpfs tmpfs rw\n26 25 0:3 / /crew/agents/executable rw - tmpfs tmpfs rw\n"), 0600); err != nil {
		t.Fatal(err)
	}
	probe := strings.ReplaceAll(mcpLaunchProbe, "/proc/self/mountinfo", mountInfo)
	for _, test := range []struct {
		name, home, cache, expected string
	}{
		{"default on noexec", "/crew/agents/example", "", "npm_default_cache_noexec"},
		{"default on child exec mount", "/crew/agents/executable/subdir", "", ""},
		{"configured cache", "/crew/agents/example", "/cache", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command("/bin/sh", "-c", probe, "crewship-mcp-probe", "no", "no", "yes", "no", devcontainer.GitHubMCPServerPath)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + test.home, "NPM_CONFIG_CACHE=" + test.cache}
			got, err := cmd.CombinedOutput()
			if err != nil || strings.TrimSpace(string(got)) != test.expected {
				t.Fatalf("probe output = %q, err = %v, want %q", got, err, test.expected)
			}
		})
	}
}
