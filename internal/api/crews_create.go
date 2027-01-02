package api

// Crew creation handler — large enough on its own to deserve a file.
// Owns createCrewRequest type. Extracted from crews.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/serviceconfig"
)

// workspaceAllowsPrivileged reports whether the workspace has opted into
// privileged container credentials (allow_privileged_credentials). This is the
// same flag #1032 uses to gate loading credentials into a privileged crew's
// sidecar; #1380 reuses it as the gate for accepting privileged:true in a
// crew's devcontainer_config. A missing workspace row is treated as "not
// allowed" (fail closed).
func (h *CrewHandler) workspaceAllowsPrivileged(ctx context.Context, workspaceID string) (bool, error) {
	var v int
	err := h.db.QueryRowContext(ctx,
		`SELECT COALESCE(allow_privileged_credentials, 0) FROM workspaces WHERE id = ?`,
		workspaceID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return v == 1, nil
}

// replyDevcontainerSecurityError maps a Config.ValidateSecurity failure to the
// right HTTP status: privileged-without-flag is an authorization failure (403);
// a disallowed capability or mount is a bad request (400).
func replyDevcontainerSecurityError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, devcontainer.ErrPrivilegedNotAllowed):
		replyError(w, http.StatusForbidden, err.Error())
	default:
		replyError(w, http.StatusBadRequest, "invalid devcontainer_config: "+err.Error())
	}
}

type createCrewRequest struct {
	Name                  string   `json:"name"`
	Slug                  string   `json:"slug"`
	Description           *string  `json:"description"`
	Color                 *string  `json:"color"`
	Icon                  *string  `json:"icon"`
	ContainerMemoryMB     *int     `json:"container_memory_mb"`
	ContainerCPUs         *float64 `json:"container_cpus"`
	ContainerTTLHours     *int     `json:"container_ttl_hours"`
	NetworkMode           *string  `json:"network_mode"`
	AllowedDomains        []string `json:"allowed_domains"`
	AllowPrivateEndpoints bool     `json:"allow_private_endpoints"`
	RuntimeImage          *string  `json:"runtime_image"`
	DevcontainerConfig    *string  `json:"devcontainer_config"`
	MiseConfig            *string  `json:"mise_config"`
	// ServicesJSON is an opaque JSON document describing sidecar
	// services (Redis, Postgres, MySQL, etc.) that the docker
	// provider should run alongside the agent container. Validated
	// by parseServicesJSON before storage; the docker provider
	// re-parses at EnsureCrewRuntime time so a schema bump never
	// silently corrupts a running crew.
	ServicesJSON *string `json:"services_json"`
}

func (h *CrewHandler) Create(w http.ResponseWriter, r *http.Request) {
	releaseImages := resourcelifecycle.Images(h.db).Use()
	defer releaseImages()

	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	if !canRole(role, "create") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	if h.license != nil {
		if err := h.license.CheckCrewLimit(r.Context(), h.db, workspaceID); err != nil {
			if license.IsLimitError(err) {
				replyError(w, http.StatusPaymentRequired, err.Error())
				return
			}
			replyInternalError(w, h.logger, "check crew limit", err)
			return
		}
	}

	var req createCrewRequest
	if err := readCrewConfigJSON(r, &req); err != nil {
		replyJSONBodyError(w, err, "Invalid JSON body")
		return
	}

	if req.Name == "" || len(req.Name) < 2 || len(req.Name) > 100 {
		replyError(w, http.StatusBadRequest, "name must be 2-100 characters")
		return
	}
	if req.Slug == "" || len(req.Slug) < 2 || len(req.Slug) > 50 {
		replyError(w, http.StatusBadRequest, "slug must be 2-50 characters")
		return
	}
	// V-17: Validate slug format to prevent injection via container names / file paths
	if !validSlugFormat(req.Slug) {
		replyError(w, http.StatusBadRequest, "slug must contain only lowercase letters, numbers, hyphens, and underscores")
		return
	}

	var existingID string
	err := h.db.QueryRowContext(r.Context(),
		"SELECT id FROM crews WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL", workspaceID, req.Slug).Scan(&existingID)
	if err == nil {
		replyError(w, http.StatusConflict, "Crew slug already taken in this workspace")
		return
	}
	if err != sql.ErrNoRows {
		replyInternalError(w, h.logger, "check crew slug", err)
		return
	}

	// Validate and prepare network policy fields.
	// Fail-safe default (Saltzer & Schroeder): NEW crews default to
	// 'restricted' with an empty allowlist, so an unconfigured crew reaches only
	// DefaultAllowedDomains (LLM/CLI providers) — the agent still works, but
	// arbitrary egress is denied by default instead of allowed. Existing crews
	// keep whatever the v18 migration set (grandfathered 'free'); callers opt
	// back into 'free' explicitly per crew.
	networkMode := database.DefaultCrewNetworkMode
	var allowedDomainsDB *string
	if req.NetworkMode != nil && *req.NetworkMode != "" {
		mode := strings.ToLower(*req.NetworkMode)
		if mode != "free" && mode != "restricted" {
			replyError(w, http.StatusBadRequest, "network_mode must be 'free' or 'restricted'")
			return
		}
		networkMode = mode
	}
	// Only persist allowed_domains when mode is restricted;
	// free mode ignores any supplied domains to avoid hidden DB state.
	var allowedDomainsOut []string
	if networkMode == "restricted" && len(req.AllowedDomains) > 0 {
		normalized := make([]string, 0, len(req.AllowedDomains))
		for _, d := range req.AllowedDomains {
			h := normalizeDomain(d)
			if h == "" {
				replyError(w, http.StatusBadRequest, fmt.Sprintf("invalid domain: %q", d))
				return
			}
			normalized = append(normalized, h)
		}
		domainsJSON, err := json.Marshal(normalized)
		if err != nil {
			replyInternalError(w, h.logger, "marshal allowed_domains", err)
			return
		}
		s := string(domainsJSON)
		allowedDomainsDB = &s
		allowedDomainsOut = normalized
	} else {
		allowedDomainsOut = []string{}
	}

	// Validate devcontainer_config and mise_config size and syntax.
	if req.DevcontainerConfig != nil && len(*req.DevcontainerConfig) > 102400 {
		replyError(w, http.StatusBadRequest, "devcontainer_config exceeds 100KB limit")
		return
	}
	if req.DevcontainerConfig != nil && *req.DevcontainerConfig != "" {
		cfg, err := devcontainer.ParseBytes([]byte(*req.DevcontainerConfig))
		if err != nil {
			replyError(w, http.StatusBadRequest, "invalid devcontainer_config: "+err.Error())
			return
		}
		// #1380: enforce the structured container-privilege controls
		// server-side. The Security-tab UI writes top-level privileged /
		// capAdd / mounts keys; without this gate they'd be stored (or, on
		// the auto-inject path, parsed-and-discarded) with zero validation.
		allowPriv, err := h.workspaceAllowsPrivileged(r.Context(), workspaceID)
		if err != nil {
			replyInternalError(w, h.logger, "check workspace privileged flag", err)
			return
		}
		if verr := cfg.ValidateSecurity(allowPriv); verr != nil {
			replyDevcontainerSecurityError(w, verr)
			return
		}
		if !canSetCrewEscalation(r, h.db, "", *req.DevcontainerConfig) {
			replyError(w, http.StatusForbidden, "Only the workspace owner or an instance administrator can add privileged mode, capabilities or mounts to a crew")
			return
		}
		// The runtime always runs as UID 1001, so the image must have an
		// `agent` account at 1001: inject common-utils when it is absent,
		// fill its missing account options, and refuse a declaration that
		// would create the account under another name or UID (see
		// NormalizeAgentUser). Crew update and both apply planners store
		// and compare the same form, so re-applying the manifest that
		// created the crew plans no update (#5337).
		normalised, nerr := devcontainer.NormalizeAgentUserJSON(*req.DevcontainerConfig)
		if nerr != nil {
			replyError(w, http.StatusBadRequest, "invalid devcontainer_config: "+nerr.Error())
			return
		}
		// The limit applies to what is stored: the injected account must
		// not push a config past it, or sending the stored config back
		// unchanged would be refused.
		if len(normalised) > 102400 {
			replyError(w, http.StatusBadRequest, "devcontainer_config exceeds 100KB limit")
			return
		}
		req.DevcontainerConfig = &normalised
	}
	if req.MiseConfig != nil && *req.MiseConfig != "" {
		if err := devcontainer.ValidateMiseConfigInput(*req.MiseConfig); err != nil {
			replyError(w, http.StatusBadRequest, "invalid mise_config: "+err.Error())
			return
		}
	}
	// Services JSON is validated structurally (per-service shape +
	// closed set of well-known keys) so a malformed body can't
	// reach the docker provider. Size cap is 64 KB — generous for
	// a couple dozen sidecars, tight enough that an attacker can't
	// stuff arbitrary content past JSON parsing.
	if req.ServicesJSON != nil && *req.ServicesJSON != "" {
		if len(*req.ServicesJSON) > 64*1024 {
			replyError(w, http.StatusBadRequest, "services_json exceeds 64KB limit")
			return
		}
		if err := validateServicesJSON(*req.ServicesJSON); err != nil {
			replyError(w, http.StatusBadRequest, "invalid services_json: "+err.Error())
			return
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	crewID := generateCUID()

	if err := validateCrewContainerResources(req.ContainerMemoryMB, req.ContainerCPUs); err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	memoryMB := defaultCrewContainerMemoryMB
	if req.ContainerMemoryMB != nil {
		memoryMB = resolveCrewContainerMemoryMB(*req.ContainerMemoryMB)
	}
	cpus := defaultCrewContainerCPUs
	if req.ContainerCPUs != nil {
		cpus = resolveCrewContainerCPUs(*req.ContainerCPUs)
	}
	// #1662: this was `> 0`, so an explicit 0 was dropped and the row went in
	// NULL. That was harmless while NULL and 0 both meant "never stop"; now
	// that NULL means "use the server default", dropping the 0 would hand an
	// operator who asked for never-stop a four-hour auto-stop instead. Store
	// what was asked for, and reject the negative Update has always rejected
	// — the same body used to mean different things on POST and PATCH.
	if req.ContainerTTLHours != nil && *req.ContainerTTLHours < 0 {
		replyError(w, http.StatusBadRequest, "container_ttl_hours cannot be negative")
		return
	}
	ttlHours := req.ContainerTTLHours

	// Fail-fast: catch typos like "debian:bogus" before the crew is persisted.
	// Matches the validation performed on PATCH in Update.
	if req.RuntimeImage != nil && *req.RuntimeImage != "" {
		if err := devcontainer.ValidateImageExists(r.Context(), *req.RuntimeImage); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "invalid runtime_image: " + err.Error(),
			})
			return
		}
	}

	allowPrivateEndpoints := 0
	if req.AllowPrivateEndpoints {
		// #974 S4: private-endpoint egress is an ADMIN-tier ("manage") capability
		// — crews_update.go gates flipping this flag at manage. Create is only
		// gated at "create" (MANAGER+), so without this per-field check a MANAGER
		// could self-grant private egress (reach RFC1918/host services) by
		// setting the flag at create time. Mirror the update-side gate.
		if !canRole(role, "manage") {
			replyError(w, http.StatusForbidden, "allow_private_endpoints requires ADMIN")
			return
		}
		allowPrivateEndpoints = 1
	}
	storedServices := req.ServicesJSON
	if storedServices != nil {
		sealed, sealErr := serviceconfig.Seal(*storedServices)
		if sealErr != nil {
			replyInternalError(w, h.logger, "protect service configuration", sealErr)
			return
		}
		storedServices = &sealed
	}
	if err := preserveConfiguredImageReferences(r.Context(), h.db, req.RuntimeImage, req.DevcontainerConfig, req.ServicesJSON); err != nil {
		replyError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin crew creation", err)
		return
	}
	defer tx.Rollback()
	// Clean up soft-deleted crews: cascade-delete their missions. This used to be
	// load-bearing for identifier space — missions are UNIQUE(workspace_id,
	// identifier) since #1733, and the new crew's issue_counters row started at
	// 1, so a soft-deleted crew's leftover "ENG-5" blocked the new crew's
	// "ENG-5". Since #1797 the counter is keyed on (workspace_id, prefix) and is
	// not deleted with the crew, so the new crew picks the sequence up where the
	// old one left it and cannot land on a leftover. The delete stays because a
	// deleted crew's issues should not show up in the workspace's lists.
	// Only this workspace's rows are touched, and only this workspace's ever
	// mattered. Match by exact slug OR the exact name a previous re-create gave
	// it, "{slug}_deleted_{its own id}". Not LIKE: "_" is a wildcard there, so
	// "ops" would also match another deleted crew such as "ops-deleted-x".
	//
	// A failed step fails the request: SQLite undoes only the failing
	// statement, so carrying on would commit a half-applied cascade.
	if err := releaseIssueExecutionRefsTx(r.Context(), tx,
		`SELECT id FROM missions WHERE crew_id IN
			(SELECT id FROM crews WHERE workspace_id = ? AND deleted_at IS NOT NULL
			 AND (slug = ? OR slug = ? || '_deleted_' || id))`,
		workspaceID, req.Slug, req.Slug); err != nil {
		replyInternalError(w, h.logger, "release old crew issue execution pointers", err)
		return
	}
	if _, err := tx.ExecContext(r.Context(),
		`DELETE FROM mission_tasks WHERE mission_id IN
			(SELECT id FROM missions WHERE crew_id IN
				(SELECT id FROM crews WHERE workspace_id = ? AND deleted_at IS NOT NULL
				 AND (slug = ? OR slug = ? || '_deleted_' || id)))`,
		workspaceID, req.Slug, req.Slug); err != nil {
		replyInternalError(w, h.logger, "cascade delete mission_tasks for old crew", err)
		return
	}
	if _, err := tx.ExecContext(r.Context(),
		`DELETE FROM missions WHERE crew_id IN
			(SELECT id FROM crews WHERE workspace_id = ? AND deleted_at IS NOT NULL
			 AND (slug = ? OR slug = ? || '_deleted_' || id))`,
		workspaceID, req.Slug, req.Slug); err != nil {
		replyInternalError(w, h.logger, "cascade delete missions for old crew", err)
		return
	}
	// Free slug from soft-deleted crews so the UNIQUE constraint doesn't block re-creation.
	if _, err := tx.ExecContext(r.Context(),
		"UPDATE crews SET slug = slug || '_deleted_' || id WHERE workspace_id = ? AND slug = ? AND deleted_at IS NOT NULL",
		workspaceID, req.Slug); err != nil {
		h.logger.Warn("free deleted crew slug", "slug", req.Slug, "error", err)
	}

	_, err = tx.ExecContext(r.Context(),
		`INSERT INTO crews (id, workspace_id, name, slug, description, color, icon, container_memory_mb, container_cpus, container_ttl_hours, network_mode, allowed_domains, allow_private_endpoints, runtime_image, devcontainer_config, mise_config, services_json, issue_prefix, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		crewID, workspaceID, req.Name, req.Slug, req.Description, req.Color, req.Icon, memoryMB, cpus, ttlHours, networkMode, allowedDomainsDB, allowPrivateEndpoints, req.RuntimeImage, req.DevcontainerConfig, req.MiseConfig, storedServices, newCrewIssuePrefix(req.Slug), now, now)
	if err != nil {
		// The slug pre-check runs before this transaction; a concurrent
		// create with the same slug loses here.
		if isUniqueViolationOn(err, "crews.workspace_id", "crews.slug") {
			replyError(w, http.StatusConflict, "Crew slug already taken in this workspace")
			return
		}
		replyInternalError(w, h.logger, "insert crew", err)
		return
	}
	if req.ServicesJSON != nil {
		services, err := serviceDefinitions(*req.ServicesJSON)
		if err != nil {
			replyInternalError(w, h.logger, "read validated services", err)
			return
		}
		if len(services) > 0 && !h.requireServiceNetworkAuthority(w, r, tx, crewID, "", req.Slug) {
			return
		}
	}
	scope := networkExpansion(database.DefaultCrewNetworkMode, nil, networkMode, allowedDomainsOut)
	if req.AllowPrivateEndpoints {
		scope = networkBroadAccess
	}
	if scope != networkUnchangedOrNarrower {
		if !h.requireNetworkExpansion(w, r, tx, crewID, scope) {
			return
		}
	}
	if u := UserFromContext(r.Context()); u != nil {
		if err := addCrewCreatorTx(r.Context(), tx, workspaceID, crewID, u.ID, now); err != nil {
			replyInternalError(w, h.logger, "create crew", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit crew creation", err)
		return
	}

	auditFromRequest(r, h.db, "crew.create", "CREW", crewID, map[string]interface{}{
		"name": req.Name, "slug": req.Slug, "network_mode": networkMode,
	})

	// #1638: an undersized crew is created, not refused — but the operator is
	// told, on the response to the request that made it. Logged too, because
	// the consequence (an OOM-killed agent, exit 137) surfaces far from here
	// and the log is where someone debugging a failing run will be looking.
	advisories := crewSizingAdvisories(r.Context(), h.db, memoryMB, cpus)
	for _, a := range advisories {
		h.logger.Warn("crew sized below the usable floor", "crew_id", crewID, "slug", req.Slug, "advisory", a)
	}

	created := crewResponse{
		ID:                    crewID,
		WorkspaceID:           workspaceID,
		Name:                  req.Name,
		Slug:                  req.Slug,
		Description:           req.Description,
		Color:                 req.Color,
		Icon:                  req.Icon,
		ContainerMemoryMB:     memoryMB,
		ContainerCPUs:         cpus,
		ContainerTTLHours:     ttlHours,
		NetworkMode:           networkMode,
		AllowedDomains:        allowedDomainsOut,
		AllowPrivateEndpoints: req.AllowPrivateEndpoints,
		RuntimeImage:          req.RuntimeImage,
		storedDevcontainer:    req.DevcontainerConfig,
		storedMise:            req.MiseConfig,
		ServicesJSON:          (*publicServiceConfig)(req.ServicesJSON),
		CreatedAt:             now,
		UpdatedAt:             now,
	}
	// Setting `--network-mode restricted` on an instance that cannot apply it
	// is answered here, on the request that set it, rather than only on a
	// later GET the operator may never make.
	h.annotateEgressEnforcement(&created)
	if adv := h.egressEnforcementAdvisory(&created); adv != "" {
		h.logger.Warn("crew egress mode is not enforced by this instance's provider",
			"crew_id", crewID, "slug", req.Slug, "network_mode", networkMode)
		advisories = append(advisories, adv)
	}

	// A MANAGER may create a crew but not change it afterwards, so the answer
	// follows the same rule as every later read.
	visible, err := mayReadCrewSetup(r.Context(), h.db, r, crewID)
	if err != nil {
		h.logger.Warn("read crew Manage grant", "crew_id", crewID, "error", err)
	}
	created.showEnvironment(visible)
	writeJSON(w, http.StatusCreated, crewResponseWithAdvisories{
		crewResponse: created,
		Warnings:     advisories,
	})

	h.broadcastCrewEvent("crew.created", workspaceID, map[string]string{
		"id": crewID, "name": req.Name, "slug": req.Slug,
	})

	// Proactively build the devcontainer image now (background) so the crew is
	// runnable the moment it's created — no manual "Build now" step.
	h.maybeAutoProvision(crewID, workspaceID, derefStr(req.DevcontainerConfig), derefStr(req.MiseConfig))
}

// Get returns a single crew by ID with full details.
// GET /api/v1/crews/{crewId}
