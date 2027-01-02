package orchestrator

// The sidecar's lifecycle, factored so both ways into a crew container use it.
//
// SidecarProxyEnv (exec_env.go) is the SECURITY half of #1473: every process
// that execs into a crew container carries the proxy variables, so the crew
// egress allowlist actually applies to it. That fix said nothing about whether
// a proxy is listening on the other end — and only ONE caller ever started one.
// ensureSidecar takes an *AgentRunRequest, so a routine `script` step, which
// has a crew but no agent, could not reach it. Its crew container came up
// through crewstart.StartResolved (the crew's declared SERVICE sidecars, not
// crewship-sidecar), and the step then ran with HTTP_PROXY pointed at a port
// nothing was bound to:
//
//	Failed to connect to 127.0.0.1 port 9119 after 0 ms: Couldn't connect to server
//
// settleSidecar is the shared check→decide→stop→start sequence, and the two
// entry points differ only in what they can resolve. That divergence between
// crew starts is the recurring bug in this area (see internal/pipeline's
// crew_start.go), so the answer is one sequence with two callers, not two
// sequences.
//
// What a CREW-level start can and cannot supply, precisely:
//
//	network policy (mode + allowlist + private-endpoint opt-in)  YES — all
//	    three are columns on `crews`, the same value for every member, and this
//	    is the load-bearing part for a script step.
//	route-auth key                                               YES — derived
//	    per (workspace, crew), no agent involved.
//	credentials                                                  NO — delivery
//	    is defined per AGENT (api.loadDeliveredCredentials(agentID)); there is
//	    no crew-wide grant to resolve. A crew-started sidecar therefore injects
//	    no provider auth into outbound requests. A script step does not want
//	    that anyway: it authenticates with what its own `script.env` /
//	    `{{ secrets.* }}` put in its environment.
//	memory config, MCP gateway                                   NO — both are
//	    keyed by agent id/slug. IPC is limited to read-only telemetry.
//
// Because a crew-started sidecar is deliberately that thin, it must never be
// inherited by an agent run, which needs all of the above. It is stamped with
// crewOnlySidecarFingerprint on boot, and crewOnlySidecarMustBeReplaced makes
// the agent path replace it — including on an instance with no internal auth
// configured, where both sides' HMAC fingerprints are empty and the ordinary
// config-fingerprint comparison cannot tell them apart.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/provider"
)

// crewOnlySidecarFingerprint is the config fingerprint a crew-level start
// stamps on the sidecar. It is a fixed label rather than an HMAC on purpose:
// sidecarConfigFingerprint returns "" when internal auth is unconfigured, and
// "no opinion" is exactly the state that must NOT be confused with "started
// without credentials". It cannot collide with a real fingerprint, which is
// always 24 lower-case hex characters.
const crewOnlySidecarFingerprint = "crew-only-telemetry-v1"
const legacyCrewOnlySidecarFingerprint = "crew-only-no-credentials"

// crewOnlySidecarMustBeReplaced reports whether a running sidecar was brought
// up by the crew-level path (no credentials or MCP gateway) and the
// current caller needs more than that. Split out from sidecarNeedsRestart so
// the credential-set comparison there keeps its "empty means no opinion"
// contract, which the crew path relies on to REUSE a sidecar an agent run
// already started with a fuller configuration.
func crewOnlySidecarMustBeReplaced(health *sidecarHealth, crewOnlyCaller bool) bool {
	if health == nil {
		return false
	}
	if health.ConfigFingerprint == legacyCrewOnlySidecarFingerprint {
		return true // the old crew sidecar has no telemetry IPC
	}
	return !crewOnlyCaller && health.ConfigFingerprint == crewOnlySidecarFingerprint
}

// sidecarSettleSpec is everything settleSidecar needs to decide between reuse,
// restart and cold start, and to boot a sidecar when it picks one of the
// latter two.
type sidecarSettleSpec struct {
	// logger is selected by the trusted run caller; nil preserves crew callers.
	logger      *slog.Logger
	containerID string
	// logID identifies the caller in the log line — the agent id on the agent
	// path, the crew id on the crew path.
	logID string

	// desiredMode / desiredDomains are compared against the running sidecar's
	// reported policy; networkPolicy is what a fresh start is booted with. They
	// must describe the same policy — the caller builds all three together.
	desiredMode    string
	desiredDomains []string
	networkPolicy  *SidecarNetworkPolicy

	// configFingerprint is stamped on a sidecar this call starts.
	// restartFingerprint is what the RUNNING sidecar's fingerprint is compared
	// against; "" means the caller has no opinion about the credential set.
	// The agent path passes the same value for both; the crew path stamps
	// crewOnlySidecarFingerprint but compares nothing.
	configFingerprint  string
	restartFingerprint string

	// crewOnly marks the crew-level caller — see crewOnlySidecarMustBeReplaced.
	crewOnly bool

	runID      string // empty for an agent-less crew sidecar
	creds      []Credential
	memoryCfg  *SidecarMemoryConfig
	ipcCfg     *SidecarIPCConfig
	routeAuth  *SidecarRouteAuth
	members    []SidecarCrewMember
	mcpServers []MCPServerConfig
	// mcpGatewayV1 is Config.Credentials.MCPGatewayV1 for the boot payload.
	mcpGatewayV1 bool
	githubBroker bool // start the GitHub broker in the sidecar

	// onStale fires when the running sidecar is an OLD bind-mounted binary
	// (#1008); onReuse fires when a healthy sidecar is kept. Both optional —
	// the agent path uses them for the journal signal and the per-agent memory
	// dir prep, neither of which the crew path has anything to say about.
	onStale func(runningHash string)
	onReuse func(*sidecarHealth)
}

// settleSidecar leaves the container with a sidecar that matches spec's policy,
// reusing a healthy one where it can. Reports whether it started one.
//
// #1220: the whole check→decide→stop→start sequence runs under a per-container
// lock. Without it, two execs dispatching at nearly the same moment both sample
// the same health state, both decide to (re)start, and both stop +
// startSidecar — one killing the other's freshly started sidecar, or
// double-starting it. The lock is released on return, so it never spans the
// caller's own long-lived work (the agent exec, or the script step).
func (o *Orchestrator) settleSidecar(ctx context.Context, spec sidecarSettleSpec) (started bool, err error) {
	logger := spec.logger
	if logger == nil {
		logger = o.logger
	}
	unlock := o.lockSidecarLifecycle(spec.containerID)
	defer unlock()

	needStart := true
	if health := checkSidecar(ctx, o.container, spec.containerID); health != nil {
		if health.Stale && spec.onStale != nil {
			// #1008: the running sidecar is an OLD bind-mounted binary from
			// before the last redeploy. It keeps serving stale memory/egress
			// behaviour with no other signal — surface it on a durable,
			// operator-watchable channel (#1160), not just stdout.
			spec.onStale(health.SidecarHash)
		}
		// A sidecar booted for another managed origin is replaced like any
		// other configuration change: the stop must be confirmed by the
		// sidecar owner, the token reaches only the new process on its boot
		// channel, and the new sidecar must authenticate the current
		// endpoint. One that cannot verify its own origin is left alone.
		ipcChanged := o.bootedForOtherIPC(health)
		if !ipcChanged && !o.matchesIPC(health) {
			return false, fmt.Errorf("sidecar IPC identity differs or is unavailable; verify the server and recreate the idle crew")
		}
		restart := ipcChanged || sidecarNeedsRestart(health, spec.desiredMode, spec.desiredDomains, spec.restartFingerprint) ||
			(spec.desiredMode == "restricted" && spec.networkPolicy != nil && health.AllowPrivateEndpoints != nil && *health.AllowPrivateEndpoints != spec.networkPolicy.AllowPrivateEndpoints) ||
			crewOnlySidecarMustBeReplaced(health, spec.crewOnly) ||
			sidecarMissingGrantedCredentials(health, spec.creds)
		if !restart {
			// #1160: restricted mode used to restart UNCONDITIONALLY here
			// ("the domain allowlist may differ between agents, so we always
			// restart to pick up the latest set") — with multiple agents
			// sharing one crew container, that made every OTHER agent's exec a
			// guaranteed kill+relaunch of an otherwise-healthy sidecar.
			// sidecarNeedsRestart only says yes when the mode or the allowlist
			// itself actually changed.
			logger.Info("sidecar already running, reusing",
				"id", spec.logID, "container_id", shortID(spec.containerID))
			needStart = false
			if spec.onReuse != nil {
				spec.onReuse(health)
			}
		} else {
			logger.Warn("sidecar runtime configuration changed, restarting",
				"running_mode", health.NetworkMode, "desired_mode", spec.desiredMode, "managed_ipc_changed", ipcChanged)
			// Containers drop all capabilities: UID 0 cannot signal UID 1002
			// without CAP_KILL. Stop as the sidecar owner, and refuse to launch
			// a replacement if the old listener did not exit. Otherwise the
			// health probe can falsely accept the stale process on the port.
			// The sidecar owner requests shutdown and waits for its lifetime lock.
			if err := o.execSidecarStop(ctx, provider.ExecConfig{
				ContainerID: spec.containerID,
				Cmd:         []string{sidecarBinaryPath, "--stop-sidecar"},
				Env:         sidecarExecEnv(),
				User:        sidecarExecUser,
			}); err != nil {
				return false, fmt.Errorf("stop stale sidecar: %w", err)
			}
		}
	}
	if !needStart {
		o.recordSidecarEgress(spec)
		return false, nil
	}
	if err := startSidecarWithOptions(ctx, o.container, spec.containerID, spec.runID, spec.creds, spec.memoryCfg,
		spec.ipcCfg, spec.routeAuth, spec.members, spec.networkPolicy, spec.mcpServers,
		spec.configFingerprint, logger, sidecarStartOptions{MCPGatewayV1: spec.mcpGatewayV1, GitHubBroker: spec.githubBroker}); err != nil {
		return false, err
	}
	if len(o.ipcRoot) != 0 && !o.matchesIPC(checkSidecar(ctx, o.container, spec.containerID)) {
		return false, fmt.Errorf("started sidecar did not authenticate managed IPC")
	}
	// The container may still mount the binary of an older version, when it was
	// too busy to be replaced and its sidecar had to be started again.
	if reporter, ok := o.container.(sidecarHashReporter); ok && spec.onStale != nil && reporter.ExpectedSidecarHash() != "" {
		if health := checkSidecar(ctx, o.container, spec.containerID); health != nil && health.Stale {
			spec.onStale(health.SidecarHash)
		}
	}
	o.recordSidecarEgress(spec)
	return true, nil
}

// recordSidecarEgress remembers the network policy the crew's running sidecar
// enforces, so the server's egress relay checks exactly that set (#5420)
// rather than a database copy that lags behind it.
func (o *Orchestrator) recordSidecarEgress(spec sidecarSettleSpec) {
	if spec.ipcCfg == nil || spec.ipcCfg.CrewID == "" || spec.networkPolicy == nil {
		return
	}
	policy := *spec.networkPolicy
	policy.AllowedDomains = append([]string(nil), policy.AllowedDomains...)
	o.sidecarEgress.Store(spec.ipcCfg.CrewID, policy)
	if observe, _ := o.sidecarEgressObserver.Load().(func(string, SidecarNetworkPolicy)); observe != nil {
		observe(spec.ipcCfg.CrewID, policy)
	}
}

// SetSidecarEgressObserver is told every policy recordSidecarEgress records,
// so the server can keep it across its own restarts while the crew's sidecar
// keeps running.
func (o *Orchestrator) SetSidecarEgressObserver(fn func(crewID string, policy SidecarNetworkPolicy)) {
	o.sidecarEgressObserver.Store(fn)
}

// SidecarEgressPolicy is the network policy the crew's sidecar was last
// settled with in this server process; false when none is known (for
// instance a sidecar started before the server restarted and not settled
// since).
func (o *Orchestrator) SidecarEgressPolicy(crewID string) (SidecarNetworkPolicy, bool) {
	v, ok := o.sidecarEgress.Load(crewID)
	if !ok {
		return SidecarNetworkPolicy{}, false
	}
	return v.(SidecarNetworkPolicy), true
}

// execSidecarStop requires a confirmed zero exit status. A health response
// after an unconfirmed stop may still be the old listener.
func (o *Orchestrator) execSidecarStop(ctx context.Context, cfg provider.ExecConfig) error {
	ctx, cancel := context.WithTimeout(ctx, preflightExecTimeout)
	defer cancel()
	res, err := o.container.Exec(ctx, cfg)
	if err != nil {
		return fmt.Errorf("exec stop command: %w", err)
	}
	defer res.Reader.Close()
	if _, err := io.Copy(io.Discard, res.Reader); err != nil {
		return fmt.Errorf("drain stop output: %w", err)
	}
	code, err := provider.WaitExecExit(ctx, o.container, res.ExecID, execProbeTimeout)
	if err != nil {
		return fmt.Errorf("wait for stop command: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("sidecar stop exited %d", code)
	}
	return nil
}

// CrewSidecarSpec addresses one crew's shared sidecar without an agent. Every
// field is a property of the crew, so a caller that resolved the crew's runtime
// config (provider.CrewConfig) already holds all of them.
type CrewSidecarSpec struct {
	CrewID      string
	WorkspaceID string
	ContainerID string

	// NetworkMode is "free" (the default for an empty string) or "restricted";
	// AllowedDomains is the crew's egress allowlist, honoured in restricted
	// mode. AllowPrivateEndpoints is the crew's opt-in to RFC1918/loopback
	// destinations, still ANDed with the instance ceiling.
	NetworkMode           string
	AllowedDomains        []string
	AllowPrivateEndpoints bool
}

// EnsureCrewSidecar guarantees the crew's crewship-sidecar is listening on
// 127.0.0.1:9119 inside its container, with the crew's egress policy, using the
// same start / healthy-reuse / policy-change-restart semantics as an agent run.
//
// It exists for the paths that exec into a crew container WITHOUT an agent —
// today, routine `script` steps. Those carry SidecarProxyEnv (#1473) and so
// depend on the proxy being up; before this they depended on some agent run
// having warmed the same container first, which on a fresh install is exactly
// what has not happened.
//
// It is a no-op when the sidecar is disabled instance-wide
// (CREWSHIP_SIDECAR_ENABLED=false): no agent run starts one there either. That
// is logged rather than raised, because it is the operator's own setting and
// not a fault of the step. Note what it means though — the step still carries
// the proxy environment, so on such an instance a script step's outbound calls
// fail and network_mode/allowed_domains never apply to it. That is unchanged
// by this door; it has been the shape since script steps first got the proxy.
//
// Read the package-level comment above for exactly what a crew-level start can
// and cannot hand the sidecar. In short: the full network policy, no
// credentials.
func (o *Orchestrator) EnsureCrewSidecar(ctx context.Context, spec CrewSidecarSpec) error {
	if o == nil {
		return nil
	}
	if spec.ContainerID == "" {
		return fmt.Errorf("ensure crew sidecar: no container id for crew %s", spec.CrewID)
	}

	o.mu.RLock()
	sidecarEnabled := o.sidecarEnabled
	ipcToken := o.ipcToken
	ipcBaseURL := o.ipcBaseURL
	o.mu.RUnlock()

	if !sidecarEnabled {
		// NOT "unproxied": RunScript appends SidecarProxyEnv unconditionally
		// (dropping it when the sidecar is off would silently widen script-step
		// egress on exactly the instances that turned the fence off), so the
		// step still points at 127.0.0.1:9119 with nothing listening and its
		// outbound calls fail rather than going direct. Loopback still works —
		// NO_PROXY covers it. This predates the crew-level start: the agent
		// path starts nothing here either.
		o.logger.Warn("sidecar disabled instance-wide — no proxy is started, and a script step still carries HTTP_PROXY, so its outbound calls fail and the crew allowlist never applies",
			"crew_id", spec.CrewID, "container_id", shortID(spec.ContainerID))
		return nil
	}

	desiredMode := strings.TrimSpace(strings.ToLower(spec.NetworkMode))
	if desiredMode == "" {
		desiredMode = "free"
	}
	var networkPolicy *SidecarNetworkPolicy
	var desiredDomains []string
	switch desiredMode {
	case "free":
		networkPolicy = &SidecarNetworkPolicy{Mode: "free"}
	case "restricted":
		// The crew allowlist widened by every per-agent contribution recorded
		// for THIS container (MCP stdio hosts, proxied model endpoints). Passing
		// an empty agent id with no extras records nothing and returns the union
		// as it stands, which is the same set the last agent exec computed — so
		// a script step does not restart a healthy sidecar just by holding a
		// narrower view of the allowlist than the members sharing it.
		desiredDomains = o.crewDesiredDomains(spec.ContainerID, "", spec.AllowedDomains, nil)
		networkPolicy = &SidecarNetworkPolicy{
			Mode:           "restricted",
			AllowedDomains: desiredDomains,
			// Same instance-ceiling AND that RunAgent applies (#974 S5): a crew
			// opt-in only takes effect when the instance permits it.
			AllowPrivateEndpoints: effectiveAllowPrivateEndpoints(spec.AllowPrivateEndpoints),
		}
	default:
		// Identical to the agent path: an unrecognised mode is not "free".
		// Refusing to start is the fail-closed answer — the caller surfaces it
		// and nothing runs with an unknown fence.
		return fmt.Errorf("ensure crew sidecar: unknown network mode %q for crew %s", spec.NetworkMode, spec.CrewID)
	}

	// The route-auth key is derived per (workspace, crew), so the crew path can
	// supply it in full. It lets the sidecar validate any member's derived LLM
	// route token without holding the master secret or a crew roster.
	var routeAuth *SidecarRouteAuth
	if key := internaltoken.DeriveLLMRouteKey(ipcToken, spec.WorkspaceID, spec.CrewID); key != "" {
		routeAuth = &SidecarRouteAuth{Key: key}
	}
	var ipcCfg *SidecarIPCConfig
	if ipcBaseURL != "" && ipcToken != "" {
		ipcCfg = &SidecarIPCConfig{
			InstallationRoot: o.ipcRoot,
			EgressRelay:      len(o.ipcRoot) != 0 && spec.CrewID != "",
			CrewOnly:         true, BaseURL: ipcBaseURL,
			Token:  sidecarIPCToken(ipcToken, spec.WorkspaceID, spec.CrewID, o.logger),
			CrewID: spec.CrewID, WorkspaceID: spec.WorkspaceID, ContainerID: spec.ContainerID,
		}
	}

	started, err := o.settleSidecar(ctx, sidecarSettleSpec{
		containerID:    spec.ContainerID,
		logID:          spec.CrewID,
		desiredMode:    desiredMode,
		desiredDomains: desiredDomains,
		networkPolicy:  networkPolicy,
		// Stamp the crew-only marker so the first agent run replaces this
		// sidecar rather than inheriting one with no credentials; compare
		// nothing, so a fuller sidecar an agent already started is reused.
		configFingerprint:  crewOnlySidecarFingerprint,
		restartFingerprint: "",
		crewOnly:           true,
		ipcCfg:             ipcCfg,
		routeAuth:          routeAuth,
	})
	if err != nil {
		return fmt.Errorf("ensure crew sidecar: %w", err)
	}
	if started {
		o.logger.Info("crew sidecar started for an agent-less exec (no credentials or MCP gateway; read-only telemetry IPC)",
			"crew_id", spec.CrewID, "container_id", shortID(spec.ContainerID), "network_mode", desiredMode)
	}
	return nil
}

// A regranted key has the same boot fingerprint as before revocation. Compare
// live provider counts too, so a reaped store is replenished on the next run.
// Older sidecars without counts keep their existing fingerprint behavior.
func sidecarMissingGrantedCredentials(health *sidecarHealth, creds []Credential) bool {
	expected := make(map[string]map[string]struct{})
	for _, c := range buildSidecarCreds(creds, nil) {
		if expected[c.Provider] == nil {
			expected[c.Provider] = make(map[string]struct{})
		}
		expected[c.Provider][c.ID] = struct{}{}
	}
	for provider, ids := range expected {
		if count, reported := health.ProviderCreds[provider]; reported && count < len(ids) {
			return true
		}
	}
	return false
}

// ApplyCrewNetworkPolicy requires a positive health report from the sidecar.
// Its caller holds exclusive admission to this crew's verified idle runtime.
func (o *Orchestrator) ApplyCrewNetworkPolicy(ctx context.Context, spec CrewSidecarSpec) error {
	if err := o.EnsureCrewSidecar(ctx, spec); err != nil {
		return err
	}
	health := checkSidecar(ctx, o.container, spec.ContainerID)
	domains := o.crewDesiredDomains(spec.ContainerID, "", spec.AllowedDomains, nil)
	if !o.matchesIPC(health) || health.NetworkMode != spec.NetworkMode || (spec.NetworkMode == "restricted" && (health.DomainsHash != DomainsHash(domains) || health.AllowPrivateEndpoints == nil || *health.AllowPrivateEndpoints != effectiveAllowPrivateEndpoints(spec.AllowPrivateEndpoints))) {
		return fmt.Errorf("sidecar has not confirmed the configured network policy")
	}
	return nil
}
