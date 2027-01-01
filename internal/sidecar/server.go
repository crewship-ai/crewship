package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/egressallow"
	"github.com/crewship-ai/crewship/internal/managedipc"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/scrubber"
)

// DefaultAddr is the default listen address for the sidecar HTTP server inside the container.
const DefaultAddr = "127.0.0.1:9119"

// MemoryConfig configures the sidecar memory engine.
type MemoryConfig struct {
	TrustedStorageRoot string `json:"trusted_storage_root"`
	SkipAgentIndex     bool   `json:"skip_agent_index,omitempty"`
	Enabled            bool   `json:"enabled"`
	BasePath           string `json:"base_path"`
	AgentSlug          string `json:"agent_slug"`
	AgentRole          string `json:"agent_role"`       // "lead" or "agent"
	CrewMemoryPath     string `json:"crew_memory_path"` // path to crew shared memory (e.g. /crew/shared/.memory)
}

// IPCConfig holds the crewshipd internal API address for assignment forwarding.
// Lead agents use this to POST assignment requests through the sidecar to crewshipd.
// ContainerID is the Docker container where this agent is running; forwarded to
// crewshipd so /keeper/execute can exec commands in the correct container.
type IPCConfig struct {
	InstallationRoot []byte `json:"installation_root,omitempty"`
	// EgressRelay routes outbound dials through the server's relay on the
	// managed IPC endpoint (see relayDial). Set by crewshipd on the stdin
	// boot channel; honoured only once managed IPC trust is configured.
	EgressRelay      bool `json:"egress_relay,omitempty"`
	transport        *http.Transport
	trustID          string
	endpoint         managedipc.Endpoint
	GridCraftEnabled bool `json:"gridcraft_enabled,omitempty"`
	// CraftSheetEnabled offers the chat run's native Sheet tools (craft_sheet_*).
	CraftSheetEnabled bool `json:"craft_sheet_enabled,omitempty"`
	// GridCraftMCPEnabled selects the hosted Sheet MCP for the run.
	GridCraftMCPEnabled bool `json:"gridcraft_mcp_enabled,omitempty"`
	// CrewOnly exposes only read-only fleet telemetry to agent-less scripts.
	CrewOnly    bool   `json:"crew_only,omitempty"`
	BaseURL     string `json:"base_url"`
	Token       string `json:"token"`
	AgentID     string `json:"agent_id"`
	AgentSlug   string `json:"agent_slug"`
	CrewID      string `json:"crew_id"`
	WorkspaceID string `json:"workspace_id"`
	ChatID      string `json:"chat_id"`
	ContainerID string `json:"container_id"`
	// AgentToken is the per-agent derived bearer token for the BOOT agent
	// (the one this sidecar's IPC config was minted for). #812: the sidecar
	// matches an inbound Authorization: Bearer token against this and each
	// crew member's AuthToken to resolve the ACTING agent's true identity,
	// so a shared-container sibling can't impersonate the boot agent.
	AgentToken string `json:"agent_token,omitempty"`

	// RunID / RunChatID are the run that STARTED this sidecar. Seeded into the
	// run registry at construction so the boot run has per-run context from
	// the outset — every other run's context arrives with its first
	// authenticated call. E0.
	RunID     string `json:"run_id,omitempty"`
	RunChatID string `json:"run_chat_id,omitempty"`

	// AgentRunKey is the crew-scoped key this sidecar VALIDATES per-run agent
	// tokens with (internaltoken.DeriveAgentRunKey / ValidateAgentRunToken).
	// E0.
	//
	// It is what makes per-run identity possible at all here. Everything above
	// is frozen at boot — AgentToken and the crew roster are minted once by the
	// run that started the sidecar and never refreshed, because
	// sidecarNeedsRestart considers only the credential set, the network mode
	// and the egress domains. So a token for a run that began AFTER this
	// sidecar booted can never appear in the roster, and a lookup-based scheme
	// has exactly two ways to admit it: restart the sidecar, which ends every
	// other run sharing the container, or accept it unverified. With this key
	// it needs neither — it verifies the MAC.
	//
	// Deliberately NOT the master internal token: the sidecar has never held
	// that (its own IPC bearer is crew-derived for the same reason), and this
	// key grants exactly one capability, over one crew.
	AgentRunKey string `json:"agent_run_key,omitempty"`
}

// CrewMember describes a crew member accessible for lead assignment routing.
type CrewMember struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	RoleTitle string `json:"role_title"`
	ChatID    string `json:"chat_id,omitempty"`
	// AuthToken is this member's per-agent derived bearer token (#812). The
	// sidecar constant-time-matches an inbound bearer token against every
	// member's AuthToken to attribute a call to the ACTING agent rather than
	// a caller-supplied `from`/slug that any sibling could spoof.
	AuthToken string `json:"auth_token,omitempty"`
}

// NetworkPolicyConfig configures per-crew network access mode.
type NetworkPolicyConfig struct {
	Mode           string   `json:"mode"`            // "free" or "restricted"
	AllowedDomains []string `json:"allowed_domains"` // extra allowed domains for restricted mode
	// AllowPrivateEndpoints (#961) lets the proxy's dial-time SSRF guard reach
	// RFC1918/loopback (a crew-opted-in private/LAN model endpoint). Link-local
	// and cloud-metadata addresses stay blocked regardless of this flag.
	AllowPrivateEndpoints bool `json:"allow_private_endpoints,omitempty"`
}

// MCPServerInput describes an MCP server to connect to via the gateway.
type MCPServerInput struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	DisplayName string            `json:"display_name"`
	Scope       string            `json:"scope,omitempty"` // "workspace" or "crew"
	Transport   string            `json:"transport"`       // "streamable-http", "sse", or "stdio"
	Endpoint    string            `json:"endpoint,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Credential  *MCPCredInput     `json:"credential,omitempty"`
	// DisabledTools are the tools switched off in mcp_tool_bindings for this
	// server. The gateway refuses to call them and leaves them out of
	// /mcp/tools (#2178).
	DisabledTools []string `json:"disabled_tools,omitempty"`
}

// MCPCredInput carries decrypted credential for MCP server authentication.
type MCPCredInput struct {
	Token  string `json:"token"`
	Type   string `json:"type"`             // "bearer", "api_key", "basic"
	Header string `json:"header,omitempty"` // custom header name (for api_key type)
}

// ServerConfig configures the sidecar server.
type ServerConfig struct {
	Addr           string   // listen address (default: 127.0.0.1:9119)
	AllowedDomains []string // extra allowed domains beyond defaults
	Credentials    []Credential
	Memory         *MemoryConfig
	IPC            *IPCConfig
	RouteAuth      *RouteAuth
	CrewMembers    []CrewMember
	NetworkPolicy  *NetworkPolicyConfig
	MCPServers     []MCPServerInput
	// MCPGatewayV1 turns on /mcp/gateway/v1/{server_id} (credentials 1.0)
	// and turns off the legacy /mcp/tools|call|status gateway.
	MCPGatewayV1      bool
	ConfigFingerprint string
	// GitHubBroker keeps GitHub tokens out of the agents; nil leaves it off.
	GitHubBroker *GitHubBrokerConfig
	Logger       *slog.Logger
	// ProxyTransport replaces only the upstream network transport for owned
	// acceptance fixtures. Production leaves nil and retains the guarded
	// default transport; this constructor seam is never accepted from JSON.
	ProxyTransport http.RoundTripper `json:"-"`
}

// RouteAuth validates self-contained per-agent LLM route tokens. The key is a
// purpose-limited crew/workspace derivation, never an internal-API token or the
// process-wide master secret.
type RouteAuth struct {
	Key string `json:"key"`
}

// Server is the crewship sidecar that runs inside agent containers.
// It provides an HTTP forward proxy with credential injection,
// optional memory search API, and assignment routing for lead agents.
type Server struct {
	// craftSheetPrewarm remembers the run tokens whose Sheet prewarm was sent.
	craftSheetPrewarm sync.Map
	// unconfirmedMemoryOps holds operation IDs this sidecar sent to the host
	// and answered as memory_mutation_unknown. A retry of one of them must
	// reach the host ledger: the local legacy path cannot see the first
	// attempt and would append a second copy.
	unconfirmedMemoryOps sync.Map
	peerPatterns         peerCredentialPatterns
	httpServer           *http.Server
	githubBroker         *GitHubBrokerConfig
	githubRuns           *githubRuns
	githubUpstream       http.RoundTripper // tests only
	// runCapabilities holds the host-minted capability of each run without a
	// human (#5339), attached to that run's artifact tool calls only.
	runCapabilities  runCapabilities
	credStore        *CredStore
	allowlist        *DomainAllowlist
	proxy            *Proxy
	memoryEngine     *memory.Engine
	crewMemoryEngine *memory.Engine // one shared index for the crew
	// peerMemoryEngines caches per-sibling FTS5 engines for the legacy
	// /memory/{search,status,reindex} routes (#1301): each sibling now gets
	// its OWN agent-tier engine instead of always resolving to memoryEngine
	// (the boot agent's). Keyed by slug, built lazily on first access, and
	// bounded by crew roster size — no eviction needed, every entry is
	// closed at shutdown alongside memoryEngine/crewMemoryEngine. Guarded by
	// peerMemoryEnginesMu since multiple siblings' requests can race the
	// same sidecar concurrently.
	peerMemoryEngines   map[string]*memory.Engine
	peerMemoryEnginesMu sync.Mutex
	// peerEngineInitGates serializes CONSTRUCTION per slug (slug -> *sync.Mutex).
	//
	// peerMemoryEnginesMu deliberately does not cover construction — holding it
	// across MkdirAll + a SQLite open + a full tier reindex would serialize every
	// agent's memory operation behind one slow cold start (see
	// peerMemoryEngineFor). But letting N goroutines construct the SAME slug
	// concurrently means N of them run memory.New against the SAME SQLite file,
	// each executing `CREATE VIRTUAL TABLE IF NOT EXISTS … USING fts5` on a fresh
	// DB. That DDL needs an exclusive lock, so the losers get SQLITE_BUSY and
	// return an error to their caller — a 500 on a legitimate concurrent first
	// access. busy_timeout does not save it: the FTS5 creation plus the WAL-mode
	// switch on a brand-new file is not a plain lock-wait.
	//
	// A per-slug gate fixes that without reintroducing the global stall: two
	// different peers still cold-start in parallel, two requests for the SAME peer
	// serialize, and only one of them ever runs the DDL.
	peerEngineInitGates sync.Map
	// agentMemoryBase / crewMemoryBase are the resolved base paths
	// the write handler joins relative paths under. Mirrors what's
	// in cfg.Memory.{BasePath,CrewMemoryPath}, stashed on the Server
	// so handleMemoryWrite can validate path-traversal without
	// reaching back into the construction config.
	memoryStorageRoot string
	agentMemoryBase   string
	crewMemoryBase    string
	// memoryAgentSlug is the slug the sidecar's memory config was
	// started for (cfg.Memory.AgentSlug). Crew members share one
	// sidecar, so /mcp/memory/{slug} requests from OTHER members
	// resolve their own .memory dir relative to agentMemoryBase's
	// parent — see memoryAgentContextFor.
	memoryAgentSlug string
	deferAgentIndex bool
	// scrubber is the shared credential-pattern detector applied to
	// memory writes in ModeBlock. nil disables scrubbing — primarily
	// used in tests; production paths always wire one.
	scrubber    *scrubber.Scrubber
	ipc         *IPCConfig
	routeAuth   *RouteAuth
	crewMembers []CrewMember
	// runs is per-RUN identity state (E0). The roster above is frozen at
	// boot; this is not, because runs start and end constantly and a frozen
	// roster of them is a contradiction. See run_registry.go.
	runs               *runRegistry
	mcpGateway         *MCPGateway
	mcpV1              *mcpGatewayV1
	mcpV1Enabled       bool
	logger             *slog.Logger
	grantRefreshFailed atomic.Bool
	// grantRefreshMu keeps an older answer from replacing a newer one.
	grantRefreshMu sync.Mutex
	grantsAsked    time.Time
	readyCh        chan struct{} // closed when the TCP listener is bound
	// memoryExec runs post-write side effects (FTS reindex + the
	// memory.updated journal emit) off the request hot path so a slow
	// reindex can't delay the 201 the agent is blocked on. Strict FIFO,
	// no-drop — see memory_executor.go. Always non-nil after NewServer.
	memoryExec *memoryExecutor
}

// minScrubbableTokenBytes is the shortest credential value we will register as
// a literal scrubber pattern. The guard is load-bearing, not defensive: an
// empty (or near-empty) token compiles to a regex that matches everywhere, so
// registering one would redact the entire memory-write surface. 16 bytes is
// comfortably below every real provider key and comfortably above anything a
// misconfiguration would produce.
const minScrubbableTokenBytes = 16

// registerCredentialLiterals teaches the memory-write scrubber the exact
// credential values this sidecar is holding.
//
// The built-in patterns are shape-based (sk-ant-…, AIzaSy…, sk-or-…), which
// works only for providers whose keys have a recognisable shape. A
// bring-your-own endpoint's token has no shape at all — a self-hosted LiteLLM
// or vLLM proxy issues whatever string its operator configured — so the only
// reliable way to keep it out of a memory write is to know the literal. We do
// know it: it is in the CredStore. QuoteMeta because a token is data, not a
// pattern.
//
// Called once from NewServer, before the HTTP server accepts, so the pattern
// list is still effectively immutable for the life of the process.
func registerCredentialLiterals(s *scrubber.Scrubber, creds []Credential, logger *slog.Logger) {
	if s == nil {
		return
	}
	for _, c := range creds {
		if len(c.Token) >= minScrubbableTokenBytes {
			if err := s.AddPattern("credential_"+c.ID, regexp.QuoteMeta(c.Token)); err != nil {
				// QuoteMeta output is always a valid regex, so this is
				// unreachable — but a silently unregistered credential is a silent
				// redaction hole, which is exactly the class of thing that must
				// never be swallowed. The credential value is NOT logged.
				logger.Error("failed to register credential scrubber pattern", "credential_id", c.ID, "error", err)
			}
		}
		// A rotation's grace value (#1882) is the credential's previous
		// value, held for exactly the same reason the current one is, and
		// it leaks the same way: a self-hosted gateway's old token has no
		// shape the built-ins recognise.
		if len(c.GraceToken) >= minScrubbableTokenBytes {
			if err := s.AddPattern("credential_"+c.ID+"_grace", regexp.QuoteMeta(c.GraceToken)); err != nil {
				logger.Error("failed to register credential grace scrubber pattern", "credential_id", c.ID, "error", err)
			}
		}
		// Custom headers are credential material by the same argument the
		// comment above makes for the token. A self-hosted gateway that
		// authenticates with `X-Api-Key: 9f2c…` instead of a bearer puts the
		// whole secret in a header value, and that value matches no built-in
		// shape either — so registering only the token leaves it unredacted in
		// a memory write. The sidecar already holds these for exactly the same
		// reason it holds the token.
		//
		// Sorted so the registered pattern set is deterministic across boots:
		// map iteration order would otherwise vary and make one sidecar's
		// pattern list differ from another's for identical config.
		names := make([]string, 0, len(c.Headers))
		for name := range c.Headers {
			names = append(names, name)
		}
		sort.Strings(names)
		for i, name := range names {
			v := c.Headers[name]
			if len(v) < minScrubbableTokenBytes {
				continue
			}
			id := fmt.Sprintf("credential_%s_hdr_%d", c.ID, i)
			if err := s.AddPattern(id, regexp.QuoteMeta(v)); err != nil {
				// Header NAME is safe to log; the value never is.
				logger.Error("failed to register credential header scrubber pattern",
					"credential_id", c.ID, "header", name, "error", err)
			}
		}
	}
}

// memoryExecCloseTimeout bounds how long sidecar shutdown waits for the
// off-thread reindex queue to drain. A wedged reindex must not block
// container teardown indefinitely; 5s comfortably covers a normal drain
// while staying under typical orchestrator stop grace periods.
const memoryExecCloseTimeout = 5 * time.Second

// NewServer creates a sidecar server ready to start.
func NewServer(cfg ServerConfig) *Server {
	if cfg.Addr == "" {
		cfg.Addr = DefaultAddr
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	credStore := NewCredStore()
	if len(cfg.Credentials) > 0 {
		credStore.Load(cfg.Credentials)
	}

	domains := append([]string{}, cfg.AllowedDomains...)

	// Determine network mode: "free" means skip allowlist checks.
	// Fail CLOSED by default (S1, 2026-06 audit): when no NetworkPolicy is
	// declared the sidecar runs RESTRICTED, so a crew that never set a policy
	// can only reach the allowlisted hosts (DefaultAllowedDomains — the LLM /
	// provider APIs every CLI adapter needs) rather than the entire internet.
	// Unrestricted egress is opt-in via an explicit Mode:"free" policy.
	// Unknown modes likewise default to restricted to prevent silent egress.
	freeMode := false // default when no policy is set: restricted (fail closed)
	allowPrivateEndpoints := false
	if cfg.NetworkPolicy != nil {
		allowPrivateEndpoints = cfg.NetworkPolicy.AllowPrivateEndpoints
		switch cfg.NetworkPolicy.Mode {
		case "free":
			freeMode = true
		case "restricted":
			freeMode = false
			domains = append(domains, cfg.NetworkPolicy.AllowedDomains...)
		default:
			cfg.Logger.Error("unknown network mode, defaulting to restricted", "mode", cfg.NetworkPolicy.Mode)
			freeMode = false
		}
	}

	allowlist := egressallow.SidecarAllowlist(domains)

	// #1160: policyDomainsHash covers ONLY the per-crew policy domains
	// (cfg.NetworkPolicy.AllowedDomains — restricted mode; empty otherwise),
	// never DefaultAllowedDomains. The orchestrator's restart-skip decision
	// compares this against a hash it computes independently over the SAME
	// per-crew domain list it asked for — it has no way to know about the
	// ~19 hardcoded LLM domains merged into `domains` above, so reporting a
	// hash of the FULL merged allowlist here would never match and would
	// permanently defeat the optimization (every restricted-mode crew would
	// restart its sidecar on every exec, silently reverting to the
	// pre-#1160 behavior).
	var policyDomains []string
	if cfg.NetworkPolicy != nil && cfg.NetworkPolicy.Mode == "restricted" {
		policyDomains = cfg.NetworkPolicy.AllowedDomains
	}
	policyDomainsHash := NewDomainAllowlist(policyDomains).Hash()

	// s is created BEFORE the proxy so the observer closure can capture
	// a stable reference to the server for journal emission. Proxy holds
	// the closure as a function pointer, so rotating the credential store
	// or IPC config on s later still gets picked up on the next emit.
	s := &Server{
		credStore:   credStore,
		allowlist:   allowlist,
		ipc:         cfg.IPC,
		routeAuth:   cfg.RouteAuth,
		crewMembers: cfg.CrewMembers,
		runs:        newRunRegistry(),
		logger:      cfg.Logger,
		readyCh:     make(chan struct{}),
		// Shared scrubber instance reused by every /memory/write
		// validation pass. Its pattern list is fixed before the HTTP
		// server starts accepting (New() + the credential literals
		// registered immediately below) and never mutated after, so a
		// single instance under concurrent handlers is safe.
		scrubber: scrubber.New(),
		// Single-worker, strict-FIFO, no-drop executor for post-write
		// reindex + journal emit. Started here so it's live before the
		// HTTP server begins accepting writes.
		memoryExec:        newMemoryExecutor(cfg.Logger),
		peerMemoryEngines: make(map[string]*memory.Engine),
	}

	registerCredentialLiterals(s.scrubber, cfg.Credentials, cfg.Logger)

	// Billing-mode + plan come from the orchestrator-set env vars in
	// exec_env.go. Defaults to "metered" when missing so a sidecar started
	// outside a managed exec (rare; happens in tests) still produces sane
	// ledger rows. Read once at startup — credential type is fixed for the
	// life of one agent container so re-reading per call would just burn
	// syscalls.
	billingMode := os.Getenv("CREWSHIP_BILLING_MODE")
	if billingMode == "" {
		billingMode = "metered"
	}
	subscriptionPlan := os.Getenv("CREWSHIP_SUBSCRIPTION_PLAN")

	// E0: seed the boot run so its per-run context (the chat it was dispatched
	// for) is known immediately, rather than only once it makes its first
	// authenticated call. Every later run of this crew registers itself on
	// first use — see registerRunFromToken.
	if cfg.IPC != nil && cfg.IPC.RunID != "" {
		s.runs.start(cfg.IPC.RunID, runState{
			AgentID:   cfg.IPC.AgentID,
			AgentSlug: cfg.IPC.AgentSlug,
			ChatID:    cfg.IPC.RunChatID,
		})
	}

	// #1385: fingerprint the crew-bound IPC token so /health can advertise
	// which master minted it. Empty when no IPC token is configured (crew-less
	// or standalone sidecar), which the server reads as "nothing to compare".
	var tokenFP string
	if cfg.IPC != nil {
		tokenFP = internaltoken.Fingerprint(cfg.IPC.Token)
	}

	var upstreamDial func(context.Context, string, string) (net.Conn, error)
	if cfg.IPC != nil {
		upstreamDial = cfg.IPC.relayDial()
	}
	proxy := NewProxy(ProxyConfig{
		Transport:    cfg.ProxyTransport,
		UpstreamDial: upstreamDial,
		CredStore:    credStore,
		Allowlist:    allowlist,
		// The SAME scrubber the server holds, not a second one. Nothing in
		// proxy.go reads this field today, but registerCredentialLiterals
		// registers every CredStore token on s.scrubber — so a fresh instance
		// here would hand the proxy a scrubber that knows none of them, and the
		// first code path to start using it would redact nothing while looking
		// entirely correct.
		Scrubber:           s.scrubber,
		Logger:             cfg.Logger,
		FreeMode:           freeMode,
		AllowPrivate:       allowPrivateEndpoints,
		OnNetworkDenial:    s.recordNetworkDenial,
		OnEgress:           s.buildEgressObserver(),
		OnLLMCall:          s.buildLLMCallObserver(),
		OnLLMAdmission:     s.buildLLMAdmission(),
		OnGraceFallback:    s.buildGraceFallbackObserver(),
		ResolveLLMIdentity: s.llmRouteIdentity,
		RecheckGrants:      s.recheckCredentialGrants,
		ResolveBedrock:     s.resolveBedrock,
		BillingMode:        billingMode,
		SubscriptionPlan:   subscriptionPlan,
		BuildHash:          selfExeHash(),
		PolicyDomainsHash:  policyDomainsHash,
		TokenFP:            tokenFP,
		ConfigFingerprint:  cfg.ConfigFingerprint,
		IPCFingerprint:     cfg.IPC.fingerprint,
		IPCBootFingerprint: cfg.IPC.bootFingerprint(),
	})
	s.proxy = proxy

	// Initialize memory engine if configured.
	//
	// agentMemoryBase / crewMemoryBase MUST be set whenever the
	// orchestrator hands us a BasePath, even if memory.New() (the
	// FTS5 indexer) fails. The dispatcher's path validator
	// (internal/memory/tools.go isInsideMemoryRoot) reads only the
	// base-path strings, and a single bad FTS5 init would otherwise
	// silently disable memory.read / memory.write / memory.search
	// while the boot context (AGENT.md / CREW.md / PERSONA.md baked
	// into the system prompt) keeps working — splitting the agent's
	// experience into "Q1-style boot recall works, mid-session tools
	// silently 'path escapes memory root'." Caught live on dev1
	// 2026-05-22 during A/B memory testing.
	//
	// Path resolution and FTS indexing are independent surfaces:
	// validator reads strings, indexer reads SQLite. Either can
	// degrade without taking the other down.
	if cfg.Memory != nil && cfg.Memory.Enabled && cfg.Memory.BasePath != "" {
		s.agentMemoryBase = cfg.Memory.BasePath
		s.memoryStorageRoot = cfg.Memory.TrustedStorageRoot
		s.memoryAgentSlug = cfg.Memory.AgentSlug
		s.deferAgentIndex = cfg.Memory.SkipAgentIndex
		proxy.memoryConfigured = true
		if !cfg.Memory.SkipAgentIndex {
			// Ensure the base directory exists before SQLite tries to open
			// {basePath}/index.sqlite — on a freshly provisioned crew the
			// `.memory` directory hasn't been created by anything else yet,
			// and SQLite errors `SQLITE_CANTOPEN (14)` rather than auto-
			// creating parent paths. (Mirrors the existing CrewMemoryPath
			// branch below.) Without this, memory-enabled crews that were
			// never seeded with `--with-memory` permanently lose mid-session
			// tools on first boot. (Issue #530.)
			if err := memory.EnsureDirNoFollow(s.memoryStorageRoot, cfg.Memory.BasePath); err != nil {
				cfg.Logger.Error("failed to create agent memory dir", "error", err, "path", cfg.Memory.BasePath)
			}
			engine, err := s.newMemoryEngine(cfg.Memory.BasePath)
			if err != nil {
				cfg.Logger.Error("failed to init memory engine (path-based memory tools still functional; FTS5 search disabled)",
					"error", err, "path", cfg.Memory.BasePath)
			} else {
				s.memoryEngine = engine
				// Index existing memory files on startup
				if err := engine.Reindex(); err != nil {
					cfg.Logger.Warn("initial memory reindex failed", "error", err)
				}
				cfg.Logger.Info("memory engine initialized", "path", cfg.Memory.BasePath)
			}

		}
		// Crew shared memory, whoever's run started this sidecar: the crew has
		// one sidecar, so its FTS5 index still has a single writer.
		if cfg.Memory.CrewMemoryPath != "" {
			s.crewMemoryBase = cfg.Memory.CrewMemoryPath
			// Ensure crew memory directory exists (may not on first run)
			if err := memory.EnsureDirNoFollow(s.memoryStorageRoot, cfg.Memory.CrewMemoryPath); err != nil {
				cfg.Logger.Error("failed to create crew memory dir", "error", err, "path", cfg.Memory.CrewMemoryPath)
			}
			crewEngine, err := s.newMemoryEngine(cfg.Memory.CrewMemoryPath)
			if err != nil {
				cfg.Logger.Error("failed to init crew memory engine (path-based crew memory tools still functional)",
					"error", err, "path", cfg.Memory.CrewMemoryPath)
			} else {
				s.crewMemoryEngine = crewEngine
				if err := crewEngine.Reindex(); err != nil {
					cfg.Logger.Warn("initial crew memory reindex failed", "error", err)
				}
				cfg.Logger.Info("crew memory engine initialized", "path", cfg.Memory.CrewMemoryPath)
			}
		}
	}

	// MCP gateway v1: servers and credentials are fetched per acting agent,
	// so it needs the IPC channel and the run key that verifies run tokens.
	if cfg.MCPGatewayV1 {
		s.mcpV1Enabled = true
		if cfg.IPC != nil && cfg.IPC.AgentRunKey != "" && cfg.IPC.BaseURL != "" {
			s.mcpV1 = newMCPGatewayV1(cfg.IPC, allowlist, freeMode, allowPrivateEndpoints, cfg.Logger)
			cfg.Logger.Info("MCP gateway v1 enabled")
		} else {
			cfg.Logger.Warn("MCP gateway v1 requested but this sidecar has no run key or IPC; the route answers 503")
		}
	}

	// Initialize the legacy MCP Gateway if servers are configured and v1 is
	// off. With v1 on, the boot agent's servers are never loaded: v1 serves
	// each agent its own.
	if len(cfg.MCPServers) > 0 && !cfg.MCPGatewayV1 {
		s.mcpGateway = NewMCPGateway(cfg.MCPServers, cfg.IPC, cfg.Logger)
		// #1367: gate MCP egress on the SAME crew allowlist the proxy enforces
		// for agent container egress, so a restricted crew cannot reach a
		// non-allowlisted host through an MCP tool call.
		s.mcpGateway.SetEgressAllowlist(allowlist, freeMode)
		cfg.Logger.Info("MCP gateway initialized", "servers", len(cfg.MCPServers))
	}

	s.githubBroker = cfg.GitHubBroker
	s.githubRuns = newGitHubRuns(newGitHubRunAuthority(cfg.IPC))
	s.httpServer = &http.Server{
		Addr:              cfg.Addr,
		Handler:           s.buildHandler(proxy),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	return s
}

// buildHandler creates the HTTP handler that routes memory API requests
// to dedicated handlers while passing everything else to the forward proxy.
func (s *Server) buildHandler(proxy *Proxy) http.Handler {
	// The forward proxy must remain the top-level handler because it handles
	// both regular HTTP requests (with absolute URLs) and CONNECT tunnels.
	// We intercept only localhost requests to specific paths.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Sidecar control-plane endpoints only fire when BOTH the
		// Host header parses as localhost AND the underlying TCP
		// connection actually came from a loopback IP. Pre-Patch-E
		// the gate only checked r.Host, which an attacker on the same
		// crew bridge could spoof:
		//
		//   curl --resolve localhost:9119:172.18.0.5 \
		//        http://localhost:9119/credentials
		//
		// Host header = "localhost:9119" → isLocalhost passed; TCP
		// connection went to 172.18.0.5 (a peer crew's sidecar) and
		// the agent over there happily handled it. The RemoteAddr
		// check defeats that — host.docker.internal hairpin from the
		// agent's own container still lands on 127.0.0.1 because the
		// sidecar listens on that loopback port inside its own
		// container's network namespace.
		if (isLocalhost(r.Host) || isLocalhost(r.URL.Host)) && remoteIsLoopback(r) {
			if s.ipc != nil && s.ipc.CrewOnly &&
				!(r.Method == http.MethodGet && (r.URL.Path == "/crews/telemetry" || r.URL.Path == "/health")) &&
				!(r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/page-webhooks/")) {
				writeJSONResponse(w, http.StatusForbidden, map[string]string{"error": "crew sidecar allows telemetry only"})
				return
			}
			// #1254 item A / CRE-153: the memory surface is guarded HERE,
			// before the route switch picks a handler, not inside the
			// handlers. #1274 put the token check in
			// handleMemoryMCPForAgent only and the five legacy routes ten
			// lines below — /memory/{read,write,search,status,reindex},
			// which do no identity resolution at all and resolve the tier
			// from the BOOT agent's s.agentMemoryBase — kept serving a
			// sibling that simply omitted its Authorization header. Opting
			// in per handler is what let that happen; a prefix gate in
			// front of the switch covers every memory route that exists
			// now and every one added later.
			if isMemoryRoutePath(r.URL.Path) && s.refuseUnauthorizedMemory(w, r) {
				return
			}
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/mooring":
				s.handleMooring(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/gridcraft":
				s.handleGridCraft(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/documents/draft":
				s.handleDocumentDraft(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/documents/draft":
				s.handleDocumentDraft(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/documents/create":
				s.handleDocumentCreate(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/page-webhooks/"):
				s.handlePageWebhook(w, r)
				return
			// E0 run lifecycle. Registered FIRST so it cannot be shadowed by a
			// future prefix route, and handled entirely inside the sidecar —
			// see handleRunEnd for why this is a route at all rather than a
			// push from crewshipd.
			// The path literal is spelled out rather than referenced through
			// runEndPath because routeKeysFromSource (the coverage guard in
			// memory_routes_coverage_test.go) reads the router's SOURCE for
			// string literals — a constant here would make the route invisible
			// to the very test that exists to stop routes going unclassified.
			case r.Method == http.MethodPost && r.URL.Path == "/agent/run/end":
				s.handleRunEnd(w, r)
			case r.Method == http.MethodPost && r.URL.Path == "/agent/run/network-wait":
				s.handleNetworkWait(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/agent/run/inbox-grant":
				s.handleInboxGrant(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/agent/run/artifact-capability":
				s.handleRunArtifactCapability(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/memory/search":
				s.handleMemorySearch(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/memory/write":
				s.handleMemoryWrite(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/memory/read":
				s.handleMemoryRead(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/memory/status":
				s.handleMemoryStatus(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/memory/reindex":
				s.handleMemoryReindex(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mcp/memory":
				// PR-A F1: in-container MCP server exposing the four memory
				// tools (read/write/search/append_daily) via JSON-RPC 2.0.
				// Adapters (Claude/Codex/Gemini/OpenCode/Droid) auto-inject
				// a crewship-memory server entry pointing here so the model
				// gets native function calling for memory without curl gymnastics.
				s.handleMemoryMCP(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/mcp/memory/"):
				// Per-agent variant: crew members share one sidecar, and the
				// legacy bare path can only serve the agent the sidecar was
				// STARTED for. The orchestrator injects /mcp/memory/{slug}
				// into each agent's MCP config so every member's memory
				// calls resolve to its OWN .memory tier (CRE-137: alex's
				// writes used to land in sam's directory).
				s.handleMemoryMCPForAgent(w, r, strings.TrimPrefix(r.URL.Path, "/mcp/memory/"))
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mcp/gridcraft":
				s.handleGridCraftMCP(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/mcp/gridcraft":
				s.handleGridCraftMCP(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mcp/craft-native":
				s.handleNativeCraftMCP(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mcp/mooring":
				s.handleMooringMCP(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mcp/routines":
				// In-container MCP server exposing the routine-authoring
				// tools (save_routine / list_routines) via JSON-RPC 2.0.
				// Adapters auto-inject a crewship-routines server entry
				// pointing here so the model authors routines as native
				// tool calls instead of shelling out to curl /pipelines/save
				// (which weak models probe before committing). Reuses the
				// same savePipeline test_run→save flow as POST /pipelines/save.
				s.handleRoutinesMCP(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mcp/issues":
				s.handleIssuesMCP(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mcp/notify":
				// In-container MCP server exposing the notification tools
				// (list_notification_channels / notify_send). An agent can
				// reach a human on a channel a human paired it with —
				// default-deny, rate limited, and scrubbed server-side.
				s.handleNotifyMCP(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/assign":
				s.handleAssign(w, r)
				return
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/results/"):
				s.handleResults(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/query":
				s.handleQuery(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/standup":
				s.handleStandup(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/escalate":
				s.handleEscalate(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/report-confidence":
				s.handleReportConfidence(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mission/create":
				s.handleMissionCreate(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/mission/templates":
				s.handleMissionTemplates(w, r)
				return
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/mission/") && !strings.Contains(r.URL.Path[len("/mission/"):], "/"):
				s.handleMissionStatus(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/mission/") && strings.HasSuffix(r.URL.Path, "/start"):
				s.handleMissionStart(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/keeper/request":
				s.handleKeeperRequest(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/keeper/execute":
				s.handleKeeperExecute(w, r)
				return
			// GET /keeper/request/{id} — the agent-facing poll for an
			// escalation's outcome (#2574). Identity-resolved inside the
			// handler (actingAgentID) like its POST siblings.
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/keeper/request/"):
				s.handleKeeperRequestStatus(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/expose-port":
				s.handleExposePort(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/crews":
				s.handleListCrews(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/crews/telemetry":
				s.handleCrewTelemetry(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/crew/create":
				s.handleCreateCrew(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/agent/create":
				s.handleCreateAgent(w, r)
				return
			// PR-D F5: LEAD-initiated ephemeral hire. Proxies to
			// /api/v1/internal/agents/hire on crewshipd, which
			// applies the crew autonomy_level gate.
			case r.Method == http.MethodPost && r.URL.Path == "/spawn":
				s.handleSpawn(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/credentials":
				s.handleListCredentials(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/crew-connections":
				s.handleListCrewConnections(w, r)
				return
			// POST /agent-credentials and POST /crew-connections used to be
			// registered here. Both forwarded to an internal endpoint that does
			// not exist: /api/v1/internal/agent-credentials is registered
			// nowhere, and /api/v1/internal/crew-connections is GET-only
			// (router_internal.go:157), so the mux answered 404 / 405 with a
			// text body that proxyToAPIFiltered could not decode as JSON — the
			// agent got a 502 "invalid response" every time. They were dead on
			// arrival, not merely unused (#1768). Removed rather than left as
			// guardNone rows, because an unauthenticated route that LOOKS like
			// it grants credential assignment is a standing invitation for
			// someone to "fix" it by adding the backend half without the gate.
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/chat/proposal/") && strings.HasSuffix(r.URL.Path, "/edit"):
				s.handleProposalEdit(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/chat/proposal/create":
				s.handleProposalCreate(w, r)
				return
			// A run lists the files of its own chat it may read
			// (chat_attachments_list.go); the server decides the scope.
			case r.Method == http.MethodGet && r.URL.Path == "/attachments":
				s.handleChatAttachmentList(w, r)
				return
			// Native Craft tools of the run's chat document (craft_agent_tools.go).
			case r.Method == http.MethodPost && r.URL.Path == "/craft/agent-tools":
				s.handleCraftAgentTools(w, r)
				return
			// A run reads one chat attachment stored outside the container
			// (chat_attachments.go); the server authorizes run and attachment.
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/attachment/") && strings.HasSuffix(r.URL.Path, "/content"):
				s.handleChatAttachmentContent(w, r)
				return
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/attachment/"):
				s.handleChatAttachmentRead(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/issue/create":
				s.handleIssueCreate(w, r)
				return
			// Issue verbs (issue_verbs.go). /issue/create is matched above,
			// so the prefix arms below never see it. Each one resolves the
			// ACTING agent from the per-agent bearer token before forwarding
			// — reads included, since the board is crew data and a token-less
			// sibling must not fall back to the boot identity.
			case r.Method == http.MethodGet && r.URL.Path == "/issues":
				s.handleIssuesList(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/issue/") && strings.HasSuffix(r.URL.Path, "/show"):
				s.handleIssueShow(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/issue/") && strings.HasSuffix(r.URL.Path, "/start"):
				s.handleIssueStart(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/issue/") && strings.HasSuffix(r.URL.Path, "/work"):
				s.handleIssueWork(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/issue/") && strings.HasSuffix(r.URL.Path, "/comment"):
				s.handleIssueComment(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/issue/") && strings.HasSuffix(r.URL.Path, "/link"):
				s.handleIssueLink(w, r)
				return
			// Attachment verbs (issue_attachments.go). The single-attachment
			// arm is matched on Contains("/attachments/") and must come BEFORE
			// the collection arm: "/issue/ENG-4/attachments/att_1" also has the
			// "/issue/" prefix, and the PATCH/GET prefix arms further down would
			// otherwise swallow it as a plain issue read.
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/issue/") && strings.Contains(r.URL.Path, "/attachments/"):
				s.handleIssueAttachmentRead(w, r)
				return
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/issue/") && strings.HasSuffix(r.URL.Path, "/attachments"):
				s.handleIssueAttachmentsList(w, r)
				return
			// The comment-READ verb (§11.1, work package B5, #2345) — MUST
			// come before the generic GET /issue/ prefix arm below, the same
			// reason the attachments list arm precedes it: "/issue/ENG-4/comments"
			// also matches that prefix, and without this arm first it would
			// be swallowed as a plain issue-by-identifier read.
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/issue/") && strings.HasSuffix(r.URL.Path, "/comments"):
				s.handleIssueCommentsList(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/issue/") && strings.HasSuffix(r.URL.Path, "/attachments"):
				s.handleIssueAttach(w, r)
				return
			case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/issue/"):
				s.handleIssueUpdate(w, r)
				return
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/issue/"):
				s.handleIssueGet(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/manifest":
				s.handleGetManifest(w, r)
				return
			case r.Method == http.MethodPatch && r.URL.Path == "/manifest":
				s.handleUpdateManifest(w, r)
				return
			// Pipeline routes — agent-authored DSL workflows. Save
			// runs the test_run gate inline; list/get are pure
			// forwards; run/dry_run inject invoker headers from IPC.
			case r.Method == http.MethodPost && r.URL.Path == "/pipelines/save":
				s.handlePipelinesSave(w, r)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/pipelines":
				s.handlePipelinesList(w, r)
				return
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/pipelines/") && !strings.Contains(r.URL.Path[len("/pipelines/"):], "/"):
				slug := strings.TrimPrefix(r.URL.Path, "/pipelines/")
				s.handlePipelinesGet(w, r, slug)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/pipelines/") && strings.HasSuffix(r.URL.Path, "/run"):
				slug := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/pipelines/"), "/run")
				s.handlePipelinesRun(w, r, slug)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/pipelines/") && strings.HasSuffix(r.URL.Path, "/dry_run"):
				slug := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/pipelines/"), "/dry_run")
				s.handlePipelinesDryRun(w, r, slug)
				return

			// Pages producer route (docs/specs/pages.md §7.1 rule 4, #1946).
			// One arm, because one push writes one panel; pages.go refuses
			// any other shape rather than guessing at it.
			case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/pages/"):
				s.handlePagePush(w, r)
				return

			// PRD-SLASH-CAPABILITIES-2026 §6.5 — slash-action routes.
			// Agent requests to create a routine schedule, a skill or a
			// credential. Authorization happens server-side, the sidecar
			// just forwards.
			case r.Method == http.MethodPost && r.URL.Path == "/routines/schedules/create":
				s.handleRoutineScheduleCreate(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/skills/generate":
				s.handleSkillGenerate(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/skills/author":
				s.handleSkillAuthor(w, r)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/credentials/create":
				s.handleCredentialCreate(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/credentials/") && strings.HasSuffix(r.URL.Path, "/rotate"):
				s.handleCredentialRotate(w, r)
				return

			// MCP gateway v1 (credentials 1.0): per-run token, stateless MCP.
			// GET/DELETE reach the handler too and get the SDK's 405.
			case (r.Method == http.MethodPost || r.Method == http.MethodGet || r.Method == http.MethodDelete) && strings.HasPrefix(r.URL.Path, "/mcp/gateway/v1/"):
				s.handleMCPGatewayV1(w, r)
				return
			// OAuth discovery probes: a definite 404 so no agent CLI tries to
			// log in to the sidecar.
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/.well-known/"):
				s.handleWellKnownNotFound(w, r)
				return
			// Legacy MCP gateway routes: acting identity required, gone when
			// v1 is on.
			case r.Method == http.MethodGet && r.URL.Path == "/mcp/tools":
				s.handleLegacyMCPGated(w, r, s.handleMCPListTools)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/mcp/call":
				s.handleLegacyMCPGated(w, r, s.handleMCPCallTool)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/mcp/status":
				s.handleLegacyMCPGated(w, r, s.handleMCPStatus)
				return
			// Cross-crew connection routes
			case r.Method == http.MethodGet && r.URL.Path == "/connections":
				s.handleConnectionsList(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/connections/") && strings.HasSuffix(r.URL.Path, "/message"):
				s.handleConnectionSendMessage(w, r)
				return
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/connections/") && strings.HasSuffix(r.URL.Path, "/messages"):
				s.handleConnectionListMessages(w, r)
				return
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/connections/") && strings.HasSuffix(r.URL.Path, "/files"):
				s.handleConnectionReadFiles(w, r)
				return
			case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/connections/") && strings.HasSuffix(r.URL.Path, "/files"):
				s.handleConnectionWriteFiles(w, r)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	})
}

func writeJSONResponse(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// proxyIPCJSON forwards a request to crewshipd over IPC with a 15s timeout,
// decodes the JSON response, and writes it back to the client. The label is
// used in error messages (e.g. "issue create" → "issue create request failed").
// If body is nil, no request body is sent.
func (s *Server) proxyIPCJSON(w http.ResponseWriter, r *http.Request, method, path, label string, body []byte) {
	s.proxyIPCJSONHeaders(w, r, method, path, label, body, nil)
}

// proxyIPCJSONHeaders is proxyIPCJSON plus caller-supplied extra headers on
// the forwarded request (e.g. the hybrid search forward's
// X-Acting-Agent-Slug, #1348). Extra headers are applied BEFORE the
// internal token is set, so an extras map can never override
// X-Internal-Token.
func (s *Server) proxyIPCJSONHeaders(w http.ResponseWriter, r *http.Request, method, path, label string, body []byte, extra http.Header) {
	if refuseSecretResolutionForward(w, path) {
		return
	}
	if s.ipc == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "IPC not configured"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, s.ipc.BaseURL+path, reqBody)
	if err != nil {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]string{"error": "failed to create request"})
		return
	}
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range extra {
		for _, v := range vs {
			httpReq.Header.Add(k, v)
		}
	}
	httpReq.Header.Set("X-Internal-Token", s.ipc.Token)
	setRunProof(httpReq, r.Context())

	resp, err := s.ipc.client(ipcClient).Do(httpReq)
	if err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{
			"error": fmt.Sprintf("%s request failed: %v", label, err),
		})
		return
	}
	defer resp.Body.Close()

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": "invalid response from crewshipd"})
		return
	}

	writeJSONResponse(w, resp.StatusCode, result)
}

// CredStore returns the credential store for external updates.
func (s *Server) CredStore() *CredStore {
	return s.credStore
}

// Allowlist returns the domain allowlist for external modifications.
func (s *Server) Allowlist() *DomainAllowlist {
	return s.allowlist
}

// Ready returns a channel that is closed once the TCP listener is bound
// and the server is accepting connections. Use this to gate readiness signals.
func (s *Server) Ready() <-chan struct{} {
	return s.readyCh
}

// Start begins listening. Blocks until context is cancelled or an error occurs.
// The listener is always closed: either via Shutdown (context cancel) or on Serve error.
func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.httpServer.Addr)
	if err != nil {
		return fmt.Errorf("sidecar listen: %w", err)
	}

	// Update Addr to reflect the actual port (useful when Addr was ":0")
	s.httpServer.Addr = ln.Addr().String()

	if s.githubBroker != nil {
		brokerCtx, stopBroker := context.WithCancel(ctx)
		defer stopBroker()
		if err := s.startGitHubBroker(brokerCtx); err != nil {
			_ = ln.Close()
			return err
		}
	}

	// Signal that the listener is bound and we're ready to accept connections.
	close(s.readyCh)

	// One count per provider actually held, from a single store pass. The old
	// line logged anthropic + openai only, so a Google-only (or, now,
	// OpenRouter-only) sidecar started looking like it had booted with no
	// credentials at all.
	s.logger.Info("sidecar proxy started",
		"addr", s.httpServer.Addr,
		"provider_creds", s.credStore.CountsByProvider(),
	)

	errCh := make(chan error, 1)
	go func() {
		if err := s.httpServer.Serve(ln); err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	// Periodic reindex for crew shared memory — catches updates from other agents
	// writing to /crew/shared/.memory/ via filesystem. 60s interval balances freshness
	// vs SQLite write cost. Only the lead sidecar runs this (owns the index).
	var crewReindexDone chan struct{}
	if s.crewMemoryEngine != nil {
		crewReindexDone = make(chan struct{})
		go func() {
			defer close(crewReindexDone)
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := s.crewMemoryEngine.Reindex(); err != nil {
						s.logger.Warn("crew memory periodic reindex failed", "error", err)
					}
				}
			}
		}()
	}

	// Reconcile the in-memory credential snapshot: evict credentials whose
	// #1373 lease has lapsed (local, every tick) and drop any crewshipd no
	// longer lists as live (revocation — needs IPC, fails open).
	go s.startCredentialReaper(ctx)

	// Connect to MCP servers in the background (don't block startup)
	if s.mcpGateway != nil {
		go func() {
			startupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if err := s.mcpGateway.Connect(startupCtx); err != nil {
				s.logger.Warn("MCP gateway partial connect failure", "error", err)
			}
			if _, err := s.mcpGateway.DiscoverTools(startupCtx); err != nil {
				s.logger.Warn("MCP gateway tool discovery failed", "error", err)
			}
		}()
	}

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Drain the off-thread reindex/journal queue first (bounded) so
		// any reindex the agent triggered just before stop still lands
		// before the engine is closed underneath it.
		if s.memoryExec != nil {
			if !s.memoryExec.Close(memoryExecCloseTimeout) {
				s.logger.Warn("memory executor drain timed out on shutdown")
			}
		}
		if s.mcpGateway != nil {
			s.mcpGateway.Close()
		}
		s.mcpV1.Close()
		if s.memoryEngine != nil {
			s.memoryEngine.Close()
		}
		if crewReindexDone != nil {
			<-crewReindexDone // wait for reindex goroutine to finish
		}
		if s.crewMemoryEngine != nil {
			s.crewMemoryEngine.Close()
		}
		s.closePeerMemoryEngines()
		if err := s.httpServer.Shutdown(shutCtx); err != nil {
			s.httpServer.Close()
			return fmt.Errorf("sidecar shutdown: %w", err)
		}
		return nil
	case err := <-errCh:
		if s.memoryExec != nil {
			if !s.memoryExec.Close(memoryExecCloseTimeout) {
				s.logger.Warn("memory executor drain timed out on shutdown")
			}
		}
		if s.mcpGateway != nil {
			s.mcpGateway.Close()
		}
		s.mcpV1.Close()
		if s.memoryEngine != nil {
			s.memoryEngine.Close()
		}
		if crewReindexDone != nil {
			<-crewReindexDone // wait for reindex goroutine to finish
		}
		if s.crewMemoryEngine != nil {
			s.crewMemoryEngine.Close()
		}
		s.closePeerMemoryEngines()
		return err
	}
}
