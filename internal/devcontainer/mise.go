package devcontainer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/setupfail"
)

// Typed errors for mise validation failures.
var (
	ErrMiseInvalidToolName = errors.New("mise: invalid tool name")
	ErrMiseInvalidVersion  = errors.New("mise: invalid version")
	ErrMiseInvalidEnvKey   = errors.New("mise: invalid env key")
	ErrMiseInvalidEnvValue = errors.New("mise: invalid env value")
	ErrMiseTooManyTools    = errors.New("mise: too many tools (max 20)")
	ErrMiseTooManyEnvVars  = errors.New("mise: too many env vars (max 20)")
	ErrMiseInstallFailed   = errors.New("mise: install failed")
)

var (
	toolNameRe = regexp.MustCompile(`^[a-zA-Z0-9-]{1,50}$`)
	versionRe  = regexp.MustCompile(`^[a-zA-Z0-9.\-]{1,30}$`)
	envKeyRe   = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
)

// MiseConfig represents a mise tool configuration stored as JSON in the DB.
// It maps tool names to version strings.
type MiseConfig struct {
	// AICLICheck is Crewship publication policy, not a native mise setting.
	// Empty/record retains compatibility; required rejects unqualified builds.
	AICLICheck string            `json:"ai_cli_check,omitempty"`
	Lock       *MiseLockBundle   `json:"lock,omitempty"`
	Tools      map[string]string `json:"tools"`         // e.g., {"node": "22", "python": "3.12"}
	Env        map[string]string `json:"env,omitempty"` // e.g., {"NODE_OPTIONS": "--max-old-space-size=4096"}
}

// ParseMiseConfig parses either a JSON or a TOML string into MiseConfig.
//
// Mise's native config format is TOML (`.mise.toml`), so authors writing
// the `devcontainer.mise:` manifest field naturally use TOML — which is
// also what the examples in `examples/manifests/README.md` show. The DB
// stores the canonical JSON shape, so a JSON input is still accepted
// (and is what older callers serialised via `MiseConfig.toJSON()` write
// down). Detection is by leading non-whitespace character: `{` → JSON,
// anything else → TOML.
//
// The embedded TOML parser is intentionally minimal — mise configs only
// use `[tools]` + `[env]` sections with `key = "value"` pairs, so we
// don't pull a full TOML dependency just for this.
func ParseMiseConfig(data string) (*MiseConfig, error) {
	trimmed := strings.TrimLeft(data, " \t\r\n")
	if strings.HasPrefix(trimmed, "{") {
		var cfg MiseConfig
		if err := json.Unmarshal([]byte(data), &cfg); err != nil {
			return nil, fmt.Errorf("mise: invalid JSON: %w", err)
		}
		if err := cfg.Lock.Validate(); err != nil {
			return nil, err
		}
		if cfg.Tools == nil {
			cfg.Tools = make(map[string]string)
		}
		return &cfg, nil
	}
	return parseMiseTOML(data)
}

// miseFindCommentIndex returns the byte index of the first `#` that
// opens a real comment (i.e. lives outside any double-quoted string),
// or -1 if no comment is present. Mise TOML doesn't use single-quoted
// strings, so the only quote-aware state we track is whether we're
// currently inside a `"..."` span. Escape sequences inside quoted
// strings aren't expected for mise values (they're versions / env
// names) but a `\"` inside quotes is still tolerated as not closing
// the span, mirroring how the standard TOML grammar would handle it.
func miseFindCommentIndex(s string) int {
	inQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			if inQuote && i+1 < len(s) {
				i++ // skip the next byte; it's escaped
			}
		case '"':
			inQuote = !inQuote
		case '#':
			if !inQuote {
				return i
			}
		}
	}
	return -1
}

// parseMiseTOML is a minimal TOML parser scoped to the shape mise
// configs actually use: section headers `[tools]` / `[env]`, comments
// starting with `#`, blank lines, and string-valued key = "value" pairs.
// Anything else returns an error so users get a clear "use TOML or JSON"
// signal instead of silently dropping fields.
func parseMiseTOML(data string) (*MiseConfig, error) {
	cfg := &MiseConfig{
		Tools: make(map[string]string),
		Env:   make(map[string]string),
	}
	currentSection := ""
	for lineNo, raw := range strings.Split(data, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Section header.
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			currentSection = strings.TrimSpace(line[1 : len(line)-1])
			if currentSection != "tools" && currentSection != "env" {
				return nil, fmt.Errorf("mise: line %d: unsupported TOML section %q (want [tools] or [env])", lineNo+1, currentSection)
			}
			continue
		}
		// Key = value.
		eq := strings.IndexByte(line, '=')
		if eq < 0 {
			return nil, fmt.Errorf("mise: line %d: expected 'key = \"value\"', got %q", lineNo+1, line)
		}
		key := strings.TrimSpace(line[:eq])
		rawVal := strings.TrimSpace(line[eq+1:])
		// Strip trailing inline comment. The previous global-IndexByte
		// approach mis-fired on values like `"abc#def" # comment` —
		// the in-string `#` was found first and the parser then bailed
		// because the residual `"abc` didn't end in a quote. Walk the
		// string respecting double-quoted spans so a `#` inside a
		// quoted value never counts as the comment opener.
		if commentIdx := miseFindCommentIndex(rawVal); commentIdx >= 0 {
			rawVal = strings.TrimSpace(rawVal[:commentIdx])
		}
		// Values must be double-quoted strings — mise versions / env
		// values are always strings, so this keeps the grammar narrow.
		if !strings.HasPrefix(rawVal, "\"") || !strings.HasSuffix(rawVal, "\"") || len(rawVal) < 2 {
			return nil, fmt.Errorf("mise: line %d: value for %q must be a quoted string", lineNo+1, key)
		}
		val := rawVal[1 : len(rawVal)-1]
		switch currentSection {
		case "tools":
			cfg.Tools[key] = val
		case "env":
			cfg.Env[key] = val
		case "":
			return nil, fmt.Errorf("mise: line %d: %q outside any section (expected [tools] or [env] header first)", lineNo+1, key)
		}
	}
	return cfg, nil
}

// ToTOML converts MiseConfig to mise's native .mise.toml format.
func (c *MiseConfig) ToTOML() string {
	var b strings.Builder

	if len(c.Tools) > 0 {
		b.WriteString("[tools]\n")
		// Sort keys for deterministic output.
		keys := make([]string, 0, len(c.Tools))
		for k := range c.Tools {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(k)
			b.WriteString(" = \"")
			b.WriteString(c.Tools[k])
			b.WriteString("\"\n")
		}
	}

	if len(c.Env) > 0 {
		if len(c.Tools) > 0 {
			b.WriteString("\n")
		}
		b.WriteString("[env]\n")
		keys := make([]string, 0, len(c.Env))
		for k := range c.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(k)
			b.WriteString(" = \"")
			b.WriteString(c.Env[k])
			b.WriteString("\"\n")
		}
	}

	return b.String()
}

// Validate checks that tool names and versions are reasonable.
func (c *MiseConfig) Validate() error {
	if c.AICLICheck != "" && c.AICLICheck != "record" && c.AICLICheck != "required" {
		return fmt.Errorf("mise: ai_cli_check must be record or required")
	}
	if err := c.Lock.Validate(); err != nil {
		return err
	}
	if c.Lock != nil && len(c.Tools) == 0 {
		return fmt.Errorf("mise lock: tools are required")
	}
	if len(c.Tools) > 20 {
		return ErrMiseTooManyTools
	}
	if len(c.Env) > 20 {
		return ErrMiseTooManyEnvVars
	}

	for name, version := range c.Tools {
		if !toolNameRe.MatchString(name) {
			return fmt.Errorf("%w: %q", ErrMiseInvalidToolName, name)
		}
		if !versionRe.MatchString(version) {
			return fmt.Errorf("%w: %q", ErrMiseInvalidVersion, version)
		}
	}

	for key, value := range c.Env {
		if !envKeyRe.MatchString(key) {
			return fmt.Errorf("%w: %q", ErrMiseInvalidEnvKey, key)
		}
		if strings.ContainsRune(value, 0) {
			return fmt.Errorf("%w: contains null byte", ErrMiseInvalidEnvValue)
		}
		if strings.ContainsAny(value, "\n\r") {
			return fmt.Errorf("mise: env value for %q contains newline characters", key)
		}
		if strings.Contains(value, "MISE_EOF") {
			return fmt.Errorf("mise: env value for %q contains reserved delimiter", key)
		}
		if strings.Contains(value, "\"") {
			return fmt.Errorf("mise: env value for %q contains unescaped quotes", key)
		}
	}

	return nil
}

// IsEmpty returns true if no tools are configured.
func (c *MiseConfig) IsEmpty() bool {
	return len(c.Tools) == 0
}

// ExecFunc is a function that runs a command inside a container.
// Used to decouple from Docker SDK.
type ExecFunc func(ctx context.Context, containerID string, cmd []string, user string, env []string) (stdout string, exitCode int, err error)

const (
	miseBootstrapVersion = "2026.12.3"
	miseBootstrapSHA256  = "3a027e747fa1febff049b88fe28612cf058373deb1d7157a3ac9969e7baad36c"
	miseBootstrapURL     = "https://github.com/jdx/mise/releases/download/v" + miseBootstrapVersion + "/install.sh"
	miseBootstrapPath    = "/usr/local/bin/mise"
	miseBootstrapHelpers = "/usr/sbin:/usr/bin:/sbin:/bin"
)

// The pinned installer embeds checksums for its own release's archives.
// Keep its platform and compression detection, but exclude inherited
// installer settings, shell hooks and tool configuration. Preserve network
// settings without copying proxy credentials to subprocess arguments.
const miseBootstrapScript = `
set -eu
for name in $(compgen -e); do
  case "$name" in
    http_proxy|https_proxy|all_proxy|no_proxy|HTTP_PROXY|HTTPS_PROXY|ALL_PROXY|NO_PROXY|SSL_CERT_FILE|SSL_CERT_DIR|CURL_CA_BUNDLE) ;;
    *) export -n "$name" ;;
  esac
done
export PATH="$1"
umask 077
scratch=$(mktemp -d /tmp/crewship-mise.XXXXXXXX)
trap 'rm -rf -- "$scratch"' EXIT
export HOME="$scratch" TMPDIR="$scratch"
# Network tools can include proxy configuration in diagnostics.
if ! curl --disable --fail --silent --location --proto '=https' --proto-redir '=https' --retry 2 -o "$scratch/install.sh" "$2" >/dev/null 2>&1; then
  printf '%s\n' 'could not download pinned mise bootstrap' >&2
  exit 1
fi
actual=$(sha256sum "$scratch/install.sh")
if [ "${actual%% *}" != "$3" ]; then
  printf '%s\n' 'mise bootstrap checksum mismatch' >&2
  exit 1
fi
export MISE_VERSION="$4" MISE_INSTALL_PATH="$scratch/mise"
export MISE_INSTALL_FROM_GITHUB=1 MISE_INSTALL_SKIP_IF_EXISTS=0 MISE_INSTALL_HELP=0
if ! /bin/sh "$scratch/install.sh" >/dev/null 2>&1; then
  printf '%s\n' 'pinned mise installer could not verify and install the release archive' >&2
  exit 1
fi
[ ! -d "$5" ]
install -m 0755 "$scratch/mise" "$5"
`

// InstallMise installs and verifies the pinned release as root. The binary
// lives outside root's home so the agent can execute it.
func InstallMise(ctx context.Context, containerID string, exec ExecFunc) error {
	stdout, exitCode, err := exec(ctx, containerID, []string{
		"/bin/bash", "-p", "-c", miseBootstrapScript, "crewship-mise",
		miseBootstrapHelpers, miseBootstrapURL, miseBootstrapSHA256, miseBootstrapVersion, miseBootstrapPath,
	}, "0:0", nil)
	if err != nil {
		return setupfail.Wrap("mise_download", "", errors.Join(ErrMiseInstallFailed, err))
	}
	if exitCode != 0 {
		return setupfail.Exit("mise_download", "", exitCode, stdout, ErrMiseInstallFailed)
	}

	// Verify installation.
	stdout, exitCode, err = exec(ctx, containerID, []string{
		"/bin/bash", "-p", "-c", `version=$(/usr/bin/env -i PATH=/usr/bin:/bin "$1" --version 2>/dev/null) || exit 1
case "${version#v}" in
  "$2"|"$2 "*) ;;
  *) printf '%s\n' 'mise installed version did not match the pinned release' >&2; exit 1 ;;
esac`, "crewship-mise", miseBootstrapPath, miseBootstrapVersion,
	}, "0:0", nil)
	if err != nil {
		return setupfail.Wrap("mise_verify", "", errors.Join(ErrMiseInstallFailed, err))
	}
	if exitCode != 0 {
		return setupfail.Exit("mise_verify", "", exitCode, stdout, ErrMiseInstallFailed)
	}

	return nil
}

// Where mise lives in the image, and why it is not the agent's home.
//
// /home/agent is a per-crew named volume at runtime. Anything the build puts
// under it is hidden the moment the volume mounts — the volume takes its
// content from the FIRST image that mounted it (or from the init container
// that chowns it), never from a rebuilt one. Tools mise installed under
// ~/.local/share/mise were therefore present in the image and absent in the
// running container: on 2026-09-06 a wizard-built crew's `claude` (2.1.261,
// shim and all) sat in crewship-cache:… while the container had an empty
// /home/agent/.local. Every mise path is pinned under /opt/mise, which is
// image-resident and not a mount point, and the same MISE_* variables are
// exported to the runtime container (MiseRuntimeEnv) so the shims resolve.
const miseRoot = "/opt/mise"

// miseAgentDirs are the directories mise itself owns. Created as root and
// chowned to the agent user before any agent-side mise invocation — see the
// comment in InstallMiseTools.
var miseAgentDirs = []string{
	miseRoot + "/config",
	miseRoot + "/data",
	miseRoot + "/state",
	miseRoot + "/cache",
}

// miseAgentDirParents are the roots holding miseAgentDirs, chowned
// non-recursively so the agent can create siblings (mise writes lock files
// next to its dirs).
var miseAgentDirParents = []string{
	miseRoot,
}

// miseConfigFile is the global mise config the build writes and the runtime
// reads (MISE_GLOBAL_CONFIG_FILE).
const miseConfigFile = miseRoot + "/config/config.toml"

// miseBuildEnv pins every directory mise resolves at BUILD time under
// /opt/mise, so `mise install` cannot fall back to a path under the agent's
// home (hidden by the volume later) or one that was not prepared and chowned.
var miseBuildEnv = [][2]string{
	{"MISE_CONFIG_DIR", miseRoot + "/config"},
	{"MISE_DATA_DIR", miseRoot + "/data"},
	{"MISE_STATE_DIR", miseRoot + "/state"},
	{"MISE_CACHE_DIR", miseRoot + "/cache"},
	{"MISE_GLOBAL_CONFIG_FILE", miseConfigFile},
}

// MiseRuntimeEnv is what the running container gets (ensureAgentToolPath →
// image ENV, /etc/environment, runtime env): the read-only parts — config,
// data, global config — where the build left them under /opt/mise, and the
// two mise writes to at every invocation — cache and state — under the
// agent's home, which is the writable volume. The crew container runs with a
// read-only root filesystem; pointing cache at /opt/mise there made every
// `claude` invocation print "mise WARN failed to write cache file … Read-only
// file system" into the adapter's stderr.
var MiseRuntimeEnv = [][2]string{
	{"MISE_CONFIG_DIR", miseRoot + "/config"},
	{"MISE_DATA_DIR", miseRoot + "/data"},
	{"MISE_STATE_DIR", "/home/agent/.local/state/mise"},
	{"MISE_CACHE_DIR", "/home/agent/.cache/mise"},
	{"MISE_GLOBAL_CONFIG_FILE", miseConfigFile},
}

// miseAgentEnv is miseBuildEnv plus HOME, as the exec env of every
// agent-side mise call at build time.
var miseAgentEnv = func() []string {
	env := []string{"HOME=/home/agent"}
	for _, kv := range miseBuildEnv {
		env = append(env, kv[0]+"="+kv[1])
	}
	return env
}()

// InstallMiseTools writes the mise config and runs `mise install`.
// Runs as agent user (user "1001:1001"); mise installs under /opt/mise (see miseRoot).
func InstallMiseTools(ctx context.Context, containerID string, cfg *MiseConfig, exec ExecFunc) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.IsEmpty() {
		return nil
	}

	toml := cfg.ToTOML()

	// Create every directory mise writes to, as root, before handing them to
	// the agent user. All four roots (config, data, state, cache) live under
	// /opt/mise — see miseRoot for why not the agent's home — and the MISE_*
	// variables in miseAgentEnv point every mise call at them, so `mise
	// install` running as 1001 never touches a path that was not prepared
	// and chowned. (Its ancestor under ~/.local died with "create_dir_all:
	// ~/.local/state/mise/tracked-configs: Permission denied" on a root-owned
	// home; the same rule applies here, hence the explicit chown.)
	stdout, exitCode, err := exec(ctx, containerID, []string{
		"sh", "-c", "mkdir -p " + strings.Join(miseAgentDirs, " ") +
			" && chown 1001:1001 " + strings.Join(miseAgentDirParents, " ") +
			" && cat > " + miseConfigFile + " << 'MISE_EOF'\n" + toml + "MISE_EOF",
	}, "0:0", nil)
	if err != nil {
		return setupfail.Wrap("mise_config", "", err)
	}
	if exitCode != 0 {
		return setupfail.Exit("mise_config", "", exitCode, stdout, nil)
	}

	if cfg.Lock != nil {
		if err := writeMiseLock(ctx, containerID, cfg.Lock, exec); err != nil {
			return err
		}
	}

	// Hand the mise-owned subtrees to the agent user in full.
	chown := append([]string{"chown", "-R", "1001:1001"}, miseAgentDirs...)
	stdout, exitCode, err = exec(ctx, containerID, chown, "0:0", nil)
	if err != nil {
		return setupfail.Wrap("mise_ownership", "", err)
	}
	if exitCode != 0 {
		return setupfail.Exit("mise_ownership", "", exitCode, stdout, nil)
	}

	// Install tools as agent user.
	installArgs := []string{"mise", "install", "--yes"}
	if cfg.Lock != nil {
		installArgs = append(installArgs, "--locked", "--force")
	}
	stdout, exitCode, err = exec(ctx, containerID, installArgs, "1001:1001", miseAgentEnv)
	if err != nil {
		return setupfail.Wrap("mise_install_tools", "", err)
	}
	if exitCode != 0 {
		return setupfail.Exit("mise_install_tools", "", exitCode, stdout, nil)
	}

	// Reshim to ensure shims are up to date.
	stdout, exitCode, err = exec(ctx, containerID, []string{
		"mise", "reshim",
	}, "1001:1001", miseAgentEnv)
	if err != nil {
		return setupfail.Wrap("mise_reshim", "", err)
	}
	if exitCode != 0 {
		return setupfail.Exit("mise_reshim", "", exitCode, stdout, nil)
	}

	// Verify every shim resolves to something executable.
	//
	// `mise reshim` exiting 0 says nothing about whether the shim TARGET
	// exists. Before #1787 the shims pointed at /root/.local/bin/mise — mode
	// 0700 on the devcontainer bases — and reshim reported success all the
	// same. The result is the failure shape worth engineering against: a
	// dangling symlink is skipped SILENTLY by PATH lookup, so the agent falls
	// through to whatever the base image ships and the pin serves a DIFFERENT
	// VERSION. Not a missing binary anyone would notice — a wrong one.
	//
	// Measured on a crew provisioned before that fix: pinned terraform 1.9,
	// running v1.15.7, nothing logged.
	//
	// Checked by walking the shim directory rather than the configured tool
	// names, because one tool installs several shims (node brings npm and
	// npx) and the mapping is mise's to know, not ours. `[ -e ]` follows the
	// link, so a dangling one fails it.
	if err := verifyMiseShims(ctx, containerID, exec); err != nil {
		return err
	}

	return nil
}

// MiseShimsDir is where `mise reshim` writes, given MISE_DATA_DIR. On the
// agent's PATH through AgentToolPathDirs.
const MiseShimsDir = miseRoot + "/data/shims"

// miseShimsDir keeps the older name for the verification below.
const miseShimsDir = MiseShimsDir

// Keep project WORKDIR/config/trust out of image-global installation readiness.
const miseMissingInstallCheck = `cd / || exit $?; missing=$(MISE_CEILING_PATHS=/ mise ls --global --missing --no-header) || exit $?; ` +
	`[ -z "$missing" ] || { printf 'missing mise installations: %s\n' "$missing"; exit 1; }; `

// verifyMiseShims fails when any shim mise just wrote does not resolve.
func verifyMiseShims(ctx context.Context, containerID string, exec ExecFunc) error {
	// `[ -L ]` before `[ -e ]` is what keeps an empty directory from failing
	// the build. With no shims the glob stays literal, so `$s` is the pattern
	// itself — which is neither a symlink nor an existing file, and would
	// otherwise be reported as a broken shim named "*". Blocking provisioning
	// on a crew whose tools happen to produce no shims would be a worse bug
	// than the one this check exists for.
	stdout, exitCode, err := exec(ctx, containerID, []string{
		"sh", "-c",
		miseMissingInstallCheck +
			`broken=""; for s in ` + miseShimsDir + `/*; do ` +
			`[ -e "$s" ] && continue; ` +
			`[ -L "$s" ] || continue; ` +
			`broken="$broken $(basename "$s")"; done; ` +
			`[ -z "$broken" ] || { echo "$broken"; exit 1; }`,
	}, "1001:1001", miseAgentEnv)
	if err != nil {
		return setupfail.Wrap("mise_tool_check", "", errors.Join(ErrMiseInstallFailed, err))
	}
	if exitCode != 0 {
		// The pinned versions would silently be replaced by the base image's.
		failed := setupfail.Exit("mise_tool_check", "", exitCode, stdout, ErrMiseInstallFailed)
		if failed.Kind == setupfail.Unknown {
			failed.Kind = setupfail.NotFound // the check printed the names of broken shims
		}
		return failed
	}
	return nil
}
