package devcontainer

import (
	"context"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/setupfail"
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

// A compatible base may already contain the destination. Check each component
// from the root outwards, so once a parent is trusted the agent cannot replace
// the next component between validation and use.
const githubMCPInstallDirectoryGuard = `trusted_path() {
  [ ! -L "$1" ] &&
  ownership=$(stat -c '%u %a' -- "$1") &&
  [ "${ownership%% *}" = 0 ] &&
  [ "$(( 0${ownership#* } & 022 ))" -eq 0 ]
}
trusted_directory() {
  if [ ! -e "$1" ] && [ ! -L "$1" ]; then
    mkdir -m 0755 -- "$1" || return 1
  fi
  [ -d "$1" ] && trusted_path "$1"
}
trusted_destination() {
  if [ ! -e "$1" ] && [ ! -L "$1" ]; then
    return 0
  fi
  [ -f "$1" ] && trusted_path "$1"
}
`

// Fetch at build time. Extract only the required member of the verified
// archive and keep it outside writable agent volumes.
const installGitHubMCPScript = `set -eu
PATH=/usr/bin:/bin
export PATH
umask 077
` + githubMCPInstallDirectoryGuard + `
if ! trusted_directory / || ! trusted_directory /opt ||
   ! trusted_directory /opt/crewship || ! trusted_directory "${2%/*}" ||
   ! trusted_destination "$2"; then
  printf '%s\n' 'GitHub MCP installation path is not a trusted image path' >&2
  exit 1
fi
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
install -m 0755 "$tmp/github-mcp-server" "$2"
`

// Exec inherits the base image's environment. Clear variables affecting shell
// initialization, binary loading, and archive tools before starting the script.
var githubMCPInstallerEnv = []string{
	"ENV=", "BASH_ENV=", "LD_PRELOAD=", "LD_LIBRARY_PATH=", "LD_AUDIT=",
	"TAR_OPTIONS=", "GZIP=",
}

func installGitHubMCPServer(ctx context.Context, containerID string, exec ExecFunc) error {
	stdout, code, err := exec(ctx, containerID, []string{
		"/bin/sh", "-c", installGitHubMCPScript, "crewship-github-mcp",
		strings.TrimSuffix(githubMCPSource, "/"), GitHubMCPServerPath,
		githubMCPAMD64Archive, githubMCPAMD64Binary, githubMCPARM64Archive, githubMCPARM64Binary,
	}, "0:0", githubMCPInstallerEnv)
	if err != nil {
		return fmt.Errorf("install pinned GitHub MCP server: %w", err)
	}
	if code != 0 {
		return setupfail.Exit("github_mcp_server", "", code, stdout, nil)
	}
	return nil
}
