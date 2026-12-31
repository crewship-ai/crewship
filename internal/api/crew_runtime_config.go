package api

// Crew runtime-config resolution + the dispatch-time provisioning gate.
//
// Background: chat-driven runs (internal/chatbridge) resolve a crew's FULL
// runtime config — cached (provisioned) image, containerEnv, mounts, caps,
// resource limits — and start the container from the provisioned image that
// has the agent CLI (`claude`) and every provisioned tool baked in. The
// mission/assignment dispatch path historically did NOT: it called the bare
// GetOrCreateContainer({slug, id}) which falls back to the runtime base image.
// On a cold crew (freshly seeded, never provisioned, or with a pruned cache
// tag) that base image has no `claude`, so the agent exec died with exit 127
// ("stdbuf: failed to run command 'claude': No such file or directory").
//
// This file gives the dispatch path the same two guarantees chatbridge has:
//  1. EnsureProvisioned — block until the devcontainer image is built+present,
//     triggering a build (and the provision.* WS events the toolbar renders)
//     when needed.
//  2. buildCrewRuntimeConfig — assemble the provider.CrewConfig from the crew's
//     DB row so the container is created from the PROVISIONED image.
//
// buildCrewRuntimeConfig is now also the DB-backed crewstart.Completer
// (CrewConfigCompleter below), i.e. the answer every caller that holds only a
// crew id gets for "what does this crew's container look like?". The chat path
// keeps its own resolver because it runs off the agent-resolve IPC response and
// has no DB handle; the two agree field for field, and what they produce is
// merged rather than chosen between (internal/crewstart.mergeConfig).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/crewship-ai/crewship/internal/crewstart"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/servicelifecycle"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// crewNeedsProvision mirrors chatbridge.devcontainerNeedsProvision: a crew
// needs a provisioned (cached) image when it declares a mise toolset, or a
// devcontainer config that installs image customizations. Configs that are
// no-ops at provision time (e.g. only containerEnv) launch straight from the
// runtime image, so they never block dispatch on a build.
func crewNeedsProvision(devcontainerCfgJSON, miseJSON string) bool {
	if strings.TrimSpace(miseJSON) != "" {
		return true
	}
	if strings.TrimSpace(devcontainerCfgJSON) == "" {
		return false
	}
	cfg, err := devcontainer.ParseBytes([]byte(devcontainerCfgJSON))
	if err != nil {
		// Unparseable config can't be provisioned either — don't block the
		// crew on something we can't act on.
		return false
	}
	return cfg.NeedsProvision()
}

// BuildCrewRuntimeConfig resolves a crew's full PROVISIONED container config
// (cached image, mounts, caps, env, resource limits, declared sidecar services)
// by crew id — exported so the pipeline script-step runner (wired in
// cmd/crewship, which can import this package without the internal/pipeline →
// internal/api import cycle) can start a crew from the provisioned image rather
// than the bare base. A cold crew launched from base lacks the interpreters a
// script step needs.
//
// workspaceID scopes the lookup; pass "" to resolve by the (globally unique)
// crew id alone, which is what CrewConfigCompleter does — the container config
// it hands to crewstart carries a crew id and nothing else to scope by, and the
// caller has already decided this crew may be started.
func BuildCrewRuntimeConfig(ctx context.Context, db *sql.DB, crewID, workspaceID string) (provider.CrewConfig, error) {
	return buildCrewRuntimeConfig(ctx, db, crewID, workspaceID)
}

func buildCrewRuntimeConfig(ctx context.Context, db *sql.DB, crewID, workspaceID string) (provider.CrewConfig, error) {
	var (
		slug                       string
		networkMode, allowedDomain sql.NullString
		memoryMB, ttlHours         sql.NullInt64
		cpus                       sql.NullFloat64
		runtimeImage, cachedImage  sql.NullString
		cachedRequirements         sql.NullString
		devcontainerCfg            sql.NullString
		servicesJSON               sql.NullString
		allowPrivateEndpoints      sql.NullBool
		privilegedAllowed          bool
	)
	err := db.QueryRowContext(ctx, `
		SELECT slug, network_mode, COALESCE(network_runtime_domains, allowed_domains), allow_private_endpoints,
		       container_memory_mb, container_cpus, container_ttl_hours,
		       runtime_image, cached_image, cached_requirements,
		       devcontainer_config, services_json,
		       COALESCE((SELECT allow_privileged_credentials FROM workspaces w WHERE w.id = crews.workspace_id AND w.deleted_at IS NULL), 0)
		FROM crews
		WHERE id = ? AND (? = '' OR workspace_id = ?) AND deleted_at IS NULL`,
		crewID, workspaceID, workspaceID,
	).Scan(&slug, &networkMode, &allowedDomain, &allowPrivateEndpoints,
		&memoryMB, &cpus, &ttlHours,
		&runtimeImage, &cachedImage, &cachedRequirements,
		&devcontainerCfg, &servicesJSON, &privilegedAllowed)
	if err != nil {
		return provider.CrewConfig{}, fmt.Errorf("load crew runtime config: %w", err)
	}

	// This is the config that actually starts the container: a NULL/empty
	// column (the four INSERT sites that omit devcontainer_config, plus any
	// crew explicitly cleared) must resolve to the same default that
	// EnsureProvisioned below provisions against, or a "defaulted" crew would
	// build the right image but run a container assembled as if it had none.
	effectiveDevcontainerCfg := database.EffectiveCrewDevcontainerConfig(devcontainerCfg.String, devcontainerCfg.Valid)

	cfg := provider.CrewConfig{
		ID:   crewID,
		Slug: slug,
		// #1643: this read the raw columns, so a row still holding the
		// "use the server default" sentinel — 0, as `PATCH /crews/{id}`
		// wrote it before #1641 resolved it — arrived here as 0 and hit the
		// docker provider's own `<= 0` fallback of 8192: twice the 4096 the
		// create path, the schema DEFAULT and the docs all promise.
		//
		// The backfill migration clears the rows that exist. This clears the
		// ones that arrive later: a restore re-inserts the source bundle's
		// rows verbatim and file migrations carry no restore-backfill hook,
		// so a bundle from before the fix puts the 0s straight back. Same
		// argument, same shape, and the same three lines down as the TTL
		// resolution #1662 added for exactly this reason.
		MemoryMB:    resolveCrewContainerMemoryMB(int(memoryMB.Int64)),
		CPUs:        resolveCrewContainerCPUs(cpus.Float64),
		NetworkMode: networkMode.String,
		// #961: carried so an agent-less crew start (routine `script` steps,
		// via Orchestrator.EnsureCrewSidecar) gives the sidecar the crew's REAL
		// egress policy rather than a silently narrower one.
		AllowPrivateEndpoints: allowPrivateEndpoints.Bool,
		// #1662: this read the raw column, so a NULL arrived as 0 — which the
		// reaper reads as "never stop". It is the field the two wake paths
		// that never reach RunAgent (script steps, prewarm) use to register a
		// TTL, so handing them a 0 registered never-stop for exactly the
		// crews nobody had ever configured.
		TTLHours:    resolveCrewContainerTTLHours(nullIntPtr(ttlHours)),
		Image:       runtimeImage.String,
		CachedImage: cachedImage.String,
	}
	if allowedDomain.Valid && allowedDomain.String != "" {
		var domains []string
		if json.Unmarshal([]byte(allowedDomain.String), &domains) == nil {
			cfg.AllowedDomains = domains
		}
	}

	// containerEnv merge precedence (matches chatbridge): feature-aggregated
	// containerEnv from cached_requirements first, then the crew's own
	// devcontainer.json containerEnv overrides.
	merged := map[string]string{}
	var reqs *devcontainer.AggregatedRequirements
	if cachedRequirements.Valid && cachedRequirements.String != "" {
		var r devcontainer.AggregatedRequirements
		if json.Unmarshal([]byte(cachedRequirements.String), &r) == nil {
			reqs = &r
			for k, v := range r.ContainerEnv {
				merged[k] = v
			}
		}
	}
	if effectiveDevcontainerCfg != "" {
		var dc struct {
			ContainerEnv map[string]string `json:"containerEnv"`
		}
		if json.Unmarshal([]byte(effectiveDevcontainerCfg), &dc) == nil {
			for k, v := range dc.ContainerEnv {
				merged[k] = v
			}
		}
	}
	if len(merged) > 0 {
		cfg.ContainerEnv = merged
	}

	// The top-level privilege controls (privileged, capAdd, mounts) live in
	// devcontainer_config, not in cached_requirements. The chat resolver has
	// always folded them in; without the same step here, a routine script
	// step or `crew start` created the crew's container without the mounts
	// and privilege its owner configured, and a chat later found a container
	// built to a different spec.
	reqs = devcontainer.MergeConfigSecurity(reqs, effectiveDevcontainerCfg)

	if reqs != nil {
		cfg.LoginPath = reqs.LoginPath
		cfg.Privileged = reqs.Privileged
		cfg.PrivilegedAllowed = privilegedAllowed
		// reqs.Init is deliberately NOT plumbed (#1636). The docker provider
		// sets HostConfig.Init unconditionally for every crew container
		// (#1630) because PID 1 is `exec sleep infinity`, which never calls
		// wait(), and the sidecar is always an orphan reparented onto it —
		// so an "init: false" would restore a monotonic zombie leak ending in
		// `fork: Resource temporarily unavailable`, and an "init: true" is
		// redundant. Carrying the value here made `crewship crew config
		// <crew> --init` look like a working switch: the row changed and the
		// runtime ignored it. The flag is now a warned no-op
		// (cmd/crewship/cmd_crew_config.go) and the requirement stops here.
		// AggregatedRequirements.Init is still read by isEmptyRequirements
		// (crew_provisioning_jobs.go), which is why the field itself stays.
		cfg.CapAdd = append(cfg.CapAdd, reqs.CapAdd...)
		cfg.SecurityOpt = append(cfg.SecurityOpt, reqs.SecurityOpt...)
		for _, m := range reqs.Mounts {
			cfg.ExtraMounts = append(cfg.ExtraMounts, provider.CrewMount{
				Source:     devcontainer.ExpandVars(m.Source, crewID),
				Target:     devcontainer.ExpandVars(m.Target, crewID),
				Type:       m.Type,
				ReadOnly:   m.ReadOnly,
				Configured: m.Configured,
			})
		}
		cfg.PostStartCommands = append(cfg.PostStartCommands, reqs.PostStartCommands...)
	}

	// The crew's declared sidecars (#1708). This used to be resolved only by
	// the chat resolver, which is why a crew with `services: [redis]` ran
	// database-less on every headless path — the dispatch path assembled a
	// config with an empty Services and the sidecars were never asked for.
	// Decoding here puts them on the config every caller passes to
	// crewstart.Starter.Start, which is what starts them.
	//
	// A malformed services_json is NOT fatal, and this is where that has to be
	// true rather than merely stated: the crew loses its sidecars and keeps
	// everything else. The returned config is COMPLETE — image, env, mounts,
	// caps, limits — and the error only reports what could not be added.
	//
	// It was a bare `return cfg, err` for one commit, and that was enough to
	// reinstate #1717 through the back door: CompleteCrewConfig propagated the
	// error, crewstart discarded the whole completion, and a crew with a stale
	// services column started from the default runtime image. A stale column may
	// cost a crew its databases; it must never cost it its toolchain.
	if strings.TrimSpace(servicesJSON.String) != "" {
		// A failed credential read leaves the crew WITHOUT sidecars rather than
		// with sidecars missing their secrets: postgres started without its
		// password exits on boot, and half a secret in a container's
		// environment is worse than none because the container comes up and
		// then misbehaves.
		envLookup, lookupErr := crewServiceEnvLookup(ctx, db, crewID, servicesJSON.String)
		if lookupErr != nil {
			return cfg, fmt.Errorf("%w: crew %s: env_refs: %w", ErrCrewServicesUnresolved, crewID, lookupErr)
		}
		svcs, sErr := crewstart.DecodeServices(servicesJSON.String, envLookup)
		if sErr != nil {
			return cfg, fmt.Errorf("%w: crew %s: %w", ErrCrewServicesUnresolved, crewID, sErr)
		}
		cfg.Services = svcs
	}

	return cfg, nil
}

// ErrCrewServicesUnresolved reports that a crew's runtime config was resolved
// EXCEPT for its sidecar services — the services_json column could not be
// decoded. It is a partial success, not a failure: callers get a usable config
// alongside it and are expected to start the crew without its sidecars, which
// is what the chat path has always done with the same column. It is a
// crewstart.PartialConfigError so a start after the image gate still proceeds
// on it, while any other completion failure refuses that start.
var ErrCrewServicesUnresolved error = crewstart.PartialConfigError("crew sidecar services unresolved")

// CrewConfigCompleter is the DB-backed crewstart.Completer: it answers "what
// does this crew's container actually look like?" for the callers that hold
// only a crew id — the web terminal, the container-start and agent-start
// routes, the orchestrator's crew warmers.
//
// Those callers passed provider.CrewConfig{ID, Slug} and nothing else, so the
// docker provider fell back to the global default runtime image and the crew
// came up as bare debian with none of its provisioned toolchain (#1717), and
// with none of its declared sidecars (#1708).
type CrewConfigCompleter struct {
	db *sql.DB
}

// NewCrewConfigCompleter returns a completer reading from db. A nil db yields a
// completer that adds nothing (dev / no-DB), never an error.
func NewCrewConfigCompleter(db *sql.DB) *CrewConfigCompleter {
	return &CrewConfigCompleter{db: db}
}

// CompleteCrewConfig implements crewstart.Completer.
//
// A crew id with no row is NOT an error: the scheduler starts a synthetic
// "scheduler-<workspace>" crew that has never existed in the crews table, and
// that path must keep working exactly as it does today.
func (c *CrewConfigCompleter) CompleteCrewConfig(ctx context.Context, cfg provider.CrewConfig) (provider.CrewConfig, error) {
	if c == nil || c.db == nil || cfg.ID == "" {
		return cfg, nil
	}
	resolved, err := buildCrewRuntimeConfig(ctx, c.db, cfg.ID, "")
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return cfg, nil
		}
		// RESOLVED, not cfg: buildCrewRuntimeConfig returns a usable config
		// alongside a partial-failure error (ErrCrewServicesUnresolved), and
		// handing back the caller's bare {ID, Slug} instead would throw away a
		// crew's image, mounts and limits over an undecodable services column.
		// crewstart merges what it is given and logs the error either way.
		return resolved, err
	}
	return resolved, nil
}

// crewServiceEnvLookup resolves a sidecar's `env_refs` entries to plaintext
// credential values from the crew's whole delivery set — bindings (scope CREW
// and WORKSPACE) and the legacy credential_crews link, per
// credential_delivery_crew.go.
//
// It read credential_crews ALONE for one commit, which is not the same thing as
// "crew scope": credential_bindings is the supported model, so a crew whose
// POSTGRES_PASSWORD comes from a CREW-scoped binding got no password at all,
// postgres exited on boot, and — because a failed sidecar now fails the start —
// a scheduled routine that used to run went from "no sidecars" to "does not
// run".
//
// Crew scope is also the only stable one: a sidecar's environment feeds the
// docker provider's spec hash, so resolving refs against whichever agent
// happened to trigger the start would give the same crew a different postgres
// container per agent, and recreate it (dropping connections) every time the
// trigger changed.
//
// Auto-managed sidecar credentials do not come through here at all - they are
// generated at manifest-apply time and stored as literal env in services_json
// (internal/manifest/auto_managed.go), which is why a `services:` block works
// out of the box with no vault lookup.
//
// A read failure is returned, not swallowed: the caller folds it into
// ErrCrewServicesUnresolved, so the crew starts with its image and its limits
// and without the sidecars whose secrets could not be read.
//
// Only the env_refs servicesJSON names are decided and decrypted (security
// review 5, finding 3). A services_json that does not decode references
// nothing here; decoding it again reports the error.
func crewServiceEnvLookup(ctx context.Context, db *sql.DB, crewID, servicesJSON string) (func(string) string, error) {
	values, err := loadCrewDeliveredEnv(ctx, db, crewID, serviceEnvRefs(servicesJSON))
	if err != nil {
		return nil, err
	}
	return func(envVar string) string { return values[envVar] }, nil
}

// serviceEnvRefs is the set of env_refs the services in servicesJSON name;
// empty when it does not decode.
func serviceEnvRefs(servicesJSON string) map[string]bool {
	refs := map[string]bool{}
	if _, err := crewstart.DecodeServices(servicesJSON, func(ref string) string {
		refs[ref] = true
		return ""
	}); err != nil {
		return nil
	}
	return refs
}

// errCrewServiceEnvUnreadable reports that the crew's delivery set could not
// be read, as opposed to a services_json that does not decode.
var errCrewServiceEnvUnreadable = errors.New("crew service env unreadable")

// crewServiceEnvForRefs is crewServiceEnvLookup narrowed to the env_refs the
// crew's services_json actually names: env-var name → value, for the start
// paths that receive the crew's config over the internal resolve (chat,
// webhook, routine agent step, mooring). Every value comes from the crew's
// delivery set, decided as crew_service by loadCrewDeliveredEnv, so those
// paths start the same services with the same env as the DB-side ones.
func crewServiceEnvForRefs(ctx context.Context, db *sql.DB, crewID, servicesJSON string) (map[string]string, error) {
	lookup, err := crewServiceEnvLookup(ctx, db, crewID, servicesJSON)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errCrewServiceEnvUnreadable, err)
	}
	out := map[string]string{}
	_, err = crewstart.DecodeServices(servicesJSON, func(ref string) string {
		v := lookup(ref)
		if v != "" {
			out[ref] = v
		}
		return v
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// EnsureProvisioned blocks until the crew's devcontainer image is built and
// present on the local Docker daemon, triggering a provisioning job if needed.
// It is the dispatch-time guarantee that the crew container can be created from
// a provisioned image (with the agent CLI + tools) rather than the bare runtime
// image — so a cold crew "just works" instead of failing the run with exit 127.
//
// Behaviour:
//   - crew needs no provisioning (no features/mise/postCreate) → nil immediately.
//   - cached image already present locally → nil immediately.
//   - otherwise → EnqueueForCrew (which broadcasts the provision.* events the
//     toolbar popover renders) and wait until the job reaches completed/failed,
//     or until ctx is cancelled / timeout elapses.
//
// timeout <= 0 applies a 15-minute default (a large base image like
// universal:2 plus features can take many minutes on a cold daemon). Returns a
// descriptive error on build failure/timeout so the caller can surface
// "preparing the crew container failed: …" instead of a cryptic 127.
func (h *ProvisioningHandler) EnsureProvisioned(ctx context.Context, crewID, workspaceID string, timeout time.Duration) error {
	if h == nil || h.provisioner == nil {
		// Provisioning disabled (no Docker client) — nothing to ensure; the
		// run path will start from whatever image it can.
		return nil
	}
	h.yieldRefresh(crewID)

	var selected string
	if err := h.db.QueryRowContext(ctx, `SELECT COALESCE(cached_image,'') FROM crews WHERE id=? AND (?='' OR workspace_id=?) AND deleted_at IS NULL`, crewID, workspaceID, workspaceID).Scan(&selected); err != nil {
		return err
	}
	if _, err := resourcelifecycle.Images(h.db).Preserve(ctx, []resourcelifecycle.ImageReference{{Ref: selected, Required: selected != ""}}); err != nil {
		return err
	}

	// One truth for "can this crew's image run its agents": the EFFECTIVE
	// config (a NULL column defaults to an image with the agent CLI — the
	// defect this chokepoint was first written for), the cached image
	// present locally, and the image verified for every live agent's
	// adapter CLI (agents_adapter_rebuild.go). An agent added by any path
	// after the last build is caught here, before it is dispatched.
	result, err := h.provisionIfNeeded(ctx, crewID, workspaceID)
	if err != nil || result == nil {
		return err
	}
	return h.waitForProvisionJob(ctx, result, workspaceID, timeout)
}

func (h *ProvisioningHandler) provisionIfNeeded(ctx context.Context, crewID, workspaceID string) (*ProvisionJob, error) {
	needsBuild, ready, reason, err := crewImageReady(ctx, h.db, crewID, workspaceID, func(img string) bool {
		return h.imagePresentLocally(ctx, img)
	})
	if err != nil {
		return nil, err
	}
	if !needsBuild || ready {
		return nil, nil
	}
	h.logger.Info("crew image not ready for dispatch; provisioning", "crew_id", crewID, "reason", reason)

	// EnqueueForCrew returns AlreadyRunning (nil error) when a build is already
	// in flight — we still want to wait for it below. A non-nil error means we
	// cannot prepare the container at all (rate limit, no devcontainer, etc.).
	result, err := h.EnqueueForCrew(ctx, crewID, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("trigger provisioning: %w", err)
	}

	return result.job, nil
}

// Wait only on a job admitted for this caller. A newer background build can
// withdraw until EnqueueForCrew promotes it to a requested build.
func (h *ProvisioningHandler) waitForProvisionJob(ctx context.Context, job *ProvisionJob, workspaceID string, timeout time.Duration) error {
	crewID := job.CrewID
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	waitErr := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if waitCtx.Err() != nil {
			return fmt.Errorf("provisioning crew %s did not finish within %s", crewID, timeout)
		}
		return nil
	}
	for {
		if err := waitErr(); err != nil {
			return err
		}
		h.mu.Lock()
		switch job.Status {
		case "completed":
			replaced := h.jobs[crewID] != job
			h.mu.Unlock()
			if !replaced {
				return nil
			}
			// The original build may have published a usable image. Otherwise join
			// the current build under the original caller's deadline.
			next, err := h.provisionIfNeeded(waitCtx, crewID, workspaceID)
			// Image inspection treats transport failures as inconclusive.
			// A canceled inspection cannot establish readiness for this caller.
			if stopped := waitErr(); stopped != nil {
				return stopped
			}
			if err != nil || next == nil {
				return err
			}
			job = next
			continue
		case "failed":
			jobErr := job.failure
			h.mu.Unlock()
			if jobErr == nil {
				jobErr = &setupfail.Error{}
			}
			return fmt.Errorf("provisioning crew %s failed: %w", crewID, jobErr)
		}
		if job.done == nil {
			job.done = make(chan struct{})
		}
		done := job.done
		h.mu.Unlock()

		select {
		case <-waitCtx.Done():
		case <-done:
		}
	}
}

// imagePresentLocally reports whether the given image tag exists on the local
// Docker daemon. A definitive not-found returns false (triggering a rebuild);
// any other error (transport / wedged daemon) returns true to avoid spurious
// rebuilds on every dispatch — mirroring chatbridge's "assume present" stance.
func (h *ProvisioningHandler) imagePresentLocally(ctx context.Context, ref string) bool {
	if h.docker == nil {
		return true
	}
	ictx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := h.docker.ImageInspect(ictx, ref); err != nil {
		if cerrdefs.IsNotFound(err) {
			return false
		}
		return true
	}
	return true
}

func (c *CrewConfigCompleter) FilterServices(ctx context.Context, cfg provider.CrewConfig) (provider.CrewConfig, error) {
	return servicelifecycle.FilterServices(ctx, c.db, cfg)
}

// ResolveManagedService resolves credentials again after restart. Missing refs
// block startup; services never fall back to an empty/default account.
func ResolveManagedService(ctx context.Context, db *sql.DB, crewID, wsID, name string) (provider.CrewConfig, error) {
	// Read the policy and the service endpoints from the same crew revision.
	var slug, body string
	var networkMode sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT slug, network_mode, COALESCE(services_json,'') FROM crews
		WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, crewID, wsID).Scan(&slug, &networkMode, &body); err != nil {
		return provider.CrewConfig{}, err
	}
	specs, err := decodeServiceDeclarations(body)
	if err != nil {
		return provider.CrewConfig{}, err
	}
	for _, spec := range specs {
		if spec.Name != name {
			continue
		}
		encoded, err := json.Marshal([]serviceWire{spec})
		if err != nil {
			return provider.CrewConfig{}, err
		}
		lookup, err := crewServiceEnvLookup(ctx, db, crewID, string(encoded))
		if err != nil {
			return provider.CrewConfig{}, err
		}
		missing := false
		services, err := crewstart.DecodeServices(string(encoded), func(ref string) string {
			v := lookup(ref)
			if v == "" {
				missing = true
			}
			return v
		})
		if err != nil || missing {
			return provider.CrewConfig{}, fmt.Errorf("service configuration or credentials unavailable")
		}
		for i := range services {
			services[i].ControllerManaged = true
		}
		names := make([]string, len(specs))
		ports := make(map[string][]string, len(specs))
		for i := range specs {
			names[i] = specs[i].Name
			ports[specs[i].Name] = specs[i].Ports
		}
		return provider.CrewConfig{
			ID: crewID, Slug: slug, NetworkMode: networkMode.String, Services: services,
			DeclaredServiceNames: names, DeclaredServicePorts: ports,
		}, nil
	}
	return provider.CrewConfig{}, fmt.Errorf("service no longer declared")
}

// EnsureCrewImage is EnsureProvisioned for callers that know only the crew:
// the image gate every crewstart.Start consults (wired in cmd_start), so a
// routine step, a scheduled run or a webhook waits for a missing or evicted
// image the way a dispatch does instead of failing on it. It returns the
// crew's image as it stands after that wait — a rebuild may have changed the
// tag — or "" when the crew has none. A crew that does not exist or was
// deleted has nothing to provision against; the start decides what that means.
func (h *ProvisioningHandler) EnsureCrewImage(ctx context.Context, crewID string) (string, error) {
	if h == nil || h.provisioner == nil {
		return "", nil
	}
	var workspaceID string
	err := h.db.QueryRowContext(ctx,
		`SELECT workspace_id FROM crews WHERE id = ? AND deleted_at IS NULL`, crewID).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load crew for image gate: %w", err)
	}
	if err := h.EnsureProvisioned(ctx, crewID, workspaceID, 0); err != nil {
		return "", err
	}
	var image sql.NullString
	if err := h.db.QueryRowContext(ctx,
		`SELECT cached_image FROM crews WHERE id = ? AND deleted_at IS NULL`, crewID).Scan(&image); err != nil {
		return "", fmt.Errorf("read crew image after image gate: %w", err)
	}
	return image.String, nil
}

// Enroll local managed bases before publishing configuration that borrows them.
// Public repository aliases and not-yet-pulled bases need no reference pin.
func preserveConfiguredImageReferences(ctx context.Context, db *sql.DB, runtimeImage, config, services *string) error {
	value := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	refs, err := resourcelifecycle.ConfiguredImageReferences(value(runtimeImage), value(config), value(services))
	if err != nil {
		return err
	}
	_, err = resourcelifecycle.Images(db).Preserve(ctx, refs)
	return err
}

// AcquireCrewImages is the single crewstart hook, including chat starters that
// have no DB completer. The short global read gate protects resolution until
// immutable-ID leases exist; scoped leases then last through ContainerCreate.
func (h *ProvisioningHandler) AcquireCrewImages(ctx context.Context, cfg provider.CrewConfig) (provider.CrewConfig, func(), error) {
	return acquireCrewImages(ctx, h.db, cfg)
}

func (c *CrewConfigCompleter) AcquireCrewImages(ctx context.Context, cfg provider.CrewConfig) (provider.CrewConfig, func(), error) {
	return acquireCrewImages(ctx, c.db, cfg)
}

func acquireCrewImages(ctx context.Context, db *sql.DB, cfg provider.CrewConfig) (provider.CrewConfig, func(), error) {
	refs := []resourcelifecycle.ImageReference{{Ref: cfg.CachedImage, Required: cfg.CachedImage != ""}, {Ref: cfg.Image, Required: cfg.CachedImage == "" && isLocalEnvironmentReference(cfg.Image)}}
	resolved, release, err := resourcelifecycle.Images(db).Acquire(ctx, refs)
	if err != nil {
		return cfg, nil, err
	}
	if id := resolved[cfg.CachedImage]; id != "" {
		cfg.CachedImage = id
	}
	if id := resolved[cfg.Image]; id != "" {
		cfg.Image = id
	}
	return cfg, release, nil
}

// AcquireImageReferences also serves the provider's direct service-controller
// path, which does not run through crewstart. Preserve declaration strings;
// resolved identities are runtime-only provider input.
func (h *ProvisioningHandler) AcquireImageReferences(ctx context.Context, inputs []string) (map[string]string, func(), error) {
	refs := make([]resourcelifecycle.ImageReference, 0, len(inputs))
	for _, ref := range inputs {
		refs = append(refs, resourcelifecycle.ImageReference{Ref: ref, Required: isLocalEnvironmentReference(ref)})
	}
	return resourcelifecycle.Images(h.db).Acquire(ctx, refs)
}

func isLocalEnvironmentReference(ref string) bool {
	return dockerutil.IsLocalImageID(ref) || strings.HasPrefix(ref, "crewship-cache:") || strings.HasPrefix(ref, devcontainer.FeatureImageTagPrefix)
}
