package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/componentcatalog"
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
	"WORK_OK", "WORK_NEEDS_RECONCILIATION", "WORK_LEASE_EXPIRED",
	"AGENT_STATE_OK", "AGENT_RUNNING_WITHOUT_WORK", "AGENT_ERROR",
	"MODEL_CREDENTIALS_OK", "MODEL_CREDENTIAL_MISSING",
	"NETWORK_REQUESTS_OK", "NETWORK_REQUESTS_PENDING",
	"CREW_CONTAINERS_OK", "CREW_CONTAINER_ERROR", "CREW_CONTAINERS_NOT_PROBED",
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
	resealCount func() int
	resealFor   func(workspaceID string) bool
	isInstance  func(r *http.Request) bool
	now         func() time.Time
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
)

func (h *DoctorHandler) Get(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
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
	out, _ := lookout.Redact(s)
	return out
}

func withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, doctorCheckDeadline)
}

// ─── instance checks ───────────────────────────────────────────────────

func (h *DoctorHandler) instanceChecks(ctx context.Context) []doctorCheck {
	checks := []doctorCheck{h.checkRuntime(ctx)}
	checks = append(checks, h.checkDataDisk(), h.checkImageDisk(ctx), h.checkCatalog())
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
	checks = append(checks, h.checkModelCredentials(r, ws))
	checks = append(checks, h.checkNetworkRequests(ctx, ws))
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
	ids, n, err := h.queryIDs(ctx, `SELECT id FROM work_items
		WHERE workspace_id = ? AND state = 'needs_reconciliation' ORDER BY updated_at`, ws)
	if err != nil {
		return []doctorCheck{{Code: "WORK_OK", Status: doctorInfo, Scope: "workspace", Name: "work ledger", Message: "work ledger not read: " + err.Error()}}
	}
	if n > 0 {
		out = append(out, doctorCheck{Code: "WORK_NEEDS_RECONCILIATION", Status: doctorWarn, Scope: "workspace", Name: "work ledger",
			Message: fmt.Sprintf("%d work item(s) lost their runtime (for example to a server restart) and hold their agent until someone resolves them", n),
			Next:    workGetNext(ids)})
	}
	cutoff := tsformat.Format(h.now().Add(-doctorLeaseGrace))
	ids, m, err := h.queryIDs(ctx, `SELECT w.id FROM work_items w
		WHERE w.workspace_id = ? AND w.state IN ('starting','running','waiting')
		  AND EXISTS (SELECT 1 FROM work_attempts a WHERE a.work_id = w.id AND a.ended_at IS NULL
		              AND a.lease_expires_at IS NOT NULL AND a.lease_expires_at < ?)
		ORDER BY w.updated_at`, ws, cutoff)
	if err == nil && m > 0 {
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
	slugs, n, err := h.queryIDs(ctx, `SELECT a.slug FROM agents a
		WHERE a.workspace_id = ? AND a.deleted_at IS NULL AND a.status = 'RUNNING'
		  AND NOT EXISTS (SELECT 1 FROM work_items w WHERE w.agent_id = a.id
		                  AND w.state IN ('queued','starting','running','waiting','retry_wait','needs_reconciliation'))
		ORDER BY a.slug`, ws)
	if err != nil {
		return []doctorCheck{{Code: "AGENT_STATE_OK", Status: doctorInfo, Scope: "workspace", Name: "agent states", Message: "agents not read: " + err.Error()}}
	}
	if n > 0 {
		next := make([]string, 0, len(slugs))
		for _, s := range slugs {
			next = append(next, "crewship agent get "+s)
		}
		out = append(out, doctorCheck{Code: "AGENT_RUNNING_WITHOUT_WORK", Status: doctorWarn, Scope: "workspace", Name: "agent states",
			Message: fmt.Sprintf("%d agent(s) show RUNNING but no work item is live for them: %s", n, strings.Join(slugs, ", ")),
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
			Message: "agent states agree with the work ledger"})
	}
	return out
}

func (h *DoctorHandler) checkModelCredentials(r *http.Request, ws string) doctorCheck {
	c := doctorCheck{Scope: "workspace", Name: "model credentials"}
	ctx, cancel := withDeadline(r.Context())
	defer cancel()
	rows, err := h.db.QueryContext(ctx, `SELECT id, slug FROM agents
		WHERE workspace_id = ? AND deleted_at IS NULL ORDER BY slug LIMIT ?`, ws, doctorMaxAgents)
	if err != nil {
		c.Code, c.Status, c.Message = "MODEL_CREDENTIALS_OK", doctorInfo, "agents not read: "+err.Error()
		return c
	}
	type agentRef struct{ id, slug string }
	var agents []agentRef
	for rows.Next() {
		var a agentRef
		if err := rows.Scan(&a.id, &a.slug); err != nil {
			rows.Close()
			c.Code, c.Status, c.Message = "MODEL_CREDENTIALS_OK", doctorInfo, "agents not read: "+err.Error()
			return c
		}
		agents = append(agents, a)
	}
	rows.Close()

	var missing []string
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
		if res.ModelCredential.State == "missing" {
			missing = append(missing, a.slug)
		}
	}
	if len(missing) == 0 {
		c.Code, c.Status = "MODEL_CREDENTIALS_OK", doctorPass
		c.Message = fmt.Sprintf("every checked agent (%d) receives a credential for its model", checked)
		if checked < len(agents) {
			c.Message += fmt.Sprintf("; %d not checked in time", len(agents)-checked)
		}
		return c
	}
	sort.Strings(missing)
	listed := missing
	if len(listed) > doctorListedIDs {
		listed = listed[:doctorListedIDs]
	}
	c.Code, c.Status = "MODEL_CREDENTIAL_MISSING", doctorFail
	c.Message = fmt.Sprintf("%d agent(s) receive no credential for their model, so their first model call fails: %s",
		len(missing), strings.Join(missing, ", "))
	for _, s := range listed {
		c.Next = append(c.Next, "crewship agent credential-readiness "+s)
	}
	return c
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
