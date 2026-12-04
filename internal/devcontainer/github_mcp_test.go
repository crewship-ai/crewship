package devcontainer

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestGitHubMCPServerOptIn(t *testing.T) {
	enabled, err := ParseBytes([]byte(`{"image":"debian:bookworm","githubMCPServer":true}`))
	if err != nil || !enabled.GitHubMCPServer || enabled.canonicalMap()["githubMCPServer"] != true {
		t.Fatalf("managed GitHub MCP opt-in did not round-trip: %v, %v", enabled, err)
	}
	disabled, err := ParseBytes([]byte(`{"image":"debian:bookworm","githubMCPServer":false}`))
	if err != nil || disabled.GitHubMCPServer {
		t.Fatalf("managed GitHub MCP opt-out: %v, %v", disabled, err)
	}
	hash := func(cfg *Config) string { return configHash("debian:bookworm", cfg, "", "") }
	if hash(disabled) != hash(&Config{Image: "debian:bookworm"}) || hash(disabled) == hash(enabled) {
		t.Fatal("only enabling managed GitHub MCP should change the image key")
	}
}

func TestGitHubMCPServerInstallCommand(t *testing.T) {
	err := installGitHubMCPServer(context.Background(), "scratch", func(_ context.Context, id string, cmd []string, user string, env []string) (string, int, error) {
		if id != "scratch" || user != "0:0" || len(env) != 0 {
			t.Fatalf("unexpected installer execution: id=%q user=%q env=%v", id, user, env)
		}
		for _, required := range []string{GitHubMCPServerPath, githubMCPAMD64Archive, githubMCPARM64Archive, githubMCPAMD64Binary, githubMCPARM64Binary} {
			if !slices.Contains(cmd, required) {
				t.Fatalf("installer command omitted %q", required)
			}
		}
		return "release archive checksum mismatch", 1, nil
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("installer failed without reporting the failure: %v", err)
	}
}
