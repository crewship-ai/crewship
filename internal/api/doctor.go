package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/lookout"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// GET /api/v1/doctor answers "why does this server not work for me?" from
// data the server already keeps: the container runtime it dials, its disks,
// the work ledger, credential readiness, pending network requests, the audit
// chain and the crews' containers. It runs nothing, changes nothing and sends
// nothing anywhere; every check is a read with a time limit.
//
// Instance checks (runtime, disks, catalog, audit reseal across workspaces)
// are answered only to an instance administrator. Workspace checks need the
// workspace's OWNER or ADMIN role (or an instance administrator naming the
// workspace). A caller who gets neither half gets an empty list, not a 403:
// the route's own gate already refuses everyone below that.
//
// Output carries counts, slugs, ids and states. It never carries a credential
// value, an environment variable's value or a message body, and every
// free-form error string from a dependency passes through lookout.Redact.

// Doctor status values, the same enum `crewship doctor` prints.
const (
	doctorPass = "PASS"
	doctorWarn = "WARN"
	doctorFail = "FAIL"
	doctorInfo = "INFO"
)

// doctorCodes is the stable list of check codes. Scripts and agents branch on
// these; a code is never renamed or reused for another meaning.
var doctorCodes = []string{
	"RUNTIME_OK", "RUNTIME_UNREACHABLE", "RUNTIME_NONE", "RUNTIME_NOT_PROBED",
	"DISK_DATA_OK", "DISK_DATA_LOW", "DISK_DATA_UNKNOWN",
	"DISK_IMAGES_OK", "DISK_IMAGES_LOW", "DISK_IMAGES_UNKNOWN",
	"CATALOG_VERSION",
	"AUDIT_RESEAL_OK", "AUDIT_RESEAL_PENDING",
	"WORK_OK", "WORK_NEEDS_RECONCILIATION", "WORK_LEASE_EXPIRED", "WORK_NOT_READ",
	"AGENT_STATE_OK", "AGENT_RUNNING_WITHOUT_RUN", "AGENT_ERROR",
	"MODEL_CREDENTIALS_OK", "MODEL_CREDENTIAL_MISSING", "MODEL_CREDENTIALS_PARTIAL",
	"MODEL_CREDENTIAL_REJECTED", "CREDENTIAL_NOT_DELIVERED",
	"NETWORK_REQUESTS_OK", "NETWORK_REQUESTS_PENDING",
	"GITHUB_BROKER_OFF", "GITHUB_BROKER_ON", "GITHUB_BROKER_PARTIAL", "GITHUB_BROKER_NOT_READ",
	"GITHUB_ROUTINES_AFFECTED",
	"CREW_NETWORKS_SEPARATE", "CREW_NETWORKS_SHARED", "CREW_NETWORKS_PENDING",
	"CREW_NETWORKS_UNAVAILABLE", "CREW_NETWORKS_NOT_PROBED",
	"CREW_CONTAINERS_OK", "CREW_CONTAINER_ERROR", "CREW_CONTAINERS_NOT_PROBED",
	"COMPOSIO_SERVER_KEY_UNUSED", "COMPOSIO_OLD_KEYS", "COMPOSIO_OLD_KEYS_UNKNOWN",
}

type doctorCheck struct {
	Code    string   `json:"code"`
	Status  string   `json:"status"`
	Scope   string   `json:"scope"`
	Name    string   `json:"name"`
	Message string   `json:"message"`
	Next    []string `json:"next,omitempty"`
}

type doctorResponse struct {
	Schema      int           `json:"schema"`
	Version     string        `json:"version"`
	WorkspaceID string        `json:"workspace_id,omitempty"`
	Checks      []doctorCheck `json:"checks"`
	Failed      int           `json:"failed"`
	Warned      int           `json:"warned"`
}

// DoctorHandler holds its dependencies as functions so a test can stand in
// for a runtime, a disk or a container lister, and a missing dependency
// (no Docker client, no provisioner) degrades to INFO rather than a panic.
type DoctorHandler struct {
	db      *sql.DB
	logger  *slog.Logger
	version func() string

	// pingRuntime dials the container runtime this server drives; nil when
	// it drives none it can ping. runtimeName labels it.
	pingRuntime func(ctx context.Context) error
	runtimeName func() string
	hasRuntime  func() bool

	dataDir     func() (string, error)
	diskUsage   func(path string) (diskusage.Stats, error)
	imageUsage  func(ctx context.Context) (diskusage.Stats, error)
	crewLister  func() provider.CrewContainerLister
	crewNetwork func() provider.CrewNetworkReporter
	resealCount func() int
	resealFor   func(workspaceID string) bool
	isInstance  func(r *http.Request) bool
	// githubBroker reports credentials.github_broker; nil means off.
	githubBroker func() bool
	// composioServerKey reports a configured COMPOSIO_API_KEY; nil means none.
	composioServerKey func() bool
	// composioCopies reports whether an upgrade found copies of a shared key.
	composioCopies func(ctx context.Context) (bool, error)
	now            func() time.Time
}

// Thresholds. Free space below doctorDiskWarnPct of a volume warns, below
// doctorDiskFailPct fails; a lease that lapsed more than doctorLeaseGrace ago
// and was not reconciled is stuck; a network request older than
// doctorNetworkAge is waiting on a person.
const (
	doctorDiskWarnPct   = 10.0
	doctorDiskFailPct   = 2.0
	doctorLeaseGrace    = 5 * time.Minute
	doctorNetworkAge    = 15 * time.Minute
	doctorMaxAgents     = 200
	doctorMaxCrews      = 50
	doctorListedIDs     = 5
	doctorCheckDeadline = 5 * time.Second
	// doctorBudget bounds the whole request below the CLI's own 10 s probe
	// deadline, so a slow check costs its own row, not the answer.
	doctorBudget = 8 * time.Second
)

func (h *DoctorHandler) Get(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), doctorBudget)
	defer cancel()
	r = r.WithContext(ctx)
	instance := h.isInstance != nil && h.isInstance(r)
	ws := WorkspaceIDFromContext(ctx)
	workspace := ws != "" && (instance || canRole(RoleFromContext(ctx), "manage"))

	resp := doctorResponse{Schema: 1, Checks: []doctorCheck{}}
	if h.version != nil {
		resp.Version = h.version()
	}
	if instance {
		resp.Checks = append(resp.Checks, h.instanceChecks(ctx)...)
	}
	if workspace {
		resp.WorkspaceID = ws
		resp.Checks = append(resp.Checks, h.workspaceChecks(r, ws)...)
	}
	for i := range resp.Checks {
		c := &resp.Checks[i]
		c.Message = redactDoctorText(c.Message)
		switch c.Status {
		case doctorFail:
			resp.Failed++
		case doctorWarn:
			resp.Warned++
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// redactDoctorText is the last pass over every message: dependency errors
// (a Docker host URL with userinfo, an SDK error quoting a header) are the
// only free text in the output, and they get the same redaction as logs.
func redactDoctorText(s string) string {
	s = urlUserinfo.ReplaceAllString(s, "${1}***@")
	out, _ := lookout.Redact(s)
	return out
}

// urlUserinfo matches the user:password@ part of any URL in free text (a
// DOCKER_HOST like tcp://user:pass@host:2376 quoted in a dial error), which
// lookout's token shapes do not cover.
var urlUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/@\s]+@`)

func withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, doctorCheckDeadline)
}

// ─── instance checks ───────────────────────────────────────────────────

func (h *DoctorHandler) instanceChecks(ctx context.Context) []doctorCheck {
	checks := []doctorCheck{h.checkRuntime(ctx)}
	checks = append(checks, h.checkDataDisk(), h.checkImageDisk(ctx), h.checkCatalog())
	if h.hasRuntime != nil && h.hasRuntime() {
		checks = append(checks, h.checkCrewNetworks(ctx))
	}
	if h.composioServerKey != nil {
		checks = append(checks, h.checkComposioKeys(ctx))
	}
	if h.resealCount != nil {
		if n := h.resealCount(); n > 0 {
			checks = append(checks, doctorCheck{Code: "AUDIT_RESEAL_PENDING", Status: doctorWarn, Scope: "instance", Name: "audit chain (all workspaces)",
				Message: fmt.Sprintf("%d workspace(s) refuse new audit entries until an owner reseals the audit chain", n),
				Next:    []string{"crewship audit reseal --help"}})
		} else {
			checks = append(checks, doctorCheck{Code: "AUDIT_RESEAL_OK", Status: doctorPass, Scope: "instance", Name: "audit chain (all workspaces)",
				Message: "no workspace is waiting for an audit reseal"})
		}
	}
	return checks
}

func (h *DoctorHandler) checkRuntime(ctx context.Context) doctorCheck {
	c := doctorCheck{Scope: "instance", Name: "container runtime"}
	if h.hasRuntime == nil || !h.hasRuntime() {
		c.Code, c.Status = "RUNTIME_NONE", doctorWarn
		c.Message = "this server drives no container runtime, so no crew can start (it was started without one)"
		c.Next = []string{"restart crewshipd with a reachable Docker or Podman runtime"}
		return c
	}
	name := "the container runtime"
	if h.runtimeName != nil && h.runtimeName() != "" {
		name = h.runtimeName()
	}
	if h.pingRuntime == nil {
		c.Code, c.Status = "RUNTIME_NOT_PROBED", doctorInfo
		c.Message = name + " is in use; this server cannot ping it directly"
		return c
	}
	pctx, cancel := withDeadline(ctx)
	defer cancel()
	if err := h.pingRuntime(pctx); errors.Is(err, errDoctorNoDocker) {
		c.Code, c.Status = "RUNTIME_NOT_PROBED", doctorInfo
		c.Message = "a container runtime is in use; this server has no Docker API to ping it through"
		return c
	} else if err != nil {
		c.Code, c.Status = "RUNTIME_UNREACHABLE", doctorFail
		c.Message = name + " does not answer: " + err.Error()
		c.Next = []string{"check that the runtime (or its socket proxy) is running and reachable from crewshipd"}
		return c
	}
	c.Code, c.Status = "RUNTIME_OK", doctorPass
	c.Message = name + " answers"
	return c
}

// checkCrewNetworks compares what was asked for with the networks the running
// crews are really on: a crew moves only when its container is recreated, so
// the setting alone does not say who can reach whom.
func (h *DoctorHandler) checkCrewNetworks(ctx context.Context) doctorCheck {
	c := doctorCheck{Scope: "instance", Name: "crew networks"}
	notProbed := func(why string) doctorCheck {
		c.Code, c.Status, c.Message = "CREW_NETWORKS_NOT_PROBED", doctorInfo, "it is not known whether crews can reach each other: "+why
		return c
	}
	var reporter provider.CrewNetworkReporter
	if h.crewNetwork != nil {
		reporter = h.crewNetwork()
	}
	if reporter == nil {
		return notProbed("this container runtime does not report crew networks")
	}
	pctx, cancel := withDeadline(ctx)
	defer cancel()
	crews, err := h.crewRefs(pctx)
	if err != nil {
		return notProbed("the crews could not be read")
	}
	r, err := reporter.CrewNetworkReport(pctx, crews)
	if err != nil {
		return notProbed(err.Error())
	}
	c.Code, c.Status, c.Message, c.Next = crewNetworksVerdict(r)
	return c
}

func crewNetworksVerdict(r provider.CrewNetworkReport) (code, status, message string, next []string) {
	var wanted, running, own, sharing, unknown, toOwn, toShared []string
	for _, s := range r.Crews {
		name := s.Crew.Slug
		if s.Wanted {
			wanted = append(wanted, name)
		}
		if !s.Running {
			continue
		}
		running = append(running, name)
		switch s.Network {
		case provider.CrewNetworkOwn:
			own = append(own, name)
		case provider.CrewNetworkShared, provider.CrewNetworkMixed:
			sharing = append(sharing, name)
		default:
			unknown = append(unknown, name)
		}
		if s.Wanted && s.Network != provider.CrewNetworkOwn {
			toOwn = append(toOwn, name)
		}
		if !s.Wanted && (s.Network == provider.CrewNetworkOwn || s.Network == provider.CrewNetworkMixed || s.Network == provider.CrewNetworkOwnAndUnknown) {
			toShared = append(toShared, name)
		}
	}
	asked := "one shared network"
	switch {
	case r.All:
		asked = "a network for each crew"
	case len(wanted) > 0:
		asked = "their own network for " + shortList(wanted) + ", one shared network for the others"
	}
	source := r.Source
	if source == "" {
		source = "not set"
	}
	message = fmt.Sprintf("requested: %s (every crew: %s); running now: %d crew(s), %d on their own network", asked, source, len(running), len(own))
	if len(sharing) > 0 {
		message += "; on the shared network, where crews can reach each other's services: " + shortList(sharing)
	}
	if len(unknown) > 0 {
		message += "; network not known: " + shortList(unknown)
	}
	switch {
	case r.Unavailable != "" && (r.All || len(wanted) > 0):
		who := "every crew"
		if !r.All {
			who = shortList(wanted)
		}
		return "CREW_NETWORKS_UNAVAILABLE", doctorFail, message + "; " + who + " cannot start, because a network of its own is not available here: " + r.Unavailable,
			[]string{"fix the reason above, or let crews share one network: CREWSHIP_CREW_NETWORK_ALL=false and no crew in CREWSHIP_CREW_NETWORK_CREWS"}
	case len(toOwn)+len(toShared) > 0:
		if len(toOwn) > 0 {
			message += "; not on their own network alone until they are recreated: " + shortList(toOwn)
		}
		if len(toShared) > 0 {
			message += "; still on their own network until they are recreated: " + shortList(toShared)
		}
		return "CREW_NETWORKS_PENDING", doctorWarn, message, []string{"crewship crew restart-agents <crew>"}
	case r.All:
		return "CREW_NETWORKS_SEPARATE", doctorPass, message, nil
	case r.Unavailable != "":
		return "CREW_NETWORKS_SHARED", doctorWarn, message + "; separate networks are not available here: " + r.Unavailable, nil
	default:
		return "CREW_NETWORKS_SHARED", doctorWarn, message,
			[]string{"set CREWSHIP_CREW_NETWORK_ALL=true and restart the server; see https://docs.crewship.ai/security/container-isolation#roll-out-per-crew-networks"}
	}
}

func (h *DoctorHandler) crewRefs(ctx context.Context) ([]provider.CrewRef, error) {
	rows, err := h.db.QueryContext(ctx, `SELECT id, slug FROM crews WHERE deleted_at IS NULL ORDER BY slug, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []provider.CrewRef
	for rows.Next() {
		var c provider.CrewRef
		if err := rows.Scan(&c.ID, &c.Slug); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func shortList(names []string) string {
	if len(names) > doctorListedIDs {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:doctorListedIDs], ", "), len(names)-doctorListedIDs)
	}
	return strings.Join(names, ", ")
}

// diskVerdict grades a volume's free share.
func diskVerdict(s diskusage.Stats) string {
	if s.TotalBytes == 0 {
		return doctorInfo
	}
	free := float64(s.FreeBytes) / float64(s.TotalBytes) * 100
	switch {
	case free < doctorDiskFailPct:
		return doctorFail
	case free < doctorDiskWarnPct:
		return doctorWarn
	}
	return doctorPass
}

func diskMessage(what string, s diskusage.Stats) string {
	free := 0.0
	if s.TotalBytes > 0 {
		free = float64(s.FreeBytes) / float64(s.TotalBytes) * 100
	}
	return fmt.Sprintf("%s: %.1f GiB free of %.1f GiB (%.0f%% free)", what,
		float64(s.FreeBytes)/(1<<30), float64(s.TotalBytes)/(1<<30), free)
}

func (h *DoctorHandler) checkDataDisk() doctorCheck {
	c := doctorCheck{Scope: "instance", Name: "server data disk"}
	if h.dataDir == nil || h.diskUsage == nil {
		c.Code, c.Status, c.Message = "DISK_DATA_UNKNOWN", doctorInfo, "the data directory is not known to this process"
		return c
	}
	dir, err := h.dataDir()
	if err != nil {
		c.Code, c.Status, c.Message = "DISK_DATA_UNKNOWN", doctorInfo, "data directory not resolved: "+err.Error()
		return c
	}
	s, err := h.diskUsage(dir)
	if err != nil {
		c.Code, c.Status, c.Message = "DISK_DATA_UNKNOWN", doctorInfo, "free space not measured: "+err.Error()
		return c
	}
	c.Status = diskVerdict(s)
	c.Message = diskMessage("data directory", s)
	if c.Status == doctorPass || c.Status == doctorInfo {
		c.Code = "DISK_DATA_OK"
		return c
	}
	c.Code = "DISK_DATA_LOW"
	c.Next = []string{"free space on the server's data volume (old backups, agent outputs), or grow the volume"}
	return c
}

// checkComposioKeys never says that no key was shared: a key that was set
// earlier and removed leaves nothing on the server to tell.
func (h *DoctorHandler) checkComposioKeys(ctx context.Context) doctorCheck {
	c := doctorCheck{Scope: "instance", Name: "Composio server key"}
	revoke := "in Composio, revoke every key this server ever had in COMPOSIO_API_KEY or composio.api_key, older ones too, and check that they no longer work"
	if h.composioServerKey() {
		c.Code, c.Status, c.Message = "COMPOSIO_SERVER_KEY_UNUSED", doctorWarn, config.ComposioServerKeyNotice
		c.Next = []string{revoke, "remove the key from the server's configuration", "crewship integration composio key set"}
		return c
	}
	copies, err := false, error(nil)
	if h.composioCopies != nil {
		copies, err = h.composioCopies(ctx)
	}
	if err == nil && copies {
		c.Code, c.Status = "COMPOSIO_OLD_KEYS", doctorWarn
		c.Message = "an upgrade suspended stored Composio keys that may be copies of a key shared by every workspace; Crewship can't check whether that key was revoked in Composio"
		c.Next = []string{revoke}
		return c
	}
	c.Code, c.Status = "COMPOSIO_OLD_KEYS_UNKNOWN", doctorInfo
	c.Message = "COMPOSIO_API_KEY is not set now; whether it was set earlier can't be checked"
	c.Next = []string{"if it was: " + revoke}
	return c
}

func (h *DoctorHandler) checkImageDisk(ctx context.Context) doctorCheck {
	c := doctorCheck{Scope: "instance", Name: "image storage disk"}
	if h.imageUsage == nil {
		c.Code, c.Status, c.Message = "DISK_IMAGES_UNKNOWN", doctorInfo, "image storage is not measurable from this server"
		return c
	}
	ictx, cancel := withDeadline(ctx)
	defer cancel()
	s, err := h.imageUsage(ictx)
	if err != nil {
		c.Code, c.Status, c.Message = "DISK_IMAGES_UNKNOWN", doctorInfo, "image storage not measured: "+err.Error()
		return c
	}
	c.Status = diskVerdict(s)
	c.Message = diskMessage("image storage", s)
	if c.Status == doctorPass || c.Status == doctorInfo {
		c.Code = "DISK_IMAGES_OK"
		return c
	}
	c.Code = "DISK_IMAGES_LOW"
	c.Next = []string{"remove unused images in the container runtime, or grow its volume"}
	return c
}

func (h *DoctorHandler) checkCatalog() doctorCheck {
	c := doctorCheck{Code: "CATALOG_VERSION", Status: doctorInfo, Scope: "instance", Name: "component catalog"}
	cat := componentcatalog.Effective()
	if cat == nil {
		c.Message = "no component catalog is loaded"
		return c
	}
	c.Message = fmt.Sprintf("catalog %s (%s), models %s", cat.Version, cat.Source, cat.ModelsVersion)
	if pins, err := cat.CraftPins(); err == nil && len(pins) > 0 {
		c.Message += fmt.Sprintf(", %d Craft package pin(s)", len(pins))
	}
	return c
}

// ─── workspace checks ──────────────────────────────────────────────────

func (h *DoctorHandler) workspaceChecks(r *http.Request, ws string) []doctorCheck {
	ctx := r.Context()
	var checks []doctorCheck
	checks = append(checks, h.checkWork(ctx, ws)...)
	checks = append(checks, h.checkAgentStates(ctx, ws)...)
	checks = append(checks, h.checkModelCredentials(r, ws)...)
	checks = append(checks, h.checkNetworkRequests(ctx, ws), h.checkGitHubBroker(ctx, ws))
	checks = append(checks, h.checkGitHubRoutines(ctx, ws)...)
	if h.resealFor != nil {
		if h.resealFor(ws) {
			checks = append(checks, doctorCheck{Code: "AUDIT_RESEAL_PENDING", Status: doctorFail, Scope: "workspace", Name: "audit chain",
				Message: "this workspace refuses new audit entries until an owner reseals the audit chain",
				Next:    []string{"crewship audit reseal --help"}})
		} else {
			checks = append(checks, doctorCheck{Code: "AUDIT_RESEAL_OK", Status: doctorPass, Scope: "workspace", Name: "audit chain",
				Message: "audit entries are accepted"})
		}
	}
	checks = append(checks, h.checkCrewContainers(ctx, ws))
	return checks
}

func (h *DoctorHandler) queryIDs(ctx context.Context, q string, args ...any) ([]string, int, error) {
	qctx, cancel := withDeadline(ctx)
	defer cancel()
	rows, err := h.db.QueryContext(qctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var ids []string
	n := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, 0, err
		}
		n++
		if len(ids) < doctorListedIDs {
			ids = append(ids, id)
		}
	}
	return ids, n, rows.Err()
}

func workGetNext(ids []string) []string {
	next := make([]string, 0, len(ids))
	for _, id := range ids {
		next = append(next, "crewship work get "+id)
	}
	return next
}

func (h *DoctorHandler) checkWork(ctx context.Context, ws string) []doctorCheck {
	var out []doctorCheck
	notRead := func(err error) []doctorCheck {
		return []doctorCheck{{Code: "WORK_NOT_READ", Status: doctorInfo, Scope: "workspace", Name: "work ledger",
			Message: "work ledger not read: " + err.Error()}}
	}
	// The state term repeats idx_work_items_workspace_live's predicate so the
	// partial index serves the query instead of a scan of every item.
	ids, n, err := h.queryIDs(ctx, `SELECT id FROM work_items
		WHERE workspace_id = ? AND state IN ('starting','running','needs_reconciliation')
		  AND state = 'needs_reconciliation' ORDER BY updated_at`, ws)
	if err != nil {
		return notRead(err)
	}
	if n > 0 {
		out = append(out, doctorCheck{Code: "WORK_NEEDS_RECONCILIATION", Status: doctorWarn, Scope: "workspace", Name: "work ledger",
			Message: fmt.Sprintf("%d work item(s) lost their runtime (for example to a server restart) and hold their agent; check that the agent has ended before you resolve them", n),
			Next:    workGetNext(ids)})
	}
	// Driven from idx_work_attempts_live (live attempts by lease expiry), so
	// only attempts whose lease already lapsed are visited.
	cutoff := tsformat.Format(h.now().Add(-doctorLeaseGrace))
	ids, m, err := h.queryIDs(ctx, `SELECT w.id FROM work_attempts a
		JOIN work_items w ON w.id = a.work_id
		WHERE a.ended_at IS NULL AND a.lease_expires_at < ?
		  AND w.workspace_id = ? AND w.state IN ('starting','running')
		ORDER BY a.lease_expires_at`, cutoff, ws)
	if err != nil {
		return notRead(err)
	}
	if m > 0 {
		out = append(out, doctorCheck{Code: "WORK_LEASE_EXPIRED", Status: doctorWarn, Scope: "workspace", Name: "work ledger",
			Message: fmt.Sprintf("%d running work item(s) have a lease that lapsed more than %d minutes ago without being reconciled", m, int(doctorLeaseGrace.Minutes())),
			Next:    workGetNext(ids)})
	}
	if len(out) == 0 {
		out = append(out, doctorCheck{Code: "WORK_OK", Status: doctorPass, Scope: "workspace", Name: "work ledger",
			Message: "no work item is stuck"})
	}
	return out
}

func (h *DoctorHandler) checkAgentStates(ctx context.Context, ws string) []doctorCheck {
	var out []doctorCheck
	// An agent is RUNNING while the journal holds a run.started without its
	// terminal entry; that is how the server sets the status
	// (internal_runs.go), and a run need not have a work item. The query
	// visits only RUNNING agents (idx_agent_status) and their own journal
	// rows (idx_journal_agent_ts).
	slugs, n, err := h.queryIDs(ctx, `SELECT a.slug FROM agents a
		WHERE a.status = 'RUNNING' AND a.workspace_id = ? AND a.deleted_at IS NULL
		  AND NOT EXISTS (
		    SELECT 1 FROM journal_entries je1
		    WHERE je1.agent_id = a.id AND je1.workspace_id = a.workspace_id
		      AND je1.entry_type = 'run.started'
		      AND NOT EXISTS (
		        SELECT 1 FROM journal_entries je2
		        WHERE je2.trace_id = je1.trace_id AND je2.workspace_id = je1.workspace_id
		          AND je2.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop')
		          AND (je2.entry_type <> 'run.recovered_stop' OR je2.agent_id = je1.agent_id)))
		ORDER BY a.slug`, ws)
	if err != nil {
		return []doctorCheck{{Code: "AGENT_STATE_OK", Status: doctorInfo, Scope: "workspace", Name: "agent states", Message: "agents not read: " + err.Error()}}
	}
	if n > 0 {
		next := make([]string, 0, len(slugs))
		for _, s := range slugs {
			next = append(next, "crewship agent get "+s)
		}
		out = append(out, doctorCheck{Code: "AGENT_RUNNING_WITHOUT_RUN", Status: doctorWarn, Scope: "workspace", Name: "agent states",
			Message: fmt.Sprintf("%d agent(s) show RUNNING but have no run in progress: %s", n, strings.Join(slugs, ", ")),
			Next:    next})
	}
	slugs, n, err = h.queryIDs(ctx, `SELECT slug FROM agents
		WHERE workspace_id = ? AND deleted_at IS NULL AND status = 'ERROR' ORDER BY slug`, ws)
	if err == nil && n > 0 {
		next := make([]string, 0, len(slugs))
		for _, s := range slugs {
			next = append(next, "crewship agent get "+s)
		}
		out = append(out, doctorCheck{Code: "AGENT_ERROR", Status: doctorWarn, Scope: "workspace", Name: "agent states",
			Message: fmt.Sprintf("%d agent(s) ended their last run in ERROR: %s", n, strings.Join(slugs, ", ")),
			Next:    next})
	}
	if len(out) == 0 {
		out = append(out, doctorCheck{Code: "AGENT_STATE_OK", Status: doctorPass, Scope: "workspace", Name: "agent states",
			Message: "agent states agree with their runs"})
	}
	return out
}

// checkModelCredentials reads each agent's credential readiness once and
// reports three things from it: agents with no credential for their model,
// agents whose model credential the provider refused at its last check, and
// agents with a credential granted or linked to them that delivery leaves
// out. The second and third appear only when something is found.
func (h *DoctorHandler) checkModelCredentials(r *http.Request, ws string) []doctorCheck {
	c := doctorCheck{Scope: "workspace", Name: "model credentials"}
	ctx, cancel := withDeadline(r.Context())
	defer cancel()
	var total int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE workspace_id = ? AND deleted_at IS NULL`, ws).Scan(&total); err != nil {
		c.Code, c.Status, c.Message = "MODEL_CREDENTIALS_PARTIAL", doctorInfo, "agents not read: "+err.Error()
		return []doctorCheck{c}
	}
	rows, err := h.db.QueryContext(ctx, `SELECT id, slug FROM agents
		WHERE workspace_id = ? AND deleted_at IS NULL ORDER BY slug LIMIT ?`, ws, doctorMaxAgents)
	if err != nil {
		c.Code, c.Status, c.Message = "MODEL_CREDENTIALS_PARTIAL", doctorInfo, "agents not read: "+err.Error()
		return []doctorCheck{c}
	}
	type agentRef struct{ id, slug string }
	var agents []agentRef
	for rows.Next() {
		var a agentRef
		if err := rows.Scan(&a.id, &a.slug); err != nil {
			rows.Close()
			c.Code, c.Status, c.Message = "MODEL_CREDENTIALS_PARTIAL", doctorInfo, "agents not read: "+err.Error()
			return []doctorCheck{c}
		}
		agents = append(agents, a)
	}
	rows.Close()

	var missing, rejected, notDelivered []string
	checked := 0
	rr := r.WithContext(ctx)
	for _, a := range agents {
		if ctx.Err() != nil {
			break
		}
		res, err := resolveAgentCredentialReadiness(rr, h.db, ws, a.id)
		if err != nil || res == nil {
			continue
		}
		checked++
		switch {
		case res.ModelCredential.State == "missing":
			missing = append(missing, a.slug)
		case res.ModelCredential.State == "ready" && res.ModelCredential.Rejected != "":
			rejected = append(rejected, a.slug)
		}
		if len(res.NotDelivered) > 0 || len(res.HostBoundWithheld) > 0 {
			notDelivered = append(notDelivered, a.slug)
		}
	}
	unchecked := total - checked
	notChecked := ""
	if unchecked > 0 {
		notChecked = fmt.Sprintf(" (%d agent(s) not checked)", unchecked)
	}
	var out []doctorCheck
	switch {
	case len(missing) > 0:
		c.Code, c.Status = "MODEL_CREDENTIAL_MISSING", doctorFail
		c.Message = fmt.Sprintf("%d agent(s) receive no credential for their model, so their first model call fails: %s",
			len(missing), listAgents(missing)) + notChecked
		c.Next = readinessNext(missing)
	case unchecked > 0:
		// Silence about agents that were never looked at is not a pass.
		c.Code, c.Status = "MODEL_CREDENTIALS_PARTIAL", doctorInfo
		c.Message = fmt.Sprintf("%d of %d agent(s) checked receive a credential for their model; %d not checked (time limit, a read error, or more than %d agents)",
			checked, total, unchecked, doctorMaxAgents)
	default:
		c.Code, c.Status = "MODEL_CREDENTIALS_OK", doctorPass
		c.Message = fmt.Sprintf("every agent (%d) receives a credential for its model", checked)
	}
	out = append(out, c)
	if len(rejected) > 0 {
		out = append(out, doctorCheck{Code: "MODEL_CREDENTIAL_REJECTED", Status: doctorFail, Scope: "workspace", Name: "model credentials",
			Message: fmt.Sprintf("%d agent(s) receive a model credential the provider refused (401/403) at its last check, so their model calls fail until its value is replaced: %s",
				len(rejected), listAgents(rejected)) + notChecked,
			Next: append(readinessNext(rejected), "crewship credential rotate <credential> --value-stdin")})
	}
	if len(notDelivered) > 0 {
		out = append(out, doctorCheck{Code: "CREDENTIAL_NOT_DELIVERED", Status: doctorWarn, Scope: "workspace", Name: "credential delivery",
			Message: fmt.Sprintf("%d agent(s) have a credential granted or linked to them that is not delivered to their runs: %s",
				len(notDelivered), listAgents(notDelivered)) + notChecked,
			Next: readinessNext(notDelivered)})
	}
	return out
}

// listAgents joins sorted agent slugs for a message.
func listAgents(slugs []string) string {
	sort.Strings(slugs)
	return strings.Join(slugs, ", ")
}

// readinessNext points at the readiness report of the first few agents,
// which names each credential and says how to fix it.
func readinessNext(slugs []string) []string {
	sort.Strings(slugs)
	listed := slugs
	if len(listed) > doctorListedIDs {
		listed = listed[:doctorListedIDs]
	}
	next := make([]string, 0, len(listed))
	for _, s := range listed {
		next = append(next, "crewship agent credential-readiness "+s)
	}
	return next
}

func (h *DoctorHandler) checkNetworkRequests(ctx context.Context, ws string) doctorCheck {
	c := doctorCheck{Scope: "workspace", Name: "network requests"}
	cutoff := tsformat.Format(h.now().Add(-doctorNetworkAge))
	qctx, cancel := withDeadline(ctx)
	defer cancel()
	rows, err := h.db.QueryContext(qctx, `SELECT c.slug, COUNT(*) FROM crew_network_requests r
		JOIN crews c ON c.id = r.crew_id AND c.workspace_id = ? AND c.deleted_at IS NULL
		WHERE r.state = 'pending_approval' AND r.created_at < ?
		GROUP BY c.slug ORDER BY c.slug`, ws, cutoff)
	if err != nil {
		c.Code, c.Status, c.Message = "NETWORK_REQUESTS_OK", doctorInfo, "network requests not read: "+err.Error()
		return c
	}
	defer rows.Close()
	total := 0
	var parts []string
	for rows.Next() {
		var slug string
		var n int
		if err := rows.Scan(&slug, &n); err != nil {
			break
		}
		total += n
		parts = append(parts, fmt.Sprintf("%s (%d)", slug, n))
		if len(c.Next) < doctorListedIDs {
			c.Next = append(c.Next, "crewship crew network requests "+slug)
		}
	}
	if total == 0 {
		c.Code, c.Status = "NETWORK_REQUESTS_OK", doctorPass
		c.Message = fmt.Sprintf("no network request has waited for approval longer than %d minutes", int(doctorNetworkAge.Minutes()))
		c.Next = nil
		return c
	}
	c.Code, c.Status = "NETWORK_REQUESTS_PENDING", doctorWarn
	c.Message = fmt.Sprintf("%d network request(s) have waited for approval longer than %d minutes; the agents asking cannot reach those hosts: %s",
		total, int(doctorNetworkAge.Minutes()), strings.Join(parts, ", "))
	return c
}

func (h *DoctorHandler) checkCrewContainers(ctx context.Context, ws string) doctorCheck {
	c := doctorCheck{Scope: "workspace", Name: "crew containers"}
	var lister provider.CrewContainerLister
	if h.crewLister != nil {
		lister = h.crewLister()
	}
	if lister == nil {
		c.Code, c.Status, c.Message = "CREW_CONTAINERS_NOT_PROBED", doctorInfo, "the container runtime does not list crew containers"
		return c
	}
	cctx, cancel := withDeadline(ctx)
	defer cancel()
	rows, err := h.db.QueryContext(cctx, `SELECT id, slug FROM crews
		WHERE workspace_id = ? AND deleted_at IS NULL ORDER BY slug LIMIT ?`, ws, doctorMaxCrews)
	if err != nil {
		c.Code, c.Status, c.Message = "CREW_CONTAINERS_NOT_PROBED", doctorInfo, "crews not read: "+err.Error()
		return c
	}
	type crewRef struct{ id, slug string }
	var crews []crewRef
	for rows.Next() {
		var cr crewRef
		if rows.Scan(&cr.id, &cr.slug) == nil {
			crews = append(crews, cr)
		}
	}
	rows.Close()

	var broken []string
	checked := 0
	for _, cr := range crews {
		if cctx.Err() != nil {
			break
		}
		containers, err := lister.ListCrewContainers(cctx, cr.id, cr.slug)
		if err != nil {
			continue
		}
		checked++
		for _, ct := range containers {
			if strings.EqualFold(ct.State, "error") {
				broken = append(broken, fmt.Sprintf("%s (%s)", cr.slug, ct.Kind))
			}
		}
	}
	if len(broken) == 0 {
		c.Code, c.Status = "CREW_CONTAINERS_OK", doctorPass
		c.Message = fmt.Sprintf("no container of the %d checked crew(s) is in an error state (a stopped crew is idle, not broken)", checked)
		return c
	}
	c.Code, c.Status = "CREW_CONTAINER_ERROR", doctorFail
	c.Message = fmt.Sprintf("%d crew container(s) are in an error state: %s", len(broken), strings.Join(broken, ", "))
	c.Next = []string{"crewship crew containers <crew> to see the container and its last error"}
	return c
}
