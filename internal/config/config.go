package config

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/httpsafe"
	"github.com/crewship-ai/crewship/internal/journal"
	"gopkg.in/yaml.v3"
)

// envBool parses a boolean env override accepting the common idiomatic
// variants ("true"/"1"/"yes"/"on"/"y"/"t", case-insensitive, with the
// inverse for false). Returns ok=false when the value is unset or doesn't
// resolve to either polarity so the caller can preserve the YAML default
// instead of silently coercing typos to false. Unknown non-empty values
// are surfaced via stderr — mirrors the logging package's policy on
// unrecognized inputs (see internal/logging/logger.go parseLevel).
func envBool(name string) (val, ok bool) {
	raw := os.Getenv(name)
	if raw == "" {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on", "y", "t":
		return true, true
	case "false", "0", "no", "off", "n", "f":
		return false, true
	default:
		fmt.Fprintf(os.Stderr, "config: unrecognized boolean for %s=%q, ignoring\n", name, raw)
		return false, false
	}
}

// Config holds all configuration for the crewship server, including server,
// IPC, container, storage, state, logging, auth, LLM proxy, Keeper, and license settings.
type Config struct {
	pathSources map[string]string // effective explicit path origins, populated while loading

	Skills      httpsafe.GitImportPolicy `yaml:"skills"`
	Server      ServerConfig             `yaml:"server"`
	IPC         IPCConfig                `yaml:"ipc"`
	Container   ContainerConfig          `yaml:"container"`
	Storage     StorageConfig            `yaml:"storage"`
	State       StateConfig              `yaml:"state"`
	Logging     LoggingConfig            `yaml:"logging"`
	Auth        AuthConfig               `yaml:"auth"`
	LLMProxy    LLMProxyConfig           `yaml:"llm_proxy"`
	Keeper      KeeperConfig             `yaml:"keeper"`
	Credentials CredentialsConfig        `yaml:"credentials"`
	License     LicenseConfig            `yaml:"license"`
	Composio    ComposioConfig           `yaml:"composio"`
	Documents   DocumentsConfig          `yaml:"documents"`
	Diff        DiffConfig               `yaml:"diff"`
	Slides      SlidesConfig             `yaml:"slides"`
	GridCraft   GridCraftConfig          `yaml:"gridcraft"`
	Mooring     MooringConfig            `yaml:"mooring"`
	CraftNative CraftNativeConfig        `yaml:"craft_native"`
	Audit       AuditConfig              `yaml:"audit"`

	LocalModels  LocalModelsConfig  `yaml:"local_models"`
	Orchestrator OrchestratorConfig `yaml:"orchestrator"`
}

// AuditConfig names an immutable external keyring. Normal boot publishes the
// app-owned default in DataDir; secret keys are never serialized in config.
type AuditConfig struct {
	KeyringPath string               `yaml:"keyring_path"`
	Keys        *journal.SigningKeys `yaml:"-" json:"-"`
}

// OrchestratorConfig holds settings for the agent-run orchestrator's
// admission control.
type OrchestratorConfig struct {
	// MaxConcurrentRuns bounds the number of agent-run exec fan-outs that
	// may be in flight at once (internal/orchestrator's runSem). Overridden
	// by the CREWSHIP_MAX_CONCURRENT_RUNS env var when set — env takes
	// precedence over this field, which takes precedence over the
	// orchestrator package's built-in default of 8. The cap is sized once
	// at orchestrator construction, so a change here (or via the env var)
	// requires a server restart to take effect.
	MaxConcurrentRuns int `yaml:"max_concurrent_runs"`
}

// LocalModelsConfig points coding agents at an OpenAI-compatible local
// model server (Ollama, LM Studio, llama.cpp). Distinct from
// Keeper.OllamaURL, which serves the daemon's own internal Keeper layer:
// this URL is handed to agent CLIs *inside crew containers*, so it must be
// reachable from the container's perspective ("host.docker.internal"
// reaches the Docker host). Empty = the local-model path is disabled.
type LocalModelsConfig struct {
	BaseURL string `yaml:"base_url"`
}

// LicenseConfig holds the path to the license key file.
type LicenseConfig struct {
	FilePath string `yaml:"file_path"`
}

// ServerConfig holds HTTP server settings such as bind address, port, and shutdown timeout.
type ServerConfig struct {
	Host            string        `yaml:"host"`
	Port            int           `yaml:"port"`
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
}

// IPCConfig holds the Unix socket path used for inter-process communication
// between the main server and sidecar containers.
type IPCConfig struct {
	SocketPath string `yaml:"socket_path"`
}

// ProvisioningResources bounds concurrent image builds across workspaces and
// the temporary install container used by Docker and Podman.
type ProvisioningResources struct {
	MaxConcurrent   int     `yaml:"max_concurrent"`
	ScratchMemoryMB int     `yaml:"scratch_memory_mb"`
	ScratchCPUs     float64 `yaml:"scratch_cpus"`
}

// ContainerConfig holds container runtime settings including provider type,
// runtime image, resource limits, and sidecar configuration.
type ContainerConfig struct {
	InstanceID string `yaml:"-"` // loaded from DATA_DIR, never from workspace backups.

	QuotaHelperNamespace string                `yaml:"quota_helper_namespace"` // immutable per-database helper identity
	QuotaHelperSocket    string                `yaml:"quota_helper_socket"`    // trusted root helper; empty disables enforced persistent quotas
	Provider             string                `yaml:"provider"`               // "docker" | "apple" | "auto"
	RuntimeImage         string                `yaml:"runtime_image"`
	DefaultRuntime       string                `yaml:"default_runtime"` // "runc" | "runsc" (gVisor) | "kata-runtime" | "sysbox-runc"
	Network              string                `yaml:"network"`
	ContainerPrefix      string                `yaml:"container_prefix"` // Container name prefix for multi-instance isolation
	DefaultMemoryMB      int                   `yaml:"default_memory_mb"`
	DefaultCPUs          float64               `yaml:"default_cpus"`
	Build                ProvisioningResources `yaml:"build"`
	SidecarEnabled       bool                  `yaml:"sidecar_enabled"` // enable sidecar proxy for credential injection

	// PrepareCrewsAhead builds the environment of crews created by onboarding,
	// and the stock one of a new installation, before anyone sends a message,
	// and refreshes recently used crews a new version can no longer run as is.
	// Off turns off this preparation only, not the build after an agent is added.
	PrepareCrewsAhead bool `yaml:"prepare_crews_ahead"`

	// SidecarBinaryPath is the host path to the crewship-sidecar binary to
	// bind-mount into crew containers. When set, it overrides whatever the
	// base image has baked in at /usr/local/bin/crewship-sidecar.
	// Empty = autodetect next to the crewship binary, then /usr/local/bin.
	// If nothing is found, no bind mount is added (falls back to baked-in
	// sidecar in the default runtime image).
	SidecarBinaryPath string `yaml:"sidecar_binary_path"`

	// EntrypointPath is the host path to entrypoint.sh to bind-mount into
	// crew containers. When set, the container's Entrypoint is forced to
	// /usr/local/bin/entrypoint.sh so custom base images (debian, ubuntu)
	// use our init script instead of their default /bin/sh.
	// Empty = autodetect; see SidecarBinaryPath for the same semantics.
	EntrypointPath string `yaml:"entrypoint_path"`

	// AgentCLIBinaryPath selects the packaged, static Linux Crewship client for
	// read-only delivery into agent containers. It is independent of the server
	// executable: a macOS/Windows server cannot execute inside a Linux runtime.
	AgentCLIBinaryPath string `yaml:"agent_cli_binary_path"`

	// IdleRuntimeRetentionDays removes this installation's stopped runtime
	// containers of live crews once they have been stopped this many days.
	// Volumes and host data stay; the next start recreates the container.
	// 0 (default) disables it.
	IdleRuntimeRetentionDays int `yaml:"idle_runtime_retention_days"`
	// EgressFenceCrews opts named crews (slug or id) into the network-layer
	// egress fence (#1368, pilot). Empty = off for every crew. Applies only to
	// restricted, non-privileged crews on the runc runtime.
	EgressFenceCrews []string `yaml:"egress_fence_crews"`
	// CrewNetworkAll opts every crew into a separate Docker bridge. Turning
	// it off restores the selections in CrewNetworkCrews. nil: the operator
	// did not say, and the choice recorded for the installation applies
	// (internal/crewnetworks). Off and not set are different answers.
	CrewNetworkAll *bool `yaml:"crew_network_all"`
	// CrewNetworkAuto and CrewNetworkSource are filled at startup from that
	// recorded choice, never from the configuration.
	CrewNetworkAuto   bool   `yaml:"-"`
	CrewNetworkSource string `yaml:"-"`
	// AllowPrivilegedCrews lets a workspace that an instance administrator
	// allowed run privileged crews. Off by default: a privileged crew can
	// reach the host's devices and so, on a rootful runtime, the host itself.
	AllowPrivilegedCrews bool `yaml:"allow_privileged_crews"`
	// CrewNetworkCrews opts named crews (slug or id) into their own bridge.
	CrewNetworkCrews []string `yaml:"crew_network_crews"`
	// CrewNetworkPool is the IPv4 range crew networks take small (/27)
	// subnets from. It must not overlap a host route.
	CrewNetworkPool string `yaml:"crew_network_pool"`
	// CacheEviction is retained for configuration compatibility. Image collection
	// is ownership-scoped and off by default. True is a deprecated explicit
	// opt-in alias; CREWSHIP_IMAGE_GC overrides it. No independent sweeper runs.
	CacheEviction bool `yaml:"cache_eviction"`
}

// StorageConfig holds file storage settings for agent outputs and logs.
type StorageConfig struct {
	// RunOutputPath is host-private retained execution output, never mounted
	// into workloads. Empty explicitly disables host capture.
	RunOutputPath                    string `yaml:"run_output_path"`
	RunOutputMaxBytes                int64  `yaml:"run_output_max_bytes"`
	RunOutputMaxRuns                 int    `yaml:"run_output_max_runs"`
	PageStudioOrigin                 string `yaml:"page_studio_origin"`                   // Public browser origin; independent of internal API transport.
	PageRuntimeDevelopmentSameOrigin bool   `yaml:"page_runtime_development_same_origin"` // Reviewed demos only; no process isolation guarantee.
	PageBuildImage                   string `yaml:"page_build_image"`                     // Pinned image digest; empty disables builds.
	PageRuntimeOrigin                string `yaml:"page_runtime_origin"`                  // Separate-site public bootstrap origin.
	PageProjectsPath                 string `yaml:"page_projects_path"`                   // Protected host directory; empty disables custom project storage.
	Provider                         string `yaml:"provider"`                             // "localfs" (s3 on the v0.2 roadmap; see validStorageProviders)
	BasePath                         string `yaml:"base_path"`
	LogPath                          string `yaml:"log_path"`
	// MemoryRoot is the parent directory for workspace-tier memory.
	// Each workspace gets a subdirectory MemoryRoot/{workspace_id}
	// that holds AGENT.md / CREW.md / topics/ etc. for the cross-
	// crew tier injected via [WORKSPACE MEMORY]. Empty disables the
	// tier — orchestrator's buildWorkspaceMemoryBlock no-ops when no
	// WorkspaceMemoryProvider is wired, so absence is safe.
	// Production wires this to {DataDir.Root}/memory via cmd_start.
	MemoryRoot string `yaml:"memory_root"`
}

// StateConfig holds key-value state storage settings.
type StateConfig struct {
	Provider string `yaml:"provider"` // "bbolt" (postgres on the v0.2 roadmap)
	BoltPath string `yaml:"bolt_path"`
}

// LoggingConfig holds structured logging settings for level and output format.
type LoggingConfig struct {
	Level  string `yaml:"level"`  // "debug" | "info" | "warn" | "error"
	Format string `yaml:"format"` // "json" | "text"
}

// DefaultBootstrapWindow is the lifetime of a first-run setup code.
const DefaultBootstrapWindow = 30 * time.Minute

// AuthConfig holds authentication settings including JWT secrets, WebSocket
// token expiry, internal token for IPC auth, and signup policy.
type AuthConfig struct {
	PublicPagePasswords PublicPagePasswordsConfig `yaml:"public_page_passwords"`
	JWTSecret           string                    `yaml:"jwt_secret"`
	WSTokenExpiry       time.Duration             `yaml:"ws_token_expiry"`
	NextjsURL           string                    `yaml:"nextjs_url"`
	InternalToken       string                    `yaml:"internal_token"`
	AllowSignup         bool                      `yaml:"allow_signup"`
	GoogleClientID      string                    `yaml:"google_client_id"`
	GoogleSecret        string                    `yaml:"google_client_secret"`

	// BootstrapDataDir is the resolved installation root. Only the server
	// startup path supplies it, independently of storage and database paths.
	BootstrapDataDir string `yaml:"-" json:"-"`
	// Non-positive durations use DefaultBootstrapWindow.
	BootstrapWindow time.Duration `yaml:"bootstrap_window"`
}

// LLMProxyConfig holds settings for the LLM proxy that tracks token usage
// and performs health checks on upstream providers.
type LLMProxyConfig struct {
	Enabled             bool          `yaml:"enabled"`
	TokenSyncInterval   time.Duration `yaml:"token_sync_interval"`
	HealthCheckInterval time.Duration `yaml:"health_check_interval"`
}

// CredentialsConfig gates the credentials-v2 delivery model (PRD "agent never
// sees credentials", Crewship 1.0). Both default to false; enabling them is a
// staged rollout.
type CredentialsConfig struct {
	// DeliveryV2 enforces creddelivery.Decide refusals for every credential.
	// When false, only SEALED and handle_only refusals are enforced and other
	// refusals are logged and audited as warnings.
	DeliveryV2 bool `yaml:"delivery_v2"`
	// MCPGatewayV1 routes HTTP MCP servers through the sidecar MCP gateway
	// (/mcp/gateway/v1/{server_id}); the agent's MCP config then contains only
	// the sidecar URL and the per-run agent token.
	MCPGatewayV1 bool `yaml:"mcp_gateway_v1"`
	// GitHubBroker keeps GitHub tokens in the sidecar for the whole server: gh
	// and git in the agent hold a placeholder that works only while their run
	// lasts. Off by default.
	GitHubBroker bool `yaml:"github_broker"`

	githubBrokerErr error
}

// githubBrokerEnv is read strictly, unlike envBool: a typo must not leave the
// protection off without anybody noticing.
const githubBrokerEnv = "CREWSHIP_GITHUB_BROKER"

func (c *CredentialsConfig) applyGitHubBrokerEnv() {
	raw, set := os.LookupEnv(githubBrokerEnv)
	if !set {
		return
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		c.GitHubBroker = true
	case "false", "0", "no", "off":
		c.GitHubBroker = false
	default:
		c.githubBrokerErr = fmt.Errorf("%s must be true or false, got %q", githubBrokerEnv, raw)
	}
}

// KeeperConfig holds settings for the Keeper AI assistant, which uses a local
// Ollama model for on-device intelligence.
type KeeperConfig struct {
	Enabled   bool   `yaml:"enabled"`
	OllamaURL string `yaml:"ollama_url"`
	Model     string `yaml:"model"`
}

// ComposioServerKeyNotice is what the start log and `crewship doctor` say while
// COMPOSIO_API_KEY is still set.
const ComposioServerKeyNotice = "COMPOSIO_API_KEY is set but Crewship no longer uses it. Each workspace saves its own Composio key. " +
	"Revoke this key in Composio and check how it was used there: earlier versions shared it with every workspace, and removing the variable does not invalidate it"

// ComposioConfig configures the Composio managed-integration provider. Every
// workspace saves its own key; APIKey is read only to say that it is not used.
// BaseURL is optional and defaults to the Composio production host inside the
// client.
type ComposioConfig struct {
	Enabled bool   `yaml:"enabled"`
	APIKey  string `yaml:"api_key"`
	BaseURL string `yaml:"base_url"`
	// DefaultConnector, when true, gives EVERY agent a workspace-wide
	// default Composio MCP connector (full access to all connected apps)
	// unless the agent has an explicit per-agent Composio binding, AND
	// turns legacy (non-Composio) MCP servers OFF at resolve time. Set via
	// COMPOSIO_DEFAULT_CONNECTOR (true/1 → on; default off). Unlike APIKey
	// this NEVER auto-enables the provider — it is a behaviour flag layered
	// on top of an already-configured Composio.
	DefaultConnector bool `yaml:"default_connector"`
}

// Default returns a Config populated with sensible defaults for all settings.
func Default() *Config {
	paths := platformDefaultPaths()
	return &Config{
		Server: ServerConfig{
			Host:            "0.0.0.0",
			Port:            8080,
			ShutdownTimeout: 10 * time.Second,
		},
		IPC: IPCConfig{
			SocketPath: paths.Socket,
		},
		Container: ContainerConfig{
			Provider:          "docker",
			RuntimeImage:      "debian:bookworm-slim",
			DefaultRuntime:    "runc",
			PrepareCrewsAhead: true,
			Network:           "crewship-agents",
			// 512 MiB was a debug-era guess from before the Claude/Gemini
			// CLIs and MCP servers landed inside the container. Real agent
			// runs reliably tripped Docker OOM-kill (exit 137) on
			// concurrent dispatch — observed when 15 issues were started
			// against 4 crews on dev1 (39 GiB host). Bumped to 8 GiB so a
			// single crew container can host its 3 agents plus the MCP
			// processes without thrashing. Operators with smaller hosts
			// override via crews.container_memory_mb or config.
			DefaultMemoryMB: 8192,
			DefaultCPUs:     2.0,
		},
		Storage: StorageConfig{
			Provider: "localfs",
			BasePath: paths.Base,
			LogPath:  paths.Log,
		},
		State: StateConfig{
			Provider: "bbolt",
			BoltPath: paths.Bolt,
		},
		Logging: LoggingConfig{
			Level:  "info",
			Format: "json",
		},
		Auth: AuthConfig{
			BootstrapWindow: DefaultBootstrapWindow,
			WSTokenExpiry:   5 * time.Minute,
			NextjsURL:       "http://localhost:8080",
			AllowSignup:     false,
		},
		LLMProxy: LLMProxyConfig{
			Enabled:             true,
			TokenSyncInterval:   30 * time.Second,
			HealthCheckInterval: 60 * time.Second,
		},
		Keeper: KeeperConfig{
			Enabled:   false,
			OllamaURL: "http://localhost:11434",
			// PR-Z Z.2: no default model. Operator must set cfg.keeper.model
			// (or the KEEPER_MODEL env var — see applyEnvOverrides below)
			// explicitly when enabling Keeper. F3 (PR-B) replaces this with
			// cfg.auxiliary.keeper.model defaulting to claude-haiku-4-5.
			Model: "",
		},
		Orchestrator: OrchestratorConfig{
			MaxConcurrentRuns: 8,
		},
	}
}

// Load reads configuration from the given YAML file path (if non-empty),
// applies environment variable overrides, auto-generates missing secrets,
// and validates the result.
func Load(path string) (*Config, error) {
	cfg := Default()

	if path != "" {
		if err := loadFromFile(cfg, path); err != nil {
			return nil, fmt.Errorf("load config file: %w", err)
		}
	}

	applyEnvOverrides(cfg)
	if path := os.Getenv(journal.SigningKeysPathEnv); path != "" {
		cfg.Audit.KeyringPath = path
	}
	var auditErr error
	cfg.Audit.Keys, auditErr = journal.LoadSigningKeys(cfg.Audit.KeyringPath)
	if auditErr != nil {
		return nil, fmt.Errorf("audit key configuration: %w", auditErr)
	}
	capturePathEnvSources(cfg)

	// Autodetect sidecar binary + entrypoint.sh paths when not explicitly set.
	// Since the legacy agent-runtime image (with baked-in sidecar) has been
	// removed, these bind mounts are now mandatory — any Linux base image the
	// user brings needs them injected from the host. Fail fast if missing so
	// the operator sees an actionable reinstall hint (sidecarReinstallHint)
	// instead of a cryptic runtime crash inside the agent container.
	if err := autodetectSidecarPaths(cfg); err != nil {
		return nil, err
	}

	// Derive the sidecar enable flag AFTER path resolution. autodetectSidecarPaths
	// (and the CREWSHIP_SIDECAR_PATH override in applyEnvOverrides) are what
	// populate SidecarBinaryPath in the common no-env deployment; running the
	// auto-enable inside applyEnvOverrides — before either had executed — meant
	// the autodetected binary never flipped the flag, so the orchestrator skipped
	// startSidecar and /escalate, expose-port and MCP-memory all hit ECONNREFUSED
	// on :9119. This is the live-correct placement of issue #541's fix.
	deriveSidecarEnabled(cfg)

	// Auto-derive NextjsURL from server port if not explicitly overridden.
	// In single binary mode, the internal resolver calls itself on the same port.
	if os.Getenv("CREWSHIP_NEXTJS_URL") == "" {
		cfg.Auth.NextjsURL = fmt.Sprintf("http://localhost:%d", cfg.Server.Port)
	}

	// Derive the internal-token master when none was explicitly configured
	// (no `internal_token:` in the file, no CREWSHIP_INTERNAL_TOKEN env). An
	// explicit value always wins — this block only fills the gap.
	//
	// #1385: the master must be STABLE across server restarts. It keys the
	// crew-bound tokens (crwv1.<ws>.<crew>.<hmac>) minted into surviving agent
	// containers; if the master changes on restart, every live container's
	// token is rejected forever ("invalid crew-bound token") with no
	// self-healing. A per-boot random (the old behavior) guaranteed that
	// breakage on every restart. Deriving it deterministically from the
	// PERSISTED ENCRYPTION_KEY (bootstrapped once to <dataDir>/secrets.env, or
	// operator-supplied) makes a restart a no-op for live containers, with no
	// new on-disk secret and no change to the operator override precedence.
	//
	// Security note: an attacker with ENCRYPTION_KEY can already decrypt every
	// credential straight from the DB, so an HMAC-derived internal master
	// grants no additional reach; the derivation is one-way and the master
	// never leaves the server. When there is no encryption key (plaintext dev
	// mode) there is nothing stable to anchor to, so we fall back to a per-boot
	// random — that mode has no persisted secrets and ephemeral containers.
	if cfg.Auth.InternalToken == "" {
		if seed := os.Getenv("ENCRYPTION_KEY"); seed != "" {
			cfg.Auth.InternalToken = deriveInternalTokenMaster(seed)
		} else {
			token, err := generateRandomToken(32)
			if err != nil {
				return nil, fmt.Errorf("generate internal token: %w", err)
			}
			cfg.Auth.InternalToken = token
		}
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config validation: %w", err)
	}

	return cfg, nil
}

var (
	validContainerProviders = map[string]bool{"docker": true, "apple": true, "auto": true}
	// localfs is the only storage provider that exists. `s3` used to be
	// accepted here while internal/provider/ contained no s3 implementation
	// and cmd_start.go's switch had no case for it, so setting it started a
	// server with deps.Storage == nil behind one WARN line (#1768 item 7).
	// Nothing dereferenced it yet; attachments would be the first thing that
	// does. Accepting a value the binary cannot honour is worse than refusing
	// it, because the operator who set it believes their files are on S3.
	// Re-add the entry in the same commit that wires the provider, not before.
	validStorageProviders  = map[string]bool{"localfs": true}
	validStateProviders    = map[string]bool{"bbolt": true}
	validContainerRuntimes = map[string]bool{
		"runc": true, "runsc": true, "kata-runtime": true, "sysbox-runc": true,
	}
)

// Validate checks that all configuration values are within acceptable ranges
// and required fields are set. Returns an error describing the first invalid value.
func (c *Config) Validate() error {
	build := c.Container.Build
	if build.MaxConcurrent < 0 || build.MaxConcurrent > 128 {
		return fmt.Errorf("container.build.max_concurrent must be between 0 and 128")
	}
	if build.ScratchMemoryMB != 0 && (build.ScratchMemoryMB < 6 || build.ScratchMemoryMB > 262144) {
		return fmt.Errorf("container.build.scratch_memory_mb must be zero or between 6 and 262144")
	}
	if math.IsNaN(build.ScratchCPUs) || math.IsInf(build.ScratchCPUs, 0) ||
		(build.ScratchCPUs != 0 && (build.ScratchCPUs < 0.01 || build.ScratchCPUs > 512)) {
		return fmt.Errorf("container.build.scratch_cpus must be zero or between 0.01 and 512")
	}

	if _, _, err := c.CraftNative.ResolveEditorBundles(c.GridCraft, (c.GridCraft.Enabled && c.GridCraft.EditorEnabled) || c.Mooring.Enabled); err != nil {
		return err
	}
	if err := c.Credentials.githubBrokerErr; err != nil {
		return err
	}
	if err := c.Mooring.validate(); err != nil {
		return err
	}
	if err := c.GridCraft.validate(); err != nil {
		return err
	}
	if err := validateGridCraftEditor(c, os.Getenv("CREWSHIP_ALLOWED_ORIGINS")); err != nil {
		return err
	}
	if err := httpsafe.ValidateGitImportPolicy(c.Skills); err != nil {
		return err
	}
	if _, err := c.Auth.PublicPagePasswords.Resolve(); err != nil {
		return err
	}
	if err := c.Documents.validate(); err != nil {
		return err
	}
	if _, err := c.Diff.Resolve(); err != nil {
		return err
	}
	if value := c.Storage.RunOutputPath; value != "" && (!filepath.IsAbs(value) || filepath.Clean(value) != value || strings.ContainsRune(value, 0)) {
		return fmt.Errorf("storage.run_output_path must be a clean absolute host-private path")
	}
	if value := c.Storage.RunOutputMaxBytes; value != 0 && (value < 64*1024*1024+64*1024 || value > 1024*1024*1024*1024) {
		return fmt.Errorf("storage.run_output_max_bytes must be zero (default) or between 64 MiB plus 64 KiB and 1 TiB")
	}
	if value := c.Storage.RunOutputMaxRuns; value < 0 || value > 1000000 {
		return fmt.Errorf("storage.run_output_max_runs must be zero (default) or between 1 and 1000000")
	}
	if err := validatePageRuntime(c.Storage.PageRuntimeOrigin, c.PageStudioOrigin(), c.Storage.PageRuntimeDevelopmentSameOrigin); err != nil {
		return err
	}
	if err := validatePageBuildImage(c.Storage.PageBuildImage, c.Storage.PageProjectsPath); err != nil {
		return err
	}
	if err := validatePageProjectPath(c.Storage.PageProjectsPath, c.Storage.BasePath); err != nil {
		return err
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("server.port must be between 1 and 65535, got %d", c.Server.Port)
	}
	if c.IPC.SocketPath == "" {
		return fmt.Errorf("ipc.socket_path is required")
	}
	if (c.Container.QuotaHelperSocket == "") != (c.Container.QuotaHelperNamespace == "") {
		return fmt.Errorf("quota helper socket and namespace must be configured together")
	}
	if c.Container.QuotaHelperNamespace != "" {
		if strings.HasPrefix(c.Container.QuotaHelperNamespace, "-") || strings.HasPrefix(c.Container.QuotaHelperNamespace, "_") {
			return fmt.Errorf("quota helper namespace must start with an alphanumeric character")
		}
		for _, r := range c.Container.QuotaHelperNamespace {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
				return fmt.Errorf("quota helper namespace must be an immutable instance identifier")
			}
		}
		if len(c.Container.QuotaHelperNamespace) > 128 {
			return fmt.Errorf("quota helper namespace too long")
		}
	}
	if v := c.Container.QuotaHelperSocket; v != "" && (!filepath.IsAbs(v) || filepath.Clean(v) != v || strings.ContainsAny(v, " \t\n")) {
		return fmt.Errorf("container.quota_helper_socket must be a clean absolute socket path")
	}
	if !validContainerProviders[c.Container.Provider] {
		return fmt.Errorf("container.provider must be 'docker', 'apple', or 'auto', got %q", c.Container.Provider)
	}
	if !validStorageProviders[c.Storage.Provider] {
		return fmt.Errorf("storage.provider must be 'localfs', got %q", c.Storage.Provider)
	}
	if !validStateProviders[c.State.Provider] {
		return fmt.Errorf("state.provider must be 'bbolt', got %q", c.State.Provider)
	}
	if v := c.Container.DefaultRuntime; v != "" && !validContainerRuntimes[v] {
		return fmt.Errorf("container.default_runtime must be one of runc, runsc, kata-runtime, sysbox-runc; got %q", v)
	}
	if c.Auth.NextjsURL == "" {
		return fmt.Errorf("auth.nextjs_url is required (set CREWSHIP_NEXTJS_URL)")
	}
	if c.Orchestrator.MaxConcurrentRuns <= 0 {
		return fmt.Errorf("orchestrator.max_concurrent_runs must be > 0, got %d", c.Orchestrator.MaxConcurrentRuns)
	}
	// PR-Z Z.2: silent phi3:mini fallback removed. An enabled Keeper must
	// have an explicit model configured; loud config error beats silent
	// degradation that masked mis-configurations in earlier builds.
	// Normalize (not just check) so whitespace-only YAML values
	// ("model: ' '") fail validation AND padded values
	// ("model: ' claude-haiku-4-5 '") don't reach the provider with
	// leading/trailing spaces and silently fail model resolution.
	if c.Keeper.Enabled {
		c.Keeper.Model = strings.TrimSpace(c.Keeper.Model)
		if c.Keeper.Model == "" {
			return fmt.Errorf("keeper.enabled=true but keeper.model is empty; set cfg.keeper.model or KEEPER_MODEL env (F3 in PR-B will introduce cfg.auxiliary.keeper.model)")
		}
	}
	return nil
}

func loadFromFile(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse path origins %s: %w", path, err)
	}
	var values map[string]any
	if err := document.Decode(&values); err != nil {
		return fmt.Errorf("decode path origins %s: %w", path, err)
	}
	cfg.pathSources = make(map[string]string)
	for key := range pathEnvironment {
		parts := strings.Split(key, ".")
		if section, ok := values[parts[0]].(map[string]any); ok {
			// Null follows yaml's default-preserving behavior; an explicit
			// empty string remains explicit (e.g. disabling memory).
			if value, exists := section[parts[1]]; exists && value != nil {
				cfg.pathSources[key] = "yaml"
			}
		}
	}
	return nil
}

func applyEnvOverrides(cfg *Config) {
	applyCraftNativeEnv(&cfg.CraftNative)
	if value, ok := os.LookupEnv("CREWSHIP_CRAFT_NATIVE_ENABLED"); ok {
		cfg.CraftNative.Enabled = value == "true" || value == "1"
		cfg.CraftNative.EnabledFromEnv = true
	}
	if value, ok := os.LookupEnv("CREWSHIP_MOORING_ENABLED"); ok {
		cfg.Mooring.Enabled = value == "true" || value == "1"
	}
	if value, ok := os.LookupEnv("CREWSHIP_MOORING_COMMANDS_ENABLED"); ok {
		cfg.Mooring.CommandsEnabled = value == "true" || value == "1"
	}
	if raw, ok := os.LookupEnv("CREWSHIP_SKILLS_PRIVATE_HOSTS"); ok {
		cfg.Skills.PrivateHosts = nil
		if raw != "" {
			for _, entry := range strings.Split(raw, ",") {
				cfg.Skills.PrivateHosts = append(cfg.Skills.PrivateHosts, strings.TrimSpace(entry))
			}
		}
	}
	for name, target := range map[string]*int{
		"CREWSHIP_MOORING_DELIVERY_LEASE_MS":             &cfg.Mooring.DeliveryLeaseMilliseconds,
		"CREWSHIP_DIFF_MAX_INPUT_BYTES":                  &cfg.Diff.MaxInputBytes,
		"CREWSHIP_DIFF_MAX_LINES":                        &cfg.Diff.MaxLines,
		"CREWSHIP_DIFF_MAX_CONCURRENT":                   &cfg.Diff.MaxConcurrent,
		"CREWSHIP_DOCUMENTS_MAX_DOCUMENTS_PER_WORKSPACE": &cfg.Documents.MaxDocumentsPerWorkspace,
		"CREWSHIP_DOCUMENTS_MAX_OPERATIONS_PER_WINDOW":   &cfg.Documents.MaxOperationsPerWindow,
		"CREWSHIP_DOCUMENTS_OPERATION_WINDOW_SECONDS":    &cfg.Documents.OperationWindowSeconds,
	} {
		if value, ok := os.LookupEnv(name); ok {
			n, err := strconv.Atoi(value)
			if err != nil {
				n = -1
			}
			*target = n
		}
	}

	if v, ok := os.LookupEnv("CREWSHIP_DOCUMENTS_ENABLED"); ok {
		cfg.Documents.Enabled = v == "true" || v == "1"
	}
	if v, ok := os.LookupEnv("CREWSHIP_GRIDCRAFT_ENABLED"); ok {
		cfg.GridCraft.Enabled = v == "true" || v == "1"
	}
	if v, ok := os.LookupEnv("CREWSHIP_GRIDCRAFT_SERVICE_SOCKET"); ok {
		cfg.GridCraft.ServiceSocket = v
	}
	if v, ok := os.LookupEnv("CREWSHIP_GRIDCRAFT_SERVICE_TOKEN_FILE"); ok {
		cfg.GridCraft.ServiceTokenFile = v
	}
	applyGridCraftEditorEnv(&cfg.GridCraft)
	if v, ok := os.LookupEnv("CREWSHIP_SLIDES_ENABLED"); ok {
		cfg.Slides.Enabled = v == "true" || v == "1"
	}
	if v, ok := os.LookupEnv("CREWSHIP_DOCUMENTS_AUTHORITY_SOCKET"); ok {
		cfg.Documents.AuthoritySocket = v
	}
	if v, ok := os.LookupEnv("CREWSHIP_DOCUMENTS_SERVICE_SOCKET"); ok {
		cfg.Documents.ServiceSocket = v
	}
	if v, ok := os.LookupEnv("CREWSHIP_DOCUMENTS_SERVICE_TOKEN_FILE"); ok {
		cfg.Documents.ServiceTokenFile = v
	}

	if v := os.Getenv("CREWSHIP_HOST"); v != "" {
		cfg.Server.Host = v
	}
	if v := os.Getenv("CREWSHIP_PORT"); v != "" {
		if port, err := strconv.Atoi(v); err == nil {
			cfg.Server.Port = port
		} else {
			slog.Warn("ignoring invalid CREWSHIP_PORT", "value", v, "error", err)
		}
	}
	if v := strings.TrimSpace(os.Getenv("CREWSHIP_MAX_CONCURRENT_RUNS")); v != "" {
		// TrimSpace mirrors orchestrator.resolveRunSemCap so the two readers of
		// this env var can never disagree on whitespace: a padded value like
		// " 16 " is honored here just as it is there (previously it was dropped
		// with a misleading "ignoring invalid" warning while the orchestrator
		// silently applied it). A padded non-positive value now reaches Validate
		// and fails loud, matching the unpadded case.
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Orchestrator.MaxConcurrentRuns = n
		} else {
			slog.Warn("ignoring invalid CREWSHIP_MAX_CONCURRENT_RUNS", "value", v, "error", err)
		}
	}
	if v := os.Getenv("CREWSHIP_SOCKET_PATH"); v != "" {
		cfg.IPC.SocketPath = v
	}
	if v := os.Getenv("CREWSHIP_QUOTA_HELPER_NAMESPACE"); v != "" {
		cfg.Container.QuotaHelperNamespace = v
	}
	if v := os.Getenv("CREWSHIP_QUOTA_HELPER_SOCKET"); v != "" {
		cfg.Container.QuotaHelperSocket = v
	}
	if v := os.Getenv("CREWSHIP_CONTAINER_PROVIDER"); v != "" {
		cfg.Container.Provider = v
	}
	if v, err := strconv.Atoi(os.Getenv("CREWSHIP_BUILD_MAX_CONCURRENT")); err == nil {
		cfg.Container.Build.MaxConcurrent = v
	}
	if v, err := strconv.Atoi(os.Getenv("CREWSHIP_BUILD_SCRATCH_MEMORY_MB")); err == nil {
		cfg.Container.Build.ScratchMemoryMB = v
	}
	if v, err := strconv.ParseFloat(os.Getenv("CREWSHIP_BUILD_SCRATCH_CPUS"), 64); err == nil {
		cfg.Container.Build.ScratchCPUs = v
	}
	if v, err := strconv.ParseBool(os.Getenv("CREWSHIP_PREPARE_CREWS_AHEAD")); err == nil {
		cfg.Container.PrepareCrewsAhead = v
	}
	if v := os.Getenv("CREWSHIP_CONTAINER_NETWORK"); v != "" {
		cfg.Container.Network = v
	}
	if v := os.Getenv("CREWSHIP_CONTAINER_PREFIX"); v != "" {
		cfg.Container.ContainerPrefix = v
	}
	if v, ok := os.LookupEnv("CREWSHIP_EGRESS_FENCE_CREWS"); ok {
		cfg.Container.EgressFenceCrews = nil
		for _, c := range strings.Split(v, ",") {
			if c = strings.TrimSpace(c); c != "" {
				cfg.Container.EgressFenceCrews = append(cfg.Container.EgressFenceCrews, c)
			}
		}
	}
	if v, ok := envBool("CREWSHIP_CREW_NETWORK_ALL"); ok {
		cfg.Container.CrewNetworkAll = &v
	}
	if v, ok := envBool("CREWSHIP_ALLOW_PRIVILEGED_CREWS"); ok {
		cfg.Container.AllowPrivilegedCrews = v
	}
	if v, ok := os.LookupEnv("CREWSHIP_CREW_NETWORK_CREWS"); ok {
		cfg.Container.CrewNetworkCrews = nil
		for _, c := range strings.Split(v, ",") {
			if c = strings.TrimSpace(c); c != "" {
				cfg.Container.CrewNetworkCrews = append(cfg.Container.CrewNetworkCrews, c)
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("CREWSHIP_CREW_NETWORK_POOL")); v != "" {
		cfg.Container.CrewNetworkPool = v
	}
	if v := os.Getenv("CREWSHIP_IDLE_RUNTIME_RETENTION_DAYS"); v != "" {
		if days, err := strconv.Atoi(v); err == nil && days >= 0 {
			cfg.Container.IdleRuntimeRetentionDays = days
		}
	}
	if v, ok := os.LookupEnv("CREWSHIP_CACHE_EVICTION"); ok {
		cfg.Container.CacheEviction = v == "true" || v == "1"
	}
	if v := os.Getenv("CREWSHIP_STORAGE_PROVIDER"); v != "" {
		cfg.Storage.Provider = v
	}
	if v, ok := os.LookupEnv("CREWSHIP_PAGE_RUNTIME_DEVELOPMENT_SAME_ORIGIN"); ok {
		cfg.Storage.PageRuntimeDevelopmentSameOrigin = v == "true"
	}
	if v := os.Getenv("CREWSHIP_PAGE_STUDIO_ORIGIN"); v != "" {
		cfg.Storage.PageStudioOrigin = v
	}
	if v := os.Getenv("CREWSHIP_PAGE_RUNTIME_ORIGIN"); v != "" {
		cfg.Storage.PageRuntimeOrigin = v
	}
	if v := os.Getenv("CREWSHIP_PAGE_BUILD_IMAGE"); v != "" {
		cfg.Storage.PageBuildImage = v
	}
	if v := os.Getenv("CREWSHIP_PAGE_PROJECTS_PATH"); v != "" {
		cfg.Storage.PageProjectsPath = v
	}
	if v := os.Getenv("CREWSHIP_STORAGE_BASE_PATH"); v != "" {
		cfg.Storage.BasePath = v
	}
	// The escape hatch its two siblings already had. cmd_start wires
	// MemoryRoot from the data directory only when DATABASE_URL is unset, so
	// every deployment that brings its own database — containers, systemd —
	// skips it. BasePath and LogPath survive that on their own env vars;
	// MemoryRoot had none, and empty silently disables the workspace memory
	// tier and memory versioning.
	if v := os.Getenv("CREWSHIP_STORAGE_MEMORY_ROOT"); v != "" {
		cfg.Storage.MemoryRoot = v
	}
	if v := os.Getenv("CREWSHIP_RUN_OUTPUT_PATH"); v != "" {
		cfg.Storage.RunOutputPath = v
	}
	if v := os.Getenv("CREWSHIP_LOG_PATH"); v != "" {
		cfg.Storage.LogPath = v
	}
	if v := os.Getenv("CREWSHIP_STATE_PROVIDER"); v != "" {
		cfg.State.Provider = v
	}
	if v := os.Getenv("CREWSHIP_BOLT_PATH"); v != "" {
		cfg.State.BoltPath = v
	}
	if v := os.Getenv("CREWSHIP_LOG_LEVEL"); v != "" {
		cfg.Logging.Level = v
	}
	if v := os.Getenv("CREWSHIP_LOG_FORMAT"); v != "" {
		cfg.Logging.Format = v
	}
	if v := os.Getenv("NEXTAUTH_SECRET"); v != "" {
		cfg.Auth.JWTSecret = v
	}
	if v := os.Getenv("CREWSHIP_RUNTIME_IMAGE"); v != "" {
		cfg.Container.RuntimeImage = v
	}
	if val, ok := envBool("CREWSHIP_SIDECAR_ENABLED"); ok {
		cfg.Container.SidecarEnabled = val
	}
	// NOTE: the binary-present → auto-enable derivation deliberately does
	// NOT live here. SidecarBinaryPath is only populated by the env override
	// just below AND by autodetectSidecarPaths, both of which run after this
	// point — so deriving it here (as the original #541 fix did) read an
	// empty path and silently left the sidecar OFF. See deriveSidecarEnabled,
	// invoked from Load() after path resolution.
	if v := os.Getenv("CREWSHIP_SIDECAR_PATH"); v != "" {
		cfg.Container.SidecarBinaryPath = v
	}
	if v := os.Getenv("CREWSHIP_ENTRYPOINT_PATH"); v != "" {
		cfg.Container.EntrypointPath = v
	}
	if v := os.Getenv("CREWSHIP_AGENT_CLI_PATH"); v != "" {
		cfg.Container.AgentCLIBinaryPath = v
	}
	if v := os.Getenv("CREWSHIP_NEXTJS_URL"); v != "" {
		cfg.Auth.NextjsURL = v
	}
	if v := os.Getenv("CREWSHIP_INTERNAL_TOKEN"); v != "" {
		cfg.Auth.InternalToken = v
	}
	if val, ok := envBool("CREWSHIP_ALLOW_SIGNUP"); ok {
		cfg.Auth.AllowSignup = val
	}
	for _, setting := range []struct {
		name string
		dst  *int
	}{
		{"CREWSHIP_PUBLIC_PAGE_PASSWORD_MAX_CONCURRENT", &cfg.Auth.PublicPagePasswords.MaxConcurrent},
		{"CREWSHIP_PUBLIC_PAGE_PASSWORD_MAX_CONCURRENT_PER_TARGET", &cfg.Auth.PublicPagePasswords.MaxConcurrentPerTarget},
	} {
		if raw := os.Getenv(setting.name); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil {
				slog.Warn("ignoring invalid public page password limit", "name", setting.name)
			} else {
				*setting.dst = value
			}
		}
	}
	if v := os.Getenv("CREWSHIP_BOOTSTRAP_WINDOW"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.Auth.BootstrapWindow = d
		} else {
			slog.Warn("ignoring invalid CREWSHIP_BOOTSTRAP_WINDOW, expected a positive Go duration such as 5m")
		}
	}
	if v := os.Getenv("GOOGLE_CLIENT_ID"); v != "" {
		cfg.Auth.GoogleClientID = v
	}
	if v := os.Getenv("GOOGLE_CLIENT_SECRET"); v != "" {
		cfg.Auth.GoogleSecret = v
	}
	if val, ok := envBool("CREWSHIP_CRED_DELIVERY_V2"); ok {
		cfg.Credentials.DeliveryV2 = val
	}
	if val, ok := envBool("CREWSHIP_MCP_GATEWAY_V1"); ok {
		cfg.Credentials.MCPGatewayV1 = val
	}
	cfg.Credentials.applyGitHubBrokerEnv()
	if val, ok := envBool("KEEPER_ENABLED"); ok {
		cfg.Keeper.Enabled = val
	}
	if v := os.Getenv("KEEPER_OLLAMA_URL"); v != "" {
		cfg.Keeper.OllamaURL = v
		// Auto-enable when URL is set, unless explicitly disabled. Use the
		// same envBool gate as the assignment above so an invalid value like
		// "KEEPER_ENABLED=maybe" doesn't silently suppress auto-enable —
		// `os.Getenv("KEEPER_ENABLED") == ""` would treat any non-empty
		// string as "explicitly set" even when envBool ignored it.
		if _, ok := envBool("KEEPER_ENABLED"); !ok {
			cfg.Keeper.Enabled = true
		}
	}
	if v := os.Getenv("KEEPER_MODEL"); v != "" {
		cfg.Keeper.Model = v
	}
	if v := os.Getenv("CREWSHIP_LICENSE_FILE"); v != "" {
		cfg.License.FilePath = v
	}
	if v := os.Getenv("CREWSHIP_LOCAL_MODEL_BASE_URL"); v != "" {
		cfg.LocalModels.BaseURL = v
	}
	if v := os.Getenv("COMPOSIO_API_KEY"); v != "" {
		cfg.Composio.APIKey = v
	}
	if val, ok := envBool("COMPOSIO_ENABLED"); ok {
		cfg.Composio.Enabled = val
	}
	if v := os.Getenv("COMPOSIO_BASE_URL"); v != "" {
		cfg.Composio.BaseURL = v
	}
	// Default-connector behaviour flag. Deliberately does NOT auto-enable the
	// provider (a key is still required for it to do anything) — it only
	// changes how an already-configured Composio is projected onto agents.
	if val, ok := envBool("COMPOSIO_DEFAULT_CONNECTOR"); ok {
		cfg.Composio.DefaultConnector = val
	}
}

// deriveSidecarEnabled turns the sidecar on when a binary path is known —
// whether set explicitly (CREWSHIP_SIDECAR_PATH / YAML) or autodetected — and
// the operator did not pin the flag via CREWSHIP_SIDECAR_ENABLED. It MUST be
// called after autodetectSidecarPaths and the CREWSHIP_SIDECAR_PATH override,
// because those are what populate SidecarBinaryPath in the default deployment.
// An explicit CREWSHIP_SIDECAR_ENABLED (already applied in applyEnvOverrides)
// always wins, so an operator can still force the sidecar off on a host that
// happens to have the binary present.
func deriveSidecarEnabled(cfg *Config) {
	if _, explicit := envBool("CREWSHIP_SIDECAR_ENABLED"); explicit {
		return
	}
	if cfg.Container.SidecarBinaryPath != "" {
		cfg.Container.SidecarEnabled = true
	}
}

// autodetectSidecarPaths fills in SidecarBinaryPath and EntrypointPath when
// they were not set explicitly (via YAML or env var). After the legacy
// agent-runtime image was retired, both paths are mandatory: any user-provided
// base image (debian, ubuntu, mcr devcontainers/base, ...) has no sidecar of
// its own, so we bind-mount ours from the host. If detection fails, we return
// an actionable error (see sidecarReinstallHint) rather than a container
// crashloop.
//
// Escape hatch: set CREWSHIP_SKIP_SIDECAR=1 for unit tests / envs that never
// launch containers (e.g. the API handler test suite).
func autodetectSidecarPaths(cfg *Config) error {
	// Resolve the directory containing the crewship binary. EvalSymlinks first
	// so a Homebrew-symlinked crewship in $(brew --prefix)/bin resolves to its
	// real Cellar directory — that is where the libexec companions actually
	// live (issue #920); the top-level prefix has no libexec symlink to follow.
	var binDir string
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		if abs, err := filepath.Abs(exe); err == nil {
			binDir = filepath.Dir(abs)
		}
	}
	cwd, _ := os.Getwd()
	return resolveSidecarPaths(cfg, binDir, cwd)
}

// resolveSidecarPaths is the testable core of autodetectSidecarPaths: given the
// resolved binary directory and working directory, it probes the known layouts
// and fills SidecarBinaryPath / EntrypointPath. Split out so tests can drive a
// simulated install tree instead of the test binary's own location.
func resolveSidecarPaths(cfg *Config, binDir, cwd string) error {
	var sidecarTried, entrypointTried []string

	if cfg.Container.SidecarBinaryPath == "" {
		for _, c := range sidecarBinaryCandidates(binDir) {
			c = filepath.Clean(c)
			sidecarTried = append(sidecarTried, c)
			if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
				cfg.Container.SidecarBinaryPath = c
				slog.Debug("autodetected sidecar binary", "path", c)
				break
			}
		}
	}

	if cfg.Container.EntrypointPath == "" {
		for _, c := range entrypointCandidates(binDir, cwd) {
			c = filepath.Clean(c)
			entrypointTried = append(entrypointTried, c)
			if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
				cfg.Container.EntrypointPath = c
				slog.Debug("autodetected entrypoint.sh", "path", c)
				break
			}
		}
	}

	if cfg.Container.AgentCLIBinaryPath == "" {
		for _, candidate := range agentCLIBinaryCandidates(binDir) {
			candidate = filepath.Clean(candidate)
			if fi, err := os.Stat(candidate); err == nil && fi.Mode().IsRegular() {
				cfg.Container.AgentCLIBinaryPath = candidate
				slog.Debug("autodetected agent Crewship CLI", "path", candidate)
				break
			}
		}
	}

	if os.Getenv("CREWSHIP_SKIP_SIDECAR") == "1" {
		return nil
	}

	if cfg.Container.SidecarBinaryPath == "" {
		return fmt.Errorf(
			"crewship-sidecar not found (tried %v); %s",
			sidecarTried, sidecarReinstallHint("CREWSHIP_SIDECAR_PATH"),
		)
	}
	if cfg.Container.EntrypointPath == "" {
		return fmt.Errorf(
			"entrypoint.sh not found (tried %v); %s",
			entrypointTried, sidecarReinstallHint("CREWSHIP_ENTRYPOINT_PATH"),
		)
	}
	return nil
}

// sidecarBinaryCandidates lists where crewship-sidecar may live, in priority
// order across the supported install layouts:
//   - next to the crewship binary — the release tar.gz / install.sh layout,
//     where the archive bundles it at the root (#914);
//   - <binDir>/../libexec — the Homebrew layout, where the formula installs it
//     into the Cellar's libexec to keep it out of the user's global bin (#920);
//   - <binDir>/../libexec/crewship — the deb/rpm FHS layout, where the package
//     puts runtime companions in a package-private libexec subdir (#858 ph4);
//   - /usr/local/bin — a legacy manual-copy fallback.
func sidecarBinaryCandidates(binDir string) []string {
	var c []string
	if binDir != "" {
		c = append(c, filepath.Join(binDir, "crewship-sidecar"))
		c = append(c, filepath.Join(binDir, "..", "libexec", "crewship-sidecar"))
		c = append(c, filepath.Join(binDir, "..", "libexec", "crewship", "crewship-sidecar"))
	}
	c = append(c, "/usr/local/bin/crewship-sidecar")
	return c
}

// agentCLIBinaryCandidates follows the same archive, Homebrew and FHS layouts
// as the sidecar. The separately named companion is always built for Linux.
func agentCLIBinaryCandidates(binDir string) []string {
	var candidates []string
	if binDir != "" {
		for _, dir := range []string{binDir, filepath.Join(binDir, "..", "libexec"), filepath.Join(binDir, "..", "libexec", "crewship")} {
			candidates = append(candidates, filepath.Join(dir, "crewship-agent-cli"))
		}
	}
	return append(candidates, "/usr/local/bin/crewship-agent-cli")
}

// entrypointCandidates lists where entrypoint.sh may live, in priority order:
// the tar.gz sibling, Homebrew libexec, and deb/rpm FHS libexec/crewship
// layouts (as for the sidecar binary), then a source checkout's
// scripts/entrypoint.sh (and cwd sibling), then the legacy /usr/local/share
// location.
func entrypointCandidates(binDir, cwd string) []string {
	var c []string
	if binDir != "" {
		c = append(c, filepath.Join(binDir, "entrypoint.sh"))
		c = append(c, filepath.Join(binDir, "..", "libexec", "entrypoint.sh"))
		c = append(c, filepath.Join(binDir, "..", "libexec", "crewship", "entrypoint.sh"))
	}
	if cwd != "" {
		c = append(c, filepath.Join(cwd, "scripts", "entrypoint.sh"))
		c = append(c, filepath.Join(cwd, "entrypoint.sh"))
	}
	c = append(c, "/usr/local/share/crewship/entrypoint.sh")
	return c
}

// sidecarReinstallHint is the actionable remediation for a missing sidecar
// companion. Since #914 the release archive bundles crewship-sidecar +
// entrypoint.sh next to the binary, so the fix for a *released* install is a
// reinstall — not `make build:sidecar`, a Makefile target only a source
// checkout has. pathEnv is the per-file override env var to mention.
func sidecarReinstallHint(pathEnv string) string {
	return "the release archive bundles it next to crewship — reinstall to restore it:\n" +
		"  • Homebrew:  brew reinstall crewship\n" +
		"  • installer: curl -fsSL https://raw.githubusercontent.com/crewship-ai/crewship/main/scripts/install.sh | bash\n" +
		"  • tarball:   re-extract the release .tar.gz (it ships crewship-sidecar + entrypoint.sh)\n" +
		"Or point " + pathEnv + " at an existing copy. " +
		"Set CREWSHIP_SKIP_SIDECAR=1 to run without a sidecar; " +
		"from a source checkout, 'make build:sidecar' builds it."
}

func generateRandomToken(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// internalTokenDerivationLabel domain-separates the internal-token master
// from any other subkey derived off ENCRYPTION_KEY. The trailing NUL keeps
// the label a fixed-length prefix so it can never collide with a
// future-appended context.
const internalTokenDerivationLabel = "crewship internal-token master derivation v1\x00"

// deriveInternalTokenMaster produces a STABLE internal-token master from the
// persisted ENCRYPTION_KEY (#1385). HMAC-SHA256 gives a one-way 256-bit
// subkey — the same seed always yields the same master across restarts, so
// crew-bound tokens held by surviving containers keep validating, while the
// seed itself is never recoverable from the master. Callers use this only
// when no explicit internal_token / CREWSHIP_INTERNAL_TOKEN is configured.
func deriveInternalTokenMaster(seed string) string {
	m := hmac.New(sha256.New, []byte(seed))
	m.Write([]byte(internalTokenDerivationLabel))
	return hex.EncodeToString(m.Sum(nil))
}

// SeparateCrewNetworks reports whether every crew must get its own network.
func (c ContainerConfig) SeparateCrewNetworks() bool {
	return c.CrewNetworkAll != nil && *c.CrewNetworkAll
}
