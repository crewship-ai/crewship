package devcontainer

import (
	"context"
	"fmt"
	"strings"
)

// GitHubMCPServerPath is the installed stdio launcher on a provisioned image.
const GitHubMCPServerPath = "/opt/crewship/mcp/github-mcp-server"

const (
	githubMCPRelease = "v2.3.0"
	githubMCPSource  = "https://github.com/github/github-mcp-server/releases/download/" + githubMCPRelease + "/"

	// Cross-checked against the upstream release asset metadata and release
	// checksums file. The binary digests come from the verified archives.
	githubMCPAMD64Archive = "c420926e6a59bf29b18eb80c36f0f48fafb733c3c008bb1d487c294f4d3c6fd7"
	githubMCPARM64Archive = "6f79d97406ab6ac5a19f418f25ad5eca2a739f8d651d3b59595cbb90c0b8b648"
	githubMCPAMD64Binary  = "f03b99be1a11b042d05a678b198a7484c83c6f56d8445b18669ecb7ed3e3c5f2"
	githubMCPARM64Binary  = "5f85d7c9fba4a840d1bdb11ec24bbb4158d2c516c41014696814e0f219607100"
)

func githubMCPReleaseKey() string {
	return strings.Join([]string{"github-mcp", githubMCPRelease, githubMCPAMD64Archive, githubMCPARM64Archive,
		githubMCPAMD64Binary, githubMCPARM64Binary}, ":") + "|"
}

// Fetch at build time. Extract only the required member of the verified
// archive and keep it outside writable agent volumes.
const installGitHubMCPScript = `set -eu
PATH=/usr/bin:/bin
export PATH
umask 077
case "$(uname -s):$(uname -m)" in
  Linux:x86_64) arch=x86_64; archive_sha=$3; binary_sha=$4 ;;
  Linux:aarch64|Linux:arm64) arch=arm64; archive_sha=$5; binary_sha=$6 ;;
  *) printf '%s\n' 'GitHub MCP server requires Linux on amd64 or arm64' >&2; exit 1 ;;
esac
tmp=$(mktemp -d /tmp/crewship-github-mcp.XXXXXXXX)
trap 'rm -rf -- "$tmp"' EXIT
if ! curl --disable --fail --silent --location --proto '=https' --proto-redir '=https' --max-time 120 \
    -o "$tmp/release.tar.gz" "$1/github-mcp-server_Linux_$arch.tar.gz"; then
  printf '%s\n' 'could not download pinned GitHub MCP release' >&2
  exit 1
fi
printf '%s  %s\n' "$archive_sha" "$tmp/release.tar.gz" | sha256sum --check --status ||
  { printf '%s\n' 'GitHub MCP release archive checksum mismatch' >&2; exit 1; }
tar -xOzf "$tmp/release.tar.gz" github-mcp-server > "$tmp/github-mcp-server"
printf '%s  %s\n' "$binary_sha" "$tmp/github-mcp-server" | sha256sum --check --status ||
  { printf '%s\n' 'GitHub MCP binary checksum mismatch' >&2; exit 1; }
install -d -m 0755 "${2%/*}"
install -m 0755 "$tmp/github-mcp-server" "$2"
`

func installGitHubMCPServer(ctx context.Context, containerID string, exec ExecFunc) error {
	stdout, code, err := exec(ctx, containerID, []string{
		"/bin/sh", "-c", installGitHubMCPScript, "crewship-github-mcp",
		strings.TrimSuffix(githubMCPSource, "/"), GitHubMCPServerPath,
		githubMCPAMD64Archive, githubMCPAMD64Binary, githubMCPARM64Archive, githubMCPARM64Binary,
	}, "0:0", nil)
	if err != nil {
		return fmt.Errorf("install pinned GitHub MCP server: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("install pinned GitHub MCP server exited %d: %s", code, strings.TrimSpace(stdout))
	}
	return nil
}
