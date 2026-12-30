package devcontainer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/setupfail"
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
		if id != "scratch" || user != "0:0" || !slices.Contains(env, "TAR_OPTIONS=") || !slices.Contains(env, "LD_PRELOAD=") {
			t.Fatalf("unexpected installer execution: id=%q user=%q env=%v", id, user, env)
		}
		for _, required := range []string{GitHubMCPServerPath, githubMCPAMD64Archive, githubMCPARM64Archive, githubMCPAMD64Binary, githubMCPARM64Binary} {
			if !slices.Contains(cmd, required) {
				t.Fatalf("installer command omitted %q", required)
			}
		}
		return "GitHub MCP release archive checksum mismatch MARK", 1, nil
	})
	if err == nil || !strings.Contains(err.Error(), "github_mcp_server, exit code 1") || !strings.HasSuffix(err.Error(), setupfail.KindText(setupfail.Checksum)) || strings.Contains(err.Error(), "MARK") {
		t.Fatalf("installer failed without reporting the failure: %v", err)
	}
}

func TestGitHubMCPServerOnlyCustomizationBuildsImage(t *testing.T) {
	cfg := &Config{Image: offlineBaseImage, GitHubMCPServer: true}
	ctx := context.Background()
	t.Run("commit", func(t *testing.T) {
		docker := &mockDockerClient{exitCode: 0}
		daemon := &mockCommitClient{}
		p := NewProvisioner(daemon, NewInstaller(docker, testLogger()), nil, testLogger())
		res, err := p.Provision(ctx, offlineBaseImage, cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		if res.CachedImage == "" {
			t.Fatal("opt-in did not select a provisioned image")
		}
		installs := 0
		for _, command := range docker.execCreated {
			if slices.Contains(command.Cmd, GitHubMCPServerPath) {
				installs++
			}
		}
		if installs != 1 || len(daemon.commitRefs) != 1 {
			t.Fatalf("want one managed installer and image commit, got %d and %d", installs, len(daemon.commitRefs))
		}
	})
	t.Run("build", func(t *testing.T) {
		builder := &recordingBuilder{available: true}
		p := NewBuildOnlyProvisioner(builder, nil, testLogger())
		res, err := p.ProvisionByBuild(ctx, offlineBaseImage, cfg, "")
		if err != nil {
			t.Fatal(err)
		}
		if res.CachedImage == "" || builder.calls != 1 || !strings.Contains(builder.dockerfile, GitHubMCPServerPath) ||
			!strings.Contains(builder.dockerfile, githubMCPARM64Archive) {
			t.Fatal("build did not record the pinned managed installer and select its image")
		}
	})
}

func TestGitHubMCPServerRejectsUnsafeInstallPaths(t *testing.T) {
	dir := t.TempDir()
	writable := filepath.Join(dir, "writable")
	if err := os.Mkdir(writable, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(writable, 0777); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(writable, link); err != nil {
		t.Fatal(err)
	}
	regular := filepath.Join(dir, "regular")
	if err := os.WriteFile(regular, []byte("fixture"), 0644); err != nil {
		t.Fatal(err)
	}
	linkedRegular := filepath.Join(dir, "linked-regular")
	if err := os.Symlink(regular, linkedRegular); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, path, check string
	}{
		{"writable directory", writable, "trusted_directory"},
		{"symlinked directory", link, "trusted_directory"},
		{"symlinked destination", linkedRegular, "trusted_destination"},
		{"directory as executable", writable, "trusted_destination"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command("/bin/sh", "-ec", githubMCPInstallDirectoryGuard+`
if "$1" "$2"; then
  exit 1
fi
`, "crewship-test", test.check, test.path)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("unsafe install path accepted: %v: %s", err, out)
			}
		})
	}
}
