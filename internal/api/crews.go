package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/ws"
)

// normalizeDomain extracts and validates a bare hostname from a domain entry.
// It handles inputs like "https://api.github.com/path", "api.github.com:443",
// and "api.github.com" — always returning just the hostname (lowercase, trimmed).
// Returns empty string for invalid entries.

func normalizeDomain(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// If it looks like a URL (has scheme or slashes), parse it.
	if strings.Contains(s, "://") || strings.HasPrefix(s, "//") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		s = u.Hostname()
	}
	// Strip port if present (e.g. "api.github.com:443")
	host, _, err := net.SplitHostPort(s)
	if err == nil {
		s = host
	}
	s = strings.ToLower(s)
	// Basic validation: must contain at least one dot, no spaces/newlines
	if !strings.Contains(s, ".") || strings.ContainsAny(s, " \t\n\r") {
		return ""
	}
	// Wildcard subdomains (#1377): "*" is only valid as the leading label of a
	// "*.example.com" entry. Anything after the leading "*." — and every other
	// label — must be a plain hostname label, so "a.*.com", "*.foo*.com" and a
	// bare "*." are rejected while "*.github.com" is preserved verbatim.
	rest := s
	if wild := strings.HasPrefix(s, "*."); wild {
		rest = s[2:]
	}
	if rest == "" || strings.ContainsRune(rest, '*') {
		return ""
	}
	return s
}

// CrewHandler provides CRUD endpoints for managing crews (teams of agents) within a workspace.

// crewProvisionEnqueuer kicks off an async devcontainer build for a crew.
// Satisfied by *ProvisioningHandler; an interface so the crew handler stays
// testable and works with provisioning disabled (nil = skip).
type crewProvisionEnqueuer interface {
	EnqueueForCrew(ctx context.Context, crewID, workspaceID string) (EnqueueResult, error)
	// EnsureProvisioned blocks until the crew's image exists, building it
	// if it does not. ContainerStart gates on it for the same reason the
	// dispatch path does: a crew started with no provisioned image comes
	// up on the bare runtime, which has no agent CLI. Returns immediately
	// when the crew needs no provisioning or its image is already local.
	EnsureProvisioned(ctx context.Context, crewID, workspaceID string, timeout time.Duration) error
}

// crewActivityNoter records that a crew's container was just used, so the
// orchestrator's idle-TTL reaper knows the container exists and when its
// clock started. Satisfied by *orchestrator.Orchestrator; an interface so
// the crew handler stays testable and works with no orchestrator wired
// (nil = skip, as on a server started without one).
//
// Narrow on purpose. ContainerStart needs exactly one method, and taking
// the concrete type would drag the whole orchestrator into every test
// that starts a crew.
type crewActivityNoter interface {
	NoteCrewActivity(crewID, containerID string, ttlHours int)
	// ForgetCrewActivity drops the crew from the reaper's bookkeeping
	// because its container is already stopped. ContainerStop calls it so
	// the reaper does not go on evaluating an entry that points at a dead
	// container and then log an idle-expiry for something a human stopped.
	ForgetCrewActivity(crewID string)
}

type CrewHandler struct {
	containerCleanup *resourcelifecycle.Controller

	db            *sql.DB
	hub           *ws.Hub
	logger        *slog.Logger
	license       *license.License
	socketPath    string
	provisioner   crewProvisionEnqueuer
	policyJournal journal.Emitter
	// container reaches the live container runtime for the /services live
	// inventory endpoint (#services). nil when Docker isn't wired (tests,
	// --no-docker) — Services then answers an empty list rather than
	// erroring. Set via SetContainer.
	container provider.ContainerProvider
	// activity reports crew container starts to the idle-TTL reaper. nil
	// when no orchestrator is wired. See SetActivityNoter.
	activity crewActivityNoter
}

// NewCrewHandler creates a CrewHandler with the given database and logger.

func NewCrewHandler(db *sql.DB, logger *slog.Logger) *CrewHandler {
	return &CrewHandler{db: db, logger: logger}
}

// SetHub attaches a WebSocket hub for broadcasting crew events.

func (h *CrewHandler) SetHub(hub *ws.Hub) { h.hub = hub }

// SetProvisioner wires proactive provisioning: when a crew is created or its
// devcontainer/mise config changes, the build is kicked off in the background
// straight away — so the crew is runnable by the time the operator dispatches
// an issue, without them ever touching a "Build now" button. nil disables it
// (the dispatch-time gate still provisions lazily as a safety net).
func (h *CrewHandler) SetProvisioner(p crewProvisionEnqueuer) { h.provisioner = p }

// maybeAutoProvision enqueues a background devcontainer build when the crew's
// config actually needs one. Fire-and-forget: EnqueueForCrew returns as soon as
// the job is spawned (and is idempotent — a no-op if a build is already in
// flight), and the provision.* WS events light up the toolbar popover. Failures
// to enqueue are logged, not surfaced — the dispatch-time EnsureProvisioned gate
// will retry and surface a real error if the crew is run before it's ready.
//
// A crew without agents is left alone: its image must hold the agents' CLIs, so
// a build started now is thrown away as soon as the first agent arrives. That
// agent starts the build (ensureCrewImageHasAdapter), or its first run does.
func (h *CrewHandler) maybeAutoProvision(crewID, workspaceID, devcontainerCfg, miseCfg string) {
	if h.provisioner == nil || !crewNeedsProvision(devcontainerCfg, miseCfg) {
		return
	}
	adapters, err := crewAgentAdapters(context.Background(), h.db, crewID)
	if err != nil {
		h.logger.Warn("read crew agents before proactive provision", "crew_id", crewID, "error", err)
	} else if len(adapters) == 0 {
		return
	}
	if _, err := h.provisioner.EnqueueForCrew(context.Background(), crewID, workspaceID); err != nil {
		h.logger.Warn("proactive auto-provision enqueue failed (dispatch gate will retry)",
			"crew_id", crewID, "error", err)
	}
}

// derefStr returns the pointed-to string or "" for a nil *string.
func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (h *CrewHandler) broadcastCrewEvent(eventType, workspaceID string, payload map[string]string) {
	broadcastWorkspaceEvent(h.hub, workspaceID, eventType, payload)
}

// SetLicense attaches the license for enforcing crew count limits.

func (h *CrewHandler) SetLicense(lic *license.License) { h.license = lic }

// SetSocketPath sets the Unix socket path used to restart crew containers via IPC.

func (h *CrewHandler) SetSocketPath(path string) { h.socketPath = path }

// SetContainer wires the container provider used by the live service
// inventory endpoint (GET /api/v1/crews/{crewId}/services).
func (h *CrewHandler) SetContainer(cp provider.ContainerProvider) { h.container = cp }

// SetActivityNoter wires the idle-TTL reaper's activity feed, used by
// ContainerStart.
//
// Orchestrator.NoteCrewActivity states the invariant: every path that
// calls EnsureCrewRuntime must call it, because the reaper only knows
// about containers it has been told about. Every other start site is
// covered incidentally — an agent run follows and reports the activity.
// `crew start` is the first whose whole purpose is to start a container
// with no run behind it, so an unreported start would run past its
// container_ttl_hours until crewshipd restarted and rediscovered it.
func (h *CrewHandler) SetActivityNoter(n crewActivityNoter) { h.activity = n }

// restartCrewContainer stops the crew container via IPC so it gets recreated
// with the new network policy on the next agent run.
//
// The caller passes a context with WithoutCancel applied (the
// request that triggered the restart has already returned 200, so
// we don't want its cancellation to propagate here -- but we do
// want its OTel span + auth values so the sidecar call is
// observable and audited). crewStopIPCTimeout still applies via
// the http.Client to bound the outbound call.

// crewStopIPCTimeout bounds one stop or recycle of a crew: 30 seconds of grace
// for the container, its audit records before that and its declared services
// after. Shorter than the three minutes `crewship crew stop` waits, so a person
// gets this server's answer and not a timeout of their own client.
const crewStopIPCTimeout = 150 * time.Second

// stopCrewContainerIPC asks crewshipd to stop a crew's runtime container
// and its sidecars, returning crewshipd's status code.
//
// The stop lives on crewshipd, not here, because crewshipd already owns
// the whole operation: handleContainerStop resolves the container name,
// stops the runtime, and then stops the crew's sidecars through the
// optional SidecarProvider (internal/server/routes_container.go). Doing
// it in this process would mean a second implementation of the sidecar
// half — and sidecar teardown is the exact area where a duplicated,
// slightly-different implementation once reached into another tenant's
// Postgres (#1732, see crew_sidecar_teardown.go).
//
// Asymmetric with ContainerStart on purpose: starting needs the crew's
// DB-resolved config (cached image, mounts, env, declared services),
// which lives in THIS process; stopping needs only the container name,
// which crewshipd can resolve itself.
func (h *CrewHandler) stopCrewContainerIPC(ctx context.Context, crewID string) (int, error) {
	client := &http.Client{
		Timeout: crewStopIPCTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", h.socketPath)
			},
		},
	}
	reqURL := fmt.Sprintf("http://crewshipd/crews/%s/container/stop", url.PathEscape(crewID))
	req, err := http.NewRequestWithContext(ctx, "POST", reqURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func (h *CrewHandler) restartCrewContainer(ctx context.Context, crewID string) error {
	return h.recycleCrewContainer(ctx, crewID, "recycle")
}

func (h *CrewHandler) recycleCrewContainer(ctx context.Context, crewID, action string) error {
	if h.socketPath == "" {
		return errors.New("container control socket unavailable")
	}
	client := &http.Client{
		Timeout: crewStopIPCTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", h.socketPath)
			},
		},
	}
	reqURL := fmt.Sprintf("http://crewshipd/crews/%s/container/%s", url.PathEscape(crewID), action)
	req, err := http.NewRequestWithContext(ctx, "POST", reqURL, nil)
	if err != nil {
		h.logger.Warn("failed to build container stop request", "error", err)
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		h.logger.Debug("container stop via IPC (may not be running)", "crew_id", crewID, "error", err)
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("container recycle returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// crewContainerIsRunning asks crewshipd whether this crew's container is up
// right now. Used by the resize path to decide whether the change it just
// stored is pending on a recreate (#1681).
//
// Best-effort, and deliberately biased toward silence: no IPC socket, an
// unreachable crewshipd, a non-200 or an undecodable body all answer false.
// Every one of those means this process cannot see a container runtime — and
// crewshipd is the thing that owns the containers, so "I cannot reach it" and
// "nothing is running" are the same answer in practice. Inventing a warning
// there would put a stale-limits notice on an instance that has no limits to
// be stale.
//
// Bounded at 3s: it runs inside a PATCH, before the response is written, and a
// slow daemon must not turn a crew edit into a hung request.
func (h *CrewHandler) crewContainerIsRunning(ctx context.Context, crewID string) bool {
	if h.socketPath == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	client := &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", h.socketPath)
			},
		},
	}
	reqURL := fmt.Sprintf("http://crewshipd/crews/%s/container/status", url.PathEscape(crewID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		h.logger.Debug("crew container status via IPC (may not be running)", "crew_id", crewID, "error", err)
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var status struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&status); err != nil {
		return false
	}
	return status.Status == "running"
}

// ContainerStatus proxies a crew's container status from crewshipd over the
// IPC unix socket. It backs the dashboard's restart-progress feedback after a
// network-policy change (which stops the container so it gets recreated with
// the new policy on the next run) and the `crewship crew container-status` CLI
// command.
//
// GET /api/v1/crews/{crewId}/container-status
//
// Failure modes are deliberately soft: the endpoint answers 200 with a coarse
// status string ("not_configured" when there is no IPC socket, "unknown" when
// crewshipd is unreachable) rather than a 5xx, because the caller is a polling
// UI/CLI that treats those as transient "still settling" states, not errors.
// Only crew-not-found (workspace scoping) and a missing id are hard failures.
func (h *CrewHandler) ContainerStatus(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	crewID := r.PathValue("crewId")

	if crewID == "" {
		replyError(w, http.StatusBadRequest, "crewId is required")
		return
	}

	// Scope to the caller's workspace — never leak another workspace's crew.
	//
	// The crew's CONFIGURED container limits come out of the same read: they
	// are what the effective limits crewshipd reports are compared against
	// (#1681), and a second query for them could answer about a different
	// version of the row.
	var configuredMemoryMB int
	var configuredCPUs float64
	err := h.db.QueryRowContext(r.Context(),
		"SELECT container_memory_mb, container_cpus FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL",
		crewID, workspaceID).Scan(&configuredMemoryMB, &configuredCPUs)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Crew not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "container status: crew lookup", err)
		return
	}

	if h.socketPath == "" {
		writeJSON(w, http.StatusOK, map[string]any{"crew_id": crewID, "status": "not_configured"})
		return
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", h.socketPath)
			},
		},
	}
	// Key the IPC call by the raw crew ID (matching restartCrewContainer); the
	// crewshipd side resolves slug→container name before inspecting Docker.
	reqURL := fmt.Sprintf("http://crewshipd/crews/%s/container/status", url.PathEscape(crewID))
	ipcReq, err := http.NewRequestWithContext(r.Context(), "GET", reqURL, nil)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"crew_id": crewID, "status": "unknown"})
		return
	}
	resp, err := client.Do(ipcReq)
	if err != nil {
		h.logger.Debug("container status via IPC (may not be running)", "crew_id", crewID, "error", err)
		writeJSON(w, http.StatusOK, map[string]any{"crew_id": crewID, "status": "unknown"})
		return
	}
	defer resp.Body.Close()

	var ipcResp map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ipcResp); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"crew_id": crewID, "status": "unknown"})
		return
	}
	// Always stamp the caller's crew ID — never trust the IPC-supplied value.
	ipcResp["crew_id"] = crewID
	// What the crew is configured for, and where the running container
	// disagrees (#1681). See crew_container_drift.go.
	crewContainerDrift(ipcResp, configuredMemoryMB, configuredCPUs)
	writeJSON(w, http.StatusOK, ipcResp)
}

type crewCountResponse struct {
	Agents  int `json:"agents"`
	Members int `json:"members"`
}

type crewResponse struct {
	CodexReadiness *managedlaunch.Readiness `json:"codex_readiness,omitempty"`

	ID                string  `json:"id"`
	WorkspaceID       string  `json:"workspace_id"`
	Name              string  `json:"name"`
	Slug              string  `json:"slug"`
	Description       *string `json:"description"`
	Color             *string `json:"color"`
	Icon              *string `json:"icon"`
	AvatarStyle       *string `json:"avatar_style"`
	ContainerMemoryMB int     `json:"container_memory_mb"`
	ContainerCPUs     float64 `json:"container_cpus"`
	ContainerTTLHours *int    `json:"container_ttl_hours"`
	// NetworkMode is the CONFIGURED egress policy — the operator's intent, as
	// stored. The two fields below are the EFFECTIVE state: whether the
	// container provider this instance runs actually applies it, and why not.
	// They are derived from the provider's capability report at read time
	// (crew_egress_enforcement.go), never written to the crews row, so a crew
	// moved between providers reports the truth for wherever it is now.
	//
	// Enforced defaults true and is set false only on a positive report, so a
	// read path that forgets to annotate cannot invent an alarm — but the two
	// read paths that matter (List, Get) are both covered, and
	// TestCrewGet/List pin it.
	NetworkApplyState   *string `json:"network_apply_state,omitempty"`
	NetworkApplyError   *string `json:"network_apply_error,omitempty"`
	NetworkMode         string  `json:"network_mode"`
	NetworkModeEnforced bool    `json:"network_mode_enforced"`
	// NetworkModeUnenforcedReason is the provider's own words for what is
	// missing. Empty (and omitted) whenever the mode is enforced.
	NetworkModeUnenforcedReason string   `json:"network_mode_unenforced_reason,omitempty"`
	AllowedDomains              []string `json:"allowed_domains"`
	// AllowPrivateEndpoints (#961) opts this crew into reaching a
	// private/LAN model endpoint (RFC1918/loopback); link-local/metadata
	// stay blocked regardless. Default false = strict SSRF fence.
	AllowPrivateEndpoints bool `json:"allow_private_endpoints"`
	// Deprecated: stored for compatibility, no effect. Tool-enabled Codex
	// always uses the crew container boundary.
	AllowCodexOuterSandbox bool    `json:"allow_codex_outer_sandbox"`
	MCPConfigJSON          *string `json:"mcp_config_json,omitempty"`
	EscalationConfig       *string `json:"escalation_config,omitempty"`
	RuntimeImage           *string `json:"runtime_image,omitempty"`
	// Set by showEnvironment, only for someone who may change them.
	DevcontainerConfig *string                 `json:"devcontainer_config,omitempty"`
	MiseConfig         *string                 `json:"mise_config,omitempty"`
	Environment        *crewEnvironmentSummary `json:"environment,omitempty"`
	storedDevcontainer *string
	storedMise         *string
	ServicesJSON       *publicServiceConfig `json:"services_json,omitempty"`
	CachedImage        *string              `json:"cached_image,omitempty"`
	ConfigHash         *string              `json:"config_hash,omitempty"`
	IssuePrefix        *string              `json:"issue_prefix"`
	// MaxEphemeralAgents is the per-crew quota enforced by the hire
	// flow (see agents_hire.go). Surfaced on the crew response so the
	// PR-G policy panel can render + PATCH it without a second fetch.
	MaxEphemeralAgents int               `json:"max_ephemeral_agents"`
	CreatedAt          string            `json:"created_at"`
	UpdatedAt          string            `json:"updated_at"`
	Count              crewCountResponse `json:"_count"`
}

func parseAllowedDomains(raw *string) []string {
	if raw == nil || *raw == "" {
		return []string{}
	}
	var domains []string
	if err := json.Unmarshal([]byte(*raw), &domains); err != nil {
		return []string{}
	}
	return domains
}

// scanCrewRow scans one crew row in the shared column order used by the
// List / Get / Update SELECTs and applies the parseAllowedDomains
// post-step on success. The three queries are NOT column-identical —
// Get additionally selects issue_prefix (after escalation_config) and
// Update omits services_json — so the two optional columns are toggled
// by flags to keep the destination list aligned with each caller's
// SELECT exactly. Works for both *sql.Row and *sql.Rows via the Scan
// interface.
func scanCrewRow(sc interface{ Scan(...any) error }, c *crewResponse, withIssuePrefix, withServicesJSON bool) error {
	var allowedDomainsJSON *string
	dest := make([]any, 0, 28)
	dest = append(dest, &c.ID, &c.WorkspaceID, &c.Name, &c.Slug, &c.Description,
		&c.Color, &c.Icon, &c.AvatarStyle, &c.ContainerMemoryMB, &c.ContainerCPUs,
		&c.ContainerTTLHours, &c.NetworkMode, &allowedDomainsJSON, &c.NetworkApplyState, &c.NetworkApplyError, &c.AllowPrivateEndpoints, &c.AllowCodexOuterSandbox,
		&c.MCPConfigJSON, &c.EscalationConfig)
	if withIssuePrefix {
		dest = append(dest, &c.IssuePrefix)
	}
	dest = append(dest, &c.RuntimeImage, &c.storedDevcontainer, &c.storedMise)
	if withServicesJSON {
		dest = append(dest, &c.ServicesJSON)
	}
	dest = append(dest, &c.CachedImage, &c.ConfigHash, &c.MaxEphemeralAgents,
		&c.CreatedAt, &c.UpdatedAt, &c.Count.Agents, &c.Count.Members)
	if err := sc.Scan(dest...); err != nil {
		return err
	}
	c.AllowedDomains = parseAllowedDomains(allowedDomainsJSON)
	return nil
}
