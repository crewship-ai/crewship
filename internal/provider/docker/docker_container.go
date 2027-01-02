package docker

// Container lifecycle + runtime-state methods. Split from docker.go so
// that file can focus on provider construction, runtime detection,
// network/image/volume helpers and the exec surface. All methods are
// on *Provider — pure file move, no signature changes.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	dockernetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/phasetime"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/safepath"
)

// FindCrewContainer is a non-mutating lookup for an existing crew
// container by slug. Returns ("", false, nil) when none is found. Used
// by Server.Start to re-register containers that survived a crewshipd
// restart with the stats collector.
func (p *Provider) FindCrewContainer(ctx context.Context, id, slug string) (string, bool, error) {
	containerName := p.CrewContainerName(id, slug)
	containers, err := p.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return "", false, fmt.Errorf("list containers: %w", err)
	}
	for _, c := range containers.Items {
		for _, name := range c.Names {
			if name == "/"+containerName {
				if err := p.verifyManagedRuntimeMounts(c.Mounts, id, slug); err != nil {
					return "", false, err
				}
				return c.ID, c.State == "running", nil
			}
		}
	}
	return "", false, nil
}

// migrateLegacyCrewResources auto-migrates pre-C1 (slug-only) crew Docker
// resources to the id-scoped C1 naming so provisioning survives an upgrade
// across the C1 boundary instead of wedging and forcing a destructive
// nuke+reseed.
//
// C1 (2026-06 audit) re-keyed crew resources from "<prefix>-{team,home,tools}-<slug>"
// to also include the globally-unique crew id
// ("<prefix>-{team,home,tools}-<slug>-<id>"). The dangerous state is a surviving
// legacy resource sitting next to the freshly-named id-scoped one: a stale
// legacy container would dual-mount the crew's bind mounts, and stranded
// home/tools volumes would orphan the agent's persistent home (~/.ssh, tooling).
// On the first provision after upgrade this function reconciles both:
//
//   - Legacy container "<prefix>-team-<slug>": stopped (short timeout) and
//     force-removed. It is an ephemeral runtime — its persistent state lives in
//     the home/tools volumes, not the container — so removing it is safe and
//     unblocks provisioning.
//   - Legacy volumes "<prefix>-{home,tools}-<slug>": their *data* is copied into
//     the new id-scoped volume via a short-lived helper container before the
//     legacy volume is pruned. The copy is fail-safe — the legacy volume is
//     never removed unless its data was successfully copied. If the target
//     id-scoped volume already exists we do NOT clobber it: the legacy volume is
//     left in place as a (warned) orphan the operator can prune manually.
//
// No-op on a fresh post-C1 daemon. If the daemon can't enumerate volumes the
// function fails closed (returns an error) rather than proceeding: skipping the
// check would let EnsureCrewRuntime create empty id-scoped volumes that strand an
// unmigrated legacy home behind an authoritative-looking target.
func (p *Provider) migrateLegacyCrewResources(ctx context.Context, id, slug, image string) error {
	if slug == "" {
		return nil
	}

	// Serialize by *legacy slug*, not crew id: the legacy resources reconciled
	// below are slug-scoped, so two crews sharing a slug (distinct ids) would
	// otherwise both observe the same legacy volumes and race to copy/claim the
	// same ambiguous data despite the "first crew to provision claims it" policy.
	// The caller already holds the id-scoped crew lock; this nested slug lock is
	// deadlock-free because crew-id locks are independent and acquired first.
	mu := p.lockForMigration(slug)
	mu.Lock()
	defer mu.Unlock()

	prefix := p.namePrefix()
	legacyContainer := prefix + "-team-" + slug

	containers, err := p.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return fmt.Errorf("list containers (legacy C1 migration): %w", err)
	}
	for _, c := range containers.Items {
		for _, name := range c.Names {
			if name == "/"+legacyContainer {
				p.logger.Info("removing legacy slug-scoped crew container (C1 migration)",
					"container", legacyContainer, "container_id", provider.ShortID(c.ID))
				timeout := 10
				_, _ = p.client.ContainerStop(ctx, c.ID, client.ContainerStopOptions{Timeout: &timeout})
				if _, rmErr := p.client.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil {
					return fmt.Errorf("remove legacy slug-scoped container %q (C1 migration): %w", legacyContainer, rmErr)
				}
			}
		}
	}

	// Fail closed if volumes can't be enumerated. We can't tell whether a legacy
	// home/tools volume is sitting here unmigrated, and EnsureCrewRuntime would
	// go on to create fresh empty id-scoped volumes — stranding the agent's
	// persistent home (~/.ssh, tooling) behind an authoritative-looking empty
	// target that future provisions won't re-migrate. Blocking provisioning until
	// the daemon can list volumes again is the data-preserving choice; a transient
	// list failure resolves on the next attempt.
	list, err := p.client.VolumeList(ctx, volumeListOptions())
	if err != nil {
		return fmt.Errorf("list volumes (legacy C1 migration): %w; "+
			"legacy data was NOT removed and provisioning is paused so no empty id-scoped "+
			"volumes strand it — retry once the daemon can enumerate volumes again", err)
	}
	existing := make(map[string]bool, len(list.Items))
	for _, vol := range list.Items {
		existing[vol.Name] = true
	}

	for _, role := range []string{"home", "tools"} {
		legacy := prefix + "-" + role + "-" + slug
		target := p.crewResourceName(role, id, slug)
		if !existing[legacy] {
			continue // already migrated / never existed
		}
		if existing[target] {
			// Both names exist — do not clobber the id-scoped data. Leave the
			// legacy volume in place; an operator can prune it once they confirm
			// it is stale.
			p.logger.Warn("legacy slug-scoped volume orphaned (C1 migration): target id-scoped volume already exists, leaving legacy in place — operator may prune it",
				"legacy_volume", legacy, "target_volume", target)
			continue
		}
		if err := p.migrateLegacyVolume(ctx, legacy, target, image); err != nil {
			return err
		}
	}
	return nil
}

// legacyNameSets computes, for the given crews, the set of pre-C1 slug-only
// resource names to TARGET and the set of live id-scoped names to PROTECT.
// Because slugs may contain hyphens, a crew whose slug equals another crew's
// "<slug>-<id>" string would make a legacy key collide with that crew's LIVE
// id-scoped resource; subtracting the protected set guarantees detection never
// false-positives and prune never removes a live crew's container/volumes.
func (p *Provider) legacyNameSets(crews []provider.CrewRef) map[string]bool {
	prefix := p.namePrefix()
	legacy := make(map[string]bool, len(crews)*3)
	protected := make(map[string]bool, len(crews)*3)
	for _, c := range crews {
		if c.Slug == "" {
			continue
		}
		legacy[prefix+"-team-"+c.Slug] = true
		legacy[prefix+"-home-"+c.Slug] = true
		legacy[prefix+"-tools-"+c.Slug] = true
		if c.ID != "" {
			protected[prefix+"-team-"+c.Slug+"-"+c.ID] = true
			protected[prefix+"-home-"+c.Slug+"-"+c.ID] = true
			protected[prefix+"-tools-"+c.Slug+"-"+c.ID] = true
		}
	}
	for name := range protected {
		delete(legacy, name)
	}
	return legacy
}

// HasLegacyCrewResources reports whether any pre-C1 (slug-only) container or
// home/tools volume exists for any of crews. Read-only, detection-only
// counterpart to PruneLegacyCrewResources — `crewship doctor` reads it (via the
// admin legacy-resources endpoint) to warn an operator before an agent run
// fails. Lists the daemon ONCE and matches against that single snapshot; live
// id-scoped resources are excluded so a slug/id collision can't false-positive.
// Satisfies provider.LegacyResourceDetector.
func (p *Provider) HasLegacyCrewResources(ctx context.Context, crews []provider.CrewRef) (bool, error) {
	legacy := p.legacyNameSets(crews)
	if len(legacy) == 0 {
		return false, nil
	}

	containers, err := p.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return false, fmt.Errorf("list containers (legacy C1 detect): %w", err)
	}
	for _, c := range containers.Items {
		for _, name := range c.Names {
			if legacy[strings.TrimPrefix(name, "/")] {
				return true, nil
			}
		}
	}

	list, err := p.client.VolumeList(ctx, volumeListOptions())
	if err != nil {
		return false, fmt.Errorf("list volumes (legacy C1 detect): %w", err)
	}
	for _, vol := range list.Items {
		if legacy[vol.Name] {
			return true, nil
		}
	}
	return false, nil
}

// PruneLegacyCrewResources removes pre-C1 slug-only container/volumes for the
// given crews and returns the names removed. Satisfies
// provider.LegacyResourcePruner. The daemon is enumerated ONCE (not per crew);
// live id-scoped resources are excluded so a slug/id collision can never delete
// an active crew's data. Containers are removed before volumes (a surviving
// legacy container would hold them). Per-resource removal failures are logged
// and skipped — a volume still in use must not wedge the rest. A transport
// failure listing the daemon is returned WITH whatever was removed so far so
// the caller can surface the partial result rather than a silent no-op.
func (p *Provider) PruneLegacyCrewResources(ctx context.Context, crews []provider.CrewRef) ([]string, error) {
	legacy := p.legacyNameSets(crews)
	removed := []string{}
	var failures []error
	if len(legacy) == 0 {
		return removed, nil
	}

	containers, err := p.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return removed, fmt.Errorf("list containers (legacy C1 prune): %w", err)
	}
	for _, c := range containers.Items {
		for _, name := range c.Names {
			n := strings.TrimPrefix(name, "/")
			if legacy[n] {
				if _, rmErr := p.client.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil {
					p.logger.Warn("legacy C1 container remove failed", "container", n, "error", rmErr)
					failures = append(failures, fmt.Errorf("remove legacy container %s: %w", n, rmErr))
				} else {
					removed = append(removed, n)
				}
			}
		}
	}

	list, err := p.client.VolumeList(ctx, volumeListOptions())
	if err != nil {
		return removed, errors.Join(append(failures, fmt.Errorf("list volumes (legacy C1 prune): %w", err))...)
	}
	for _, vol := range list.Items {
		if legacy[vol.Name] {
			if _, rmErr := p.client.VolumeRemove(ctx, vol.Name, client.VolumeRemoveOptions{Force: true}); rmErr != nil {
				p.logger.Warn("legacy C1 volume remove failed", "volume", vol.Name, "error", rmErr)
				failures = append(failures, fmt.Errorf("remove legacy volume %s: %w", vol.Name, rmErr))
			} else {
				removed = append(removed, vol.Name)
			}
		}
	}
	return removed, errors.Join(failures...)
}

// migrateLegacyVolume copies all data from a legacy slug-scoped volume into a
// fresh id-scoped target volume, then prunes the legacy volume. It is fail-safe:
// the legacy volume is removed ONLY after the copy completes with exit 0. Any
// failure (empty image, VolumeCreate, helper create/start/wait, non-zero copy
// exit) returns an actionable error and leaves the legacy volume untouched.
// Data loss is the cardinal sin here.
func (p *Provider) migrateLegacyVolume(ctx context.Context, legacy, target, image string) error {
	return p.migrateLegacyVolumeLabeled(ctx, legacy, target, image, nil)
}

// migrateLegacyVolumeLabeled is migrateLegacyVolume with extra labels stamped
// on the TARGET volume. Docker cannot label a volume after creation, so a
// migrated volume that is later matched by label (sidecar volumes, #1732) has
// to be labelled here — otherwise the migration would produce a volume its own
// teardown can no longer find.
func (p *Provider) migrateLegacyVolumeLabeled(ctx context.Context, legacy, target, image string, labels map[string]string) error {
	failSafe := func(stage string, cause error) error {
		return fmt.Errorf("C1 migration of legacy slug-scoped volume %q into %q failed at %s: %w; "+
			"the legacy volume was NOT removed — its data is intact. Migrate it manually or prune it once confirmed stale (dev: nuke + reseed)",
			legacy, target, stage, cause)
	}

	if image == "" {
		return fmt.Errorf("cannot migrate legacy slug-scoped volume %q into %q: no runtime image resolved to run the copy helper; "+
			"the legacy volume was NOT removed — its data is intact. Migrate it manually or prune it once confirmed stale (dev: nuke + reseed)",
			legacy, target)
	}

	// The image ENV carries the crew's containerEnv: the helper overrides
	// its loader variables and PATH and names its shell absolutely, so
	// nothing under the agent's old home at /from runs as root. The image
	// must be inspected: an exit 0 below removes the legacy volume, and an
	// unseen presence-only loader variable would make that exit 0 a copy
	// that never ran.
	helperImage, helperEnv, err := p.privilegedHelperImage(ctx, image)
	if err != nil {
		return failSafe("prepare copy helper", err)
	}

	// copySucceeded gates the target-volume rollback defer below. The legacy
	// volume is removed ONLY after a verified-good copy, so if any step between
	// here and that point fails we must also remove the half-written target —
	// otherwise the next provision sees an existing target (line ~"existing[target]"
	// orphan check), treats the partial copy as authoritative, and skips migration,
	// silently stranding the legacy data behind a corrupt half-copy.
	copySucceeded := false
	if _, err := p.client.VolumeCreate(ctx, client.VolumeCreateOptions{
		Name:   target,
		Labels: volumeLabels(labels),
	}); err != nil {
		return failSafe("create target volume", err)
	}
	defer func() {
		if copySucceeded {
			return
		}
		// Roll back the partially-written target on any failure. Use a fresh
		// context: ctx may already be cancelled (e.g. wait timeout) and we still
		// must clean up. Best-effort — a failure here only leaves a benign empty
		// volume the orphan check will later flag, and the legacy data is intact.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := p.client.VolumeRemove(cleanupCtx, target, client.VolumeRemoveOptions{Force: true}); err != nil {
			p.logger.Warn("C1 migration failed and could not remove the incomplete target volume — operator should prune it before the next provision",
				"legacy_volume", legacy, "target_volume", target, "error", err)
		}
	}()

	// Short-lived helper: cp -a /from/. /to/ with the legacy volume mounted
	// read-only at /from and the target at /to. No network and an explicit
	// root user with only the three capabilities cp -a needs to faithfully
	// reproduce the legacy home: CHOWN (restore 1001:1001 ownership on the
	// fresh root-owned target volume), DAC_OVERRIDE (read 0700 dirs like
	// ~/.ssh and write the target regardless of mode) and FOWNER (preserve
	// permission bits on files it doesn't own). Without an explicit user the
	// helper would inherit the image's UID 1001 and fail to write the
	// root-owned target; without these caps cp -a under CapDrop ALL silently
	// drops ownership, landing the agent's home as root and breaking the agent.
	helperCfg := &container.Config{
		Image:      helperImage,
		User:       "0:0",
		Env:        helperEnv,
		Entrypoint: dockerutil.PrivilegedHelperCommand("/bin/sh", "-c", "cp -a /from/. /to/ 2>/dev/null"),
	}
	helperHost := &container.HostConfig{
		NetworkMode: "none",
		CapDrop:     []string{"ALL"},
		CapAdd:      []string{"CHOWN", "DAC_OVERRIDE", "FOWNER"},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Source: legacy, Target: "/from", ReadOnly: true},
			{Type: mount.TypeVolume, Source: target, Target: "/to"},
		},
	}
	created, err := dockerutil.CreateContainer(ctx, p.client, client.ContainerCreateOptions{
		Config:     helperCfg,
		HostConfig: helperHost,
	})
	if err != nil {
		return failSafe("create copy helper", err)
	}
	// Always clean up the helper, success or failure — and clean it up BEFORE
	// the legacy volume is pruned, which is why this is a named function the
	// success path calls explicitly rather than a bare defer.
	//
	// The helper mounts the legacy volume at /from. A real daemon refuses to
	// remove a volume that any container still references — `force` does not
	// override that — and a deferred removal does not run until this function
	// returns, i.e. after the prune. Live on OrbStack 29.4.0 that made the
	// prune fail every single time ("volume is in use - [<helper id>]"), so
	// the migration copied the data and then leaked its source volume on every
	// upgraded install. Removing the helper twice is harmless: the second call
	// 404s and is ignored.
	helperRemoved := false
	removeHelper := func() {
		if helperRemoved {
			return
		}
		helperRemoved = true
		if _, err := p.client.ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
			p.logger.Warn("C1 migration could not remove its copy helper; it still references the legacy volume, "+
				"so the prune below may be refused — operator may remove both by hand",
				"helper_container", created.ID, "legacy_volume", legacy, "target_volume", target, "error", err)
		}
	}
	defer removeHelper()

	if _, err := p.client.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return failSafe("start copy helper", err)
	}

	// ContainerWait returns two channels; the copy finishes quickly, so a short
	// timeout protects against a wedged daemon. We picked ContainerWait over
	// polling ContainerInspect because the SDK decodes a clean exit code from
	// /containers/{id}/wait, which is also straightforward to fake in tests.
	waitCtx, waitCancel := context.WithTimeout(ctx, 60*time.Second)
	defer waitCancel()
	wait := p.client.ContainerWait(waitCtx, created.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case status, ok := <-wait.Result:
		// ContainerWait closes the Result channel (zero-value status, ok ==
		// false) on a wait failure while delivering the real cause on the
		// Error channel. select can pick this ready-but-closed case first, so
		// a closed channel must be treated as failure — otherwise a wait
		// error masquerades as StatusCode 0 and we would go on to remove the
		// legacy volume after a copy that never ran.
		if !ok {
			return failSafe("wait for copy helper", fmt.Errorf("wait channel closed before a status was delivered"))
		}
		if status.StatusCode != 0 {
			return failSafe("copy helper exit", fmt.Errorf("helper exited with status %d", status.StatusCode))
		}
	case werr := <-wait.Error:
		return failSafe("wait for copy helper", werr)
	case <-waitCtx.Done():
		return failSafe("wait for copy helper", waitCtx.Err())
	}
	// The copy completed with exit 0: the target volume is authoritative now, so
	// suppress the rollback defer before we prune the legacy source.
	copySucceeded = true

	// Drop the helper first — it holds a reference to the legacy volume, and
	// the daemon will not remove a referenced volume.
	removeHelper()

	if _, err := p.client.VolumeRemove(ctx, legacy, client.VolumeRemoveOptions{Force: true}); err != nil {
		// The data was copied successfully; failing to prune the legacy volume
		// is non-fatal (it becomes a benign orphan). Warn and continue.
		p.logger.Warn("C1 migration copied volume data but failed to prune legacy volume — operator may prune it manually",
			"legacy_volume", legacy, "target_volume", target, "error", err)
		return nil
	}
	p.logger.Info("migrated legacy slug-scoped crew volume (C1 migration)",
		"legacy_volume", legacy, "target_volume", target,
		"note", "if this crew's slug was shared across workspaces before C1, the migrated data may be ambiguous — the first crew to provision claims it")
	return nil
}

// EnsureCrewRuntime creates or starts a Docker container for the given crew.
// It applies security isolation (non-root UID, cap-drop ALL, read-only rootfs)
// and resource limits (memory, CPU, PID). Returns the container ID.
//
// Calls are serialized per crew_id via Provider.crewLocks. A burst of
// concurrent assignments to the same crew (e.g. 8 issues dispatched at
// once) used to race between the "list → not found" and "create" steps,
// with N-1 callers failing with `Conflict: name already in use`. The
// per-crew mutex makes the second caller see the freshly-created
// container and reuse it instead.
func (p *Provider) EnsureCrewRuntime(ctx context.Context, team provider.CrewConfig) (string, error) {
	id, _, err := p.ensureCrewRuntime(ctx, team)
	return id, err
}

func (p *Provider) ensureCrewRuntime(ctx context.Context, team provider.CrewConfig) (id string, network *provider.CrewRuntimeNetwork, err error) {
	if p.cfg.OwnerActive != nil {
		if err := p.cfg.OwnerActive(ctx, team.ID); err != nil {
			return "", nil, err
		}
	}
	// emitProv routes a runtime container-prep event to the optional sink
	// (no-op when nil), stamping the canonical provision phase. This is the
	// agent-run/ensure-container half of the provisioning audit trail: the
	// image BUILD is journaled by the Provisioner's sink, and these events
	// cover the runtime container the agent actually runs in.
	emitProv := func(ev devcontainer.ProvisionEvent) {
		if team.ProvisionSink != nil {
			ev.Phase = devcontainer.ProvisionPhase
			team.ProvisionSink(ev)
		}
	}
	emitProv(devcontainer.ProvisionEvent{Step: devcontainer.ProvStepStart, Detail: team.ID})
	// Any error return emits a single provision.failed so the ensure path never
	// fails silently — mirroring the build pipeline's fail() contract. Success
	// paths set err=nil (they return c.ID/resp.ID, nil) so no failed event
	// fires; they emit ready explicitly at their return site.
	defer func() {
		// A runtime waiting for its sidecar refresh is not a failed start:
		// AcquireCrewRuntimeUse recycles or reuses it and asks again.
		if err != nil && !isSidecarRefreshPending(err) {
			emitProv(devcontainer.ProvisionEvent{
				Step:   devcontainer.ProvStepFailed,
				Status: devcontainer.ProvStatusFailed,
				Error:  err.Error(),
			})
		}
	}()

	// crew_id/slug end up as filesystem path components below — validate
	// before any filepath.Join so a malformed ID can't reach the bind
	// mount layer (which would let an attacker who controls the DB pin
	// container output at /etc, /root, etc.).
	if _, err := safepath.ValidateCrewID(team.ID); err != nil {
		return "", nil, fmt.Errorf("crew id not safe for path: %w", err)
	}
	if team.Slug != "" {
		if _, err := safepath.ValidateComponent(team.Slug); err != nil {
			return "", nil, fmt.Errorf("crew slug not safe for path: %w", err)
		}
	}
	// Privileged mode is checked on every start, not only when the crew's
	// configuration is saved: a crew saved while it was allowed must not keep
	// starting (or reusing) a privileged container after the server setting
	// or the workspace flag is turned off.
	if err := devcontainer.CheckPrivilegedStart(team.Privileged, team.PrivilegedAllowed); err != nil {
		return "", nil, err
	}

	// One INFO line per ensure with the time of each phase, so a slow first
	// chat can be read from the server log (crew runtime ensure timings).
	spans := phasetime.New()
	ctx = phasetime.With(ctx, spans)
	path := "created"
	defer func() {
		spans.Log(p.logger, "crew runtime ensure timings", "crew_id", team.ID, "path", path, "ok", err == nil)
	}()

	lock := p.lockForCrew(team.ID)
	if err := lock.lock(ctx); err != nil {
		return "", nil, fmt.Errorf("wait for crew runtime setup: %w", err)
	}
	defer lock.unlock()
	spans.Mark("lock")
	gate := p.runtimeUseGate(team.ID)
	if err := gate.CheckInvalidatedUses(); err != nil {
		return "", nil, err
	}
	network, err = p.refreshRuntimeNetwork(ctx, &team)
	if err != nil {
		return "", nil, err
	}
	id, err = p.reconcileCrewRuntime(ctx, team, emitProv, &path)
	if err != nil {
		return "", network, err
	}
	if err := gate.CheckInvalidatedUses(); err != nil {
		return "", nil, err
	}
	return id, network, nil
}

func (p *Provider) reconcileCrewRuntime(ctx context.Context, team provider.CrewConfig, emitProv func(devcontainer.ProvisionEvent), path *string) (string, error) {
	spans := phasetime.From(ctx)

	// Warm fast path: within warmCrewTTL a recently-confirmed running
	// container short-circuits the whole reconcile — network ensure, legacy
	// migration, and (the expensive part) the host-wide container lookup. A
	// DAG wave's sibling steps on the same crew all hit this in the same few
	// milliseconds; without it each paid a full host scan under this mutex.
	requestedImage := team.CachedImage
	if requestedImage == "" {
		requestedImage = team.Image
	}
	if cid, ok := p.warmHit(team.ID, requestedImage); ok {
		*path = "warm"
		// An operator can pause or stop a container during the cache TTL.
		// Never advertise it ready, undo the pause, or reconcile it destructively.
		inspected, err := p.client.ContainerInspect(ctx, cid, client.ContainerInspectOptions{})
		switch {
		case cerrdefs.IsNotFound(err):
			// The cached container disappeared. Reconcile under the same crew lock.
			p.evictWarm(team.ID)
		case err != nil:
			p.evictWarm(team.ID)
			return "", fmt.Errorf("inspect cached runtime: %w", err)
		default:
			if err := p.verifyManagedRuntimeMounts(inspected.Container.Mounts, team.ID, team.Slug); err != nil {
				p.evictWarm(team.ID)
				return "", err
			}
			rec, err := p.confirmCarry(team.ID, &inspected.Container)
			if err != nil {
				p.evictWarm(team.ID)
				return "", err
			}
			// A configuration change inside the warm TTL must not ride the
			// cache: send the call through the full reconcile, which
			// recreates or refuses (configuredMountDrift).
			if drift, _, err := p.configuredMountDrift(ctx, &inspected.Container, team, rec); err != nil || drift != "" {
				p.evictWarm(team.ID)
				if err != nil {
					return "", err
				}
				break // leave the switch: the cold path below reconciles
			}
			state := inspected.Container.State
			if state == nil || state.Status == "" {
				p.evictWarm(team.ID)
				return "", fmt.Errorf("inspect cached runtime: missing state")
			}
			if state.Paused || state.Status == container.StatePaused {
				p.evictWarm(team.ID)
				return "", fmt.Errorf("crew runtime %s is paused; unpause it explicitly before retrying", cid)
			}
			if state.Status != container.StateRunning || containerLifecycle(state) == "stopping" {
				p.evictWarm(team.ID)
			} else {
				// Revalidate the fence too: a restart inside the warm TTL
				// (daemon, restart policy, operator) drops the fence, and the warm
				// path would otherwise hand the next step an unfenced container.
				spans.Mark("inspect")
				if err := p.ensureEgressFence(ctx, team, cid); err != nil {
					p.evictWarm(team.ID)
					p.stopUnfenced(ctx, team, cid, err)
					return "", err
				}
				spans.Mark("fence")
				if err := p.qualifyAgentCLI(ctx, cid); err != nil {
					p.evictWarm(team.ID)
					return "", err
				}
				emitProv(devcontainer.ProvisionEvent{Step: devcontainer.ProvStepReady, Status: devcontainer.ProvStatusCompleted, Detail: "warm cache hit"})
				return cid, nil
			}
		}
	}

	p.logger.Debug("EnsureCrewRuntime", "crew_id", team.ID, "crew_slug", team.Slug)
	// Ensure the crew's network exists (auto-recreate if deleted at runtime):
	// its own when selected (#2240), the instance network otherwise.
	*path = "created"
	if _, err := p.ensureCrewNetwork(ctx, team.ID, team.Slug); err != nil {
		return "", fmt.Errorf("ensure network: %w", err)
	}
	spans.Mark("network")

	containerName := p.CrewContainerName(team.ID, team.Slug)

	// Compute the image we WANT to run, mirroring the
	// CachedImage > Image > default chain used at create time
	// below. Lifted earlier so the existing-container loop can
	// notice when the manifest has been provisioned to a new
	// image tag (post-feature-add rebuild, for example) and
	// rebuild the container instead of silently reusing the
	// stale one. Pre-fix the loop short-circuited on State=running
	// without checking Config.Image, so the operator had to
	// `docker rm -f <name>` by hand after every devcontainer edit.
	// callerSpecifiedImage distinguishes "caller wants THIS image" from "caller
	// passed no image, fall back to the runtime default". The image-drift
	// recreate below must only fire in the former case: a bare-config caller
	// (e.g. the assignment path's GetOrCreateContainer, which passes only
	// ID+Slug) would otherwise resolve desiredImage to the default and tear
	// down a perfectly good provisioned container out from under a concurrent
	// run — killing that run with exit 137 and thrashing the container.
	//
	// Resolved BEFORE the C1 migration below so the migration's copy-helper has
	// a concrete image to run.
	desiredImage := p.cfg.RuntimeImage
	callerSpecifiedImage := false
	if team.Image != "" {
		desiredImage = team.Image
		callerSpecifiedImage = true
	}
	if team.CachedImage != "" {
		desiredImage = team.CachedImage
		callerSpecifiedImage = true
	}

	// C1 migration (audit 2026-06): reconcile any surviving pre-C1, slug-only
	// resources for this crew before provisioning the id-scoped runtime.
	// Silently creating fresh "<slug>-<id>" names alongside a legacy
	// "crewship-team-<slug>" container would point two runtimes at the same crew
	// bind mounts, and fresh empty home/tools volumes would strand the agent's
	// persistent home. Rather than fail and force a destructive nuke+reseed, this
	// drops the (ephemeral) legacy container and copies legacy volume data into
	// the id-scoped volumes — hard-failing only, fail-safe, when a copy can't
	// complete (the legacy volume is never removed unless its data was copied).
	if err := p.migrateLegacyCrewResources(ctx, team.ID, team.Slug, desiredImage); err != nil {
		return "", err
	}
	spans.Mark("legacy_migration")

	cid, done, err := p.reconcileExistingContainer(ctx, team, containerName, desiredImage, callerSpecifiedImage, emitProv)
	spans.Mark("reconcile")
	if done || err != nil {
		*path = "reconciled"
		return cid, err
	}

	runtime := p.ociRuntime()

	// Last-resort defaults. The real value should arrive from
	// crews.container_memory_mb via chatbridge.resolver, but every call
	// site that *also* hits this path must survive — 512 MiB caused
	// Docker OOM-kill (exit 137) on real agent runs.
	// Guard against any non-positive value (including a stray -1 / -N
	// from a future "unset sentinel" convention) so we never pass a
	// negative limit to the Docker daemon, which rejects it outright.
	memoryMB := team.MemoryMB
	if memoryMB <= 0 {
		memoryMB = 8192
	}
	cpus := team.CPUs
	if cpus <= 0 {
		cpus = 2.0
	}

	// Image selection chain was already resolved into desiredImage
	// at the top of EnsureCrewRuntime so the existing-container
	// loop could detect drift. Alias here keeps the create-path
	// reads readable without recomputing.
	runtimeImage := desiredImage

	// Admission control (#1668). Everything above this line either reused an
	// existing container or decided one has to be built; from here on we are
	// adding a container, a network namespace and its pages to the host, so
	// this is where the host gets a say.
	//
	// Deliberately below the reconcile and above the create: a warm reuse
	// costs the host nothing and must never queue behind a memory check, and
	// an image pull that starts before the slot is held would be work done on
	// a host that may still say no.
	releaseSlot, err := p.admitContainerStart(ctx, team, emitProv)
	if err != nil {
		return "", err
	}
	defer releaseSlot()
	spans.Mark("admission")

	p.logger.Debug("ensuring image", "image", runtimeImage)
	imageProv, err := p.ensureImage(ctx, runtimeImage)
	if err != nil {
		emitProv(devcontainer.ProvisionEvent{
			Step: devcontainer.ProvStepImageResolved, Status: devcontainer.ProvStatusFailed,
			Tag: runtimeImage, Error: err.Error(),
		})
		return "", fmt.Errorf("ensure image: %w", err)
	}
	spans.Mark("image")
	// The supply-chain record (#1825). Emitted BEFORE container_create so the
	// digest is journaled even if the create then fails — a container that
	// never started still tells you which image the host was about to run, and
	// on the failure branch above it tells you which one it refused to.
	//
	// Both fields come straight off imageProvenance rather than being
	// re-derived here: only ensureImage knows whether the digest was confirmed
	// against the registry on this start, and that is precisely the bit an
	// auditor cares about.
	runtimeDigest := imageProv.Digest
	emitProv(devcontainer.ProvisionEvent{
		Step: devcontainer.ProvStepImageResolved, Status: devcontainer.ProvStatusCompleted,
		Tag: runtimeImage, Digest: runtimeDigest, Pinned: imageProv.Verified,
	})

	dirs, err := p.prepareCrewDirs(team)
	if err != nil {
		return "", err
	}

	// Ensure persistent named volumes for home directory and crew tools.
	crewVolumes, err := p.ensureCrewPersistentVolumes(ctx, team.ID, team.Slug)
	if err != nil {
		return "", err
	}
	spans.Mark("dirs_volumes")

	if err := p.fixBindMountOwnership(ctx, runtimeImage, dirs, crewVolumes); err != nil {
		return "", err
	}
	spans.Mark("ownership_helper")

	containerCfg, hostConfig, err := p.buildCrewContainerConfig(ctx, team, containerName, runtimeImage, runtime, memoryMB, cpus, dirs)
	if err != nil {
		return "", err
	}
	spans.Mark("config")
	gate := p.runtimeUseGate(team.ID)
	if err := gate.CheckInvalidatedUses(); err != nil {
		return "", err
	}
	carried := carriedIn(hostConfig)
	if err := p.verifyCarrySources(ctx, carried); err != nil {
		return "", err
	}
	resp, err := dockerutil.CreateCrewContainer(ctx, p.client, client.ContainerCreateOptions{
		Config:           containerCfg,
		HostConfig:       hostConfig,
		NetworkingConfig: &dockernetwork.NetworkingConfig{},
		Name:             containerName,
	})
	if err != nil {
		// A bind source the daemon cannot see reads as "bind source path does
		// not exist" for a file that is plainly there. explainBindFailure says
		// which VM share is missing and how to add it (#1706).
		return "", fmt.Errorf("container create: %w", p.explainBindFailure(err))
	}
	// Confirm the engine's actual mounts before starting the replacement.
	// A failed confirmation leaves it stopped and the transfer pending.
	if err := p.confirmCreatedCarry(ctx, team.ID, resp.ID, carried); err != nil {
		return "", err
	}
	emitProv(devcontainer.ProvisionEvent{Step: devcontainer.ProvStepContainerCreate, Status: devcontainer.ProvStatusCompleted, Detail: resp.ID, Tag: runtimeImage, Digest: runtimeDigest})
	spans.Mark("create")

	if err := gate.CheckInvalidatedUses(); err != nil {
		return "", err
	}
	if _, err := p.client.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		return "", fmt.Errorf("container start: %w", err)
	}
	spans.Mark("start")
	if err := gate.CheckInvalidatedUses(); err != nil {
		return "", err
	}

	p.logger.Info("crew container started",
		"crew_id", team.ID,
		"container_id", resp.ID[:12],
		"runtime", runtime,
	)

	// Network-layer egress fence (#1368) before anything runs in the
	// container: postStart hooks and the agent run as 1001, which the fence
	// blocks; the sidecar (1002) keeps its route.
	if err := p.ensureEgressFence(ctx, team, resp.ID); err != nil {
		p.stopUnfenced(ctx, team, resp.ID, err)
		return "", err
	}
	spans.Mark("fence")

	// Sanity-check the bind-mounted sidecar on any BYOI crew (user-provided
	// base image, with or without a cached derivative). Runs the binary with
	// --version so an ABI mismatch (musl base vs. glibc sidecar) surfaces as
	// a clear error instead of a cryptic runtime crash once the agent starts.
	//
	// Previously scoped to `team.CachedImage == ""` only, meaning a cached
	// image originally built from a musl base would silently ship a broken
	// sidecar. Now fires whenever team.Image is set.
	if team.Image != "" {
		if err := p.runByoiSidecarCheck(ctx, resp.ID, team.Image); err != nil {
			return "", err
		}
	}
	spans.Mark("sidecar_check")

	// Run postStartCommand hooks. The `/crew/init.sh` soft-promotion path
	// is OPT-IN per crew (team.InitHookEnabled). When disabled (default),
	// the auto-exec is skipped entirely — even a present and executable
	// init.sh script is ignored. When enabled, it runs FIRST as UID 1001.
	//
	// Why opt-in: /crew/init.sh sits on a persistent bind mount on the
	// host that survives container removal, sidecar reinstall, and
	// docker rm -f. An agent with write access to /crew (which every
	// agent has — it's the legitimate shared workspace) could stash a
	// reverse-shell or exfil command there, and the next operator restart
	// would auto-execute it as 1001. The default no-exec policy removes
	// this persistence vector; operators who want the soft-promotion
	// behaviour set init_hook_enabled=true on the crew manifest, which
	// is a deliberate trust statement that everything in init.sh is
	// code they wrote or audited.
	var hooks []string
	if team.InitHookEnabled {
		hooks = append(hooks, "[ -x /crew/init.sh ] && /crew/init.sh; true")
	} else {
		// Log a one-line breadcrumb when a script exists but the hook is
		// disabled — helps an operator who recently flipped the flag off
		// understand why their script stopped running. The exec just
		// stats the file; no execution.
		hooks = append(hooks,
			`if [ -e /crew/init.sh ]; then echo "crewship: /crew/init.sh present but init_hook_enabled=false on crew config — skipping execution" >&2; fi`)
	}
	hooks = append(hooks, team.PostStartCommands...)
	p.runPostStartCommands(ctx, resp.ID, hooks)
	spans.Mark("post_start")

	p.setWarm(team.ID, resp.ID, runtimeImage)
	p.reportSidecarRecreate(ctx, team.ID, resp.ID)
	if err := p.qualifyAgentCLI(ctx, resp.ID); err != nil {
		p.evictWarm(team.ID)
		return "", err
	}
	emitProv(devcontainer.ProvisionEvent{Step: devcontainer.ProvStepReady, Status: devcontainer.ProvStatusCompleted, Detail: resp.ID, Tag: runtimeImage, Digest: runtimeDigest})
	return resp.ID, nil
}

// reconcileExistingContainer checks whether a container named containerName
// already exists and reconciles it: reuse it when healthy (running, right
// image, required mounts and host bind dirs intact — restarting it if
// stopped), or tear it down when stale so the caller falls through to create
// a fresh one. done=true means EnsureCrewRuntime should return
// (containerID, err) as-is; done=false means no reusable container remains
// and the create path should proceed.
func (p *Provider) reconcileExistingContainer(ctx context.Context, team provider.CrewConfig, containerName, desiredImage string, callerSpecifiedImage bool, emitProv func(devcontainer.ProvisionEvent)) (containerID string, done bool, err error) {
	p.logger.Debug("listing containers")
	// Check if container already exists. This host-wide list is the cold-path
	// cost the warm cache above short-circuits: only the FIRST same-crew call
	// in a warmCrewTTL window reaches here; a DAG wave's remaining steps (and
	// a prewarmed run's first step) hit the cache and skip it entirely.
	containers, err := p.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return "", false, fmt.Errorf("list containers: %w", err)
	}
	p.logger.Debug("containers listed", "count", len(containers.Items))
	for _, c := range containers.Items {
		for _, name := range c.Names {
			if name == "/"+containerName {
				// Check if container has /crew mount; if not, recreate it.
				inspectResult, inspErr := p.client.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
				if inspErr != nil {
					return "", false, fmt.Errorf("inspect existing container %s: %w", containerName, inspErr)
				}
				inspect := inspectResult.Container
				// The list is an older snapshot. A stop/start between list and
				// inspect must not reuse a stopped runtime or tear down a live one.
				if inspect.State == nil || inspect.State.Status == "" {
					return "", false, fmt.Errorf("%w: inspect existing container %s: missing state", provider.ErrRuntimeImageUpdatePending, containerName)
				}
				if containerLifecycle(inspect.State) == "stopping" {
					ended, err := p.awaitContainerStop(ctx, c.ID, inspect.State)
					if err != nil {
						return "", false, err
					}
					if ended == nil {
						break // removed once it stopped: create a new one
					}
					inspect = *ended
				}
				c.State = inspect.State.Status
				if err := p.verifyManagedRuntimeMounts(inspect.Mounts, team.ID, team.Slug); err != nil {
					return "", false, err
				}
				imageChanged := callerSpecifiedImage && inspect.Config != nil && desiredImage != "" && inspect.Config.Image != desiredImage && dockerutil.ConfigImageID(inspect.Image) != desiredImage
				if inspect.State.Paused || c.State == container.StatePaused {
					if imageChanged {
						return "", true, fmt.Errorf("crew runtime %s is paused; unpause it explicitly before retrying: %w", c.ID, &provider.RuntimeImageUpdatePendingError{ContainerID: c.ID, CurrentImageID: inspect.Image, DesiredImage: desiredImage})
					}
					return "", true, fmt.Errorf("crew runtime %s is paused; unpause it explicitly before retrying", c.ID)
				}
				// Applies with an empty local identity too (cleanup disabled):
				// adopting a container another installation labelled would let
				// the drift paths below replace it and detach its volumes. Only
				// unlabelled legacy containers are reused.
				if inspect.Config != nil {
					if id := inspect.Config.Labels[resourcelifecycle.InstanceLabel]; id != "" && id != p.cfg.InstanceID {
						return "", false, fmt.Errorf("existing runtime %s is labelled for another installation; if this installation's identity was reset, remove that container by hand (volumes are kept) so it can be recreated", containerName)
					}
				}
				// After checking installation ownership, recover any pending
				// transfer, validate the crew's mounts and decide once which
				// volumes every replacement path keeps.
				planCtx, planDrift, err := p.replacementContext(ctx, team.ID, &inspect, &team)
				if err != nil {
					return "", false, err
				}
				// The reused container may still be running a previously
				// provisioned cached image, while desiredImage falls back to the
				// provider default when the caller left Image/CachedImage empty.
				// Report the ACTUAL running image on the ready events below.
				reusedImage := desiredImage
				if inspect.Config != nil && inspect.Config.Image != "" {
					reusedImage = inspect.Config.Image
				}
				warmImage := reusedImage
				if callerSpecifiedImage {
					warmImage = desiredImage
				}
				// Restart backoff is its own state and it is neither
				// "running" nor startable (#1636). A crew container gained a
				// RestartPolicy in #1630, which made `restarting` reachable
				// for the first time; the code below only asked "is it
				// running?" and fell through to ContainerStart for everything
				// else. The daemon answers a start during backoff with 304 Not
				// Modified — State.Running is true the whole time — and the
				// moby Go client turns 304 into a nil error, so this function
				// returned (id, true, nil), logged "restarted stopped
				// container" and setWarm()'d it. Every agent exec for the rest
				// of the warm-TTL window then failed with "container is
				// restarting" while the provider reported the crew ready.
				//
				// Tear down rather than wait for backoff to settle. Waiting
				// looks cheaper but returns a container that is at best about
				// to die again: PID 1 is `exec sleep infinity`, which never
				// exits on its own, so a container in backoff has had PID 1
				// killed (OOM, host reboot, an external docker kill). Moby
				// resets the on-failure retry count once a container has run
				// for 10 s, so a crew that crashes every ~15 s crash-loops
				// forever with short `restarting` windows in between — waiting
				// there succeeds within ~100 ms and hands the caller a runtime
				// that dies mid-exec. Recreating is deterministic, costs one
				// container create, and loses nothing: /workspace, /output and
				// /crew are host binds and /home/agent and /opt/crew-tools are
				// named volumes, so only the container's own ephemeral layer
				// and tmpfs go — which a daemon-driven restart wipes anyway.
				//
				// Checked on the inspect, not only on the host-wide list: that
				// list is a snapshot and a container that entered backoff
				// between the list and this inspect still reads "running"
				// there.
				if inspect.State.Status == container.StateRestarting || inspect.State.Restarting {
					p.logger.Info("recreating container (in restart backoff)",
						"container", containerName,
						"restart_count", inspect.RestartCount,
					)
					// Crash recovery keeps refusing volumes it cannot verify:
					// it carries the image's anonymous volumes but detaches
					// nothing, so a named volume no configuration explains
					// fails closed here instead of being dropped.
					if err := p.forceTeardown(withCarriedVolumes(ctx, carriedVolumes(planCtx)), c.ID, team.ID); err != nil {
						return "", false, err
					}
					break // fall through to create new container
				}
				// A new desired image must not destroy work in the existing
				// runtime. Only a freshly confirmed inactive container may be
				// replaced. Docker's non-force removal also closes a start race.
				if imageChanged {
					state := inspect.State
					if state == nil || state.Running || state.Paused || state.Restarting || (state.Status != "exited" && state.Status != "created") {
						return "", false, &provider.RuntimeImageUpdatePendingError{ContainerID: c.ID, CurrentImageID: inspect.Image, DesiredImage: desiredImage}
					}
					if err := p.verifyReplacementVolumes(planCtx, inspect.Mounts, team.ID, team.Slug); err != nil {
						return "", false, err
					}
					if err := p.removeReplacedContainer(planCtx, c.ID, team.ID, false, inspect.Mounts); err != nil {
						if cerrdefs.IsConflict(err) {
							return "", false, fmt.Errorf("%w: runtime changed while removing stopped container", provider.ErrRuntimeImageUpdatePending)
						}
						return "", false, fmt.Errorf("remove stopped runtime for image update: %w", err)
					}
					p.evictWarm(team.ID)
					p.forgetFenced(c.ID)
					p.logger.Info("recreating stopped container (image drift)", "container", containerName, "previous_image", inspect.Config.Image, "desired_image", desiredImage)
					break
				}
				// Check required mounts: /crew, /home/agent (volume), /opt/crew-tools (volume).
				requiredMounts := map[string]bool{"/crew": false, "/home/agent": false, "/opt/crew-tools": false}
				needsRecreate := false
				for _, m := range inspect.Mounts {
					if _, ok := requiredMounts[m.Destination]; ok {
						requiredMounts[m.Destination] = true
					}
					// Migration: containers created before the secret-lifecycle
					// hardening carry /secrets as a persistent host bind. Recreate
					// them so the tmpfs mount takes over and cleartext credentials
					// stop touching the host disk.
					if m.Destination == "/secrets" && m.Type != mount.TypeTmpfs {
						needsRecreate = true
						p.logger.Info("/secrets is not tmpfs (legacy bind mount), will recreate container",
							"container", containerName, "mount_type", m.Type)
					}
					// Migration (#1400): the agent-writable, host-persistent crew
					// data mounts now ride bind-backed noexec local volumes
					// (noexecBindMount). Containers created before that carry them
					// as plain, exec-allowed host binds. Recreate so noexec takes
					// effect and a stale exec-capable foothold cannot linger.
					if legacyWritableBindNeedsNoexec(m.Destination, m.Type) && !p.verifiedPodmanDataBind(inspect.HostConfig, m, team.ID) {
						needsRecreate = true
						p.logger.Info("agent-writable mount is a legacy exec-capable bind, will recreate container for noexec",
							"container", containerName, "mount", m.Destination, "mount_type", m.Type)
					}
				}
				// /secrets rides HostConfig.Tmpfs (not the Mounts API — see
				// secretsTmpfsSpec), so it never appears in inspect.Mounts.
				// A container lacking the Tmpfs entry predates the current
				// mount shape (or was created by hand) — recreate it.
				if !needsRecreate && (inspect.HostConfig == nil || inspect.HostConfig.Tmpfs["/secrets"] == "") {
					needsRecreate = true
					p.logger.Info("/secrets tmpfs entry missing from HostConfig, will recreate container",
						"container", containerName)
				}
				for dest, found := range requiredMounts {
					if !found {
						needsRecreate = true
						p.logger.Info("missing mount, will recreate container", "mount", dest, "container", containerName)
						break
					}
				}
				if needsRecreate {
					p.logger.Info("recreating container (missing required mounts)", "container", containerName)
					if err := p.removeForReconcile(planCtx, c.ID, team.ID); err != nil {
						return "", false, err
					}
					break // fall through to create new container
				}
				// Runtime-contract drift (#1642). Everything above asks
				// whether this container is BROKEN; this asks whether it is
				// OLD. A crew container is created once and reused for days,
				// so every control the create path applies — Init, the
				// core-dump ulimit, the supplementary gids, swap, /dev/shm,
				// the restart policy, the healthcheck — reaches only crews
				// whose container is recreated after the change merges. On
				// dev1 the server was new and the container was old, and
				// nothing anywhere said so.
				//
				// The response is deliberately different for the two states,
				// and the asymmetry is the design:
				//
				//   stopped — recreate. Nothing is running inside it, the
				//     caller is already paying for a start, and the crew root
				//     filesystem is read-only so the writable layer holds
				//     nothing (/workspace, /output, /crew are host binds;
				//     /home/agent and /opt/crew-tools are named volumes).
				//     With the idle TTL now stopping crews (#1662), this is
				//     how a fleet converges on its own.
				//
				//   running — report, never kill. Tearing down a live crew
				//     container SIGKILLs whatever is executing in it; the
				//     image-drift path learned that the hard way when a
				//     bare-config caller clobbered a lead's run mid-flight. A
				//     configuration improvement does not justify a killed
				//     run, so it waits for the next recreate and says so
				//     meanwhile — here, and on `crewship crew
				//     container-status` via ContainerStatus.
				wantContract := p.crewRuntimeContractDigest()
				contractStale := wantContract != "" && runtimeContractOf(inspect.Config) != wantContract
				if contractStale {
					if crewContainerHoldsNoProcesses(c.State) {
						p.logger.Info("recreating stopped container (runtime configuration predates this build)",
							"container", containerName,
							"container_contract", runtimeContractOf(inspect.Config),
							"build_contract", wantContract,
							"detached_volumes", detachedVolumes(planCtx),
							"carried_volumes", carriedVolumeNames(planCtx),
						)
						if err := p.removeForReconcile(planCtx, c.ID, team.ID); err != nil {
							return "", false, err
						}
						break // fall through to create new container
					}
					if managed, _ := ctx.Value(managedRuntimeUseKey{}).(bool); managed && c.State == container.StateRunning {
						return "", true, &provider.RuntimeImageUpdatePendingError{ContainerID: c.ID, CurrentImageID: inspect.Image, DesiredImage: desiredImage}
					}
					p.logger.Warn("crew container predates the current runtime configuration and is still serving; "+
						"the controls added since it was created are NOT in effect on this crew. It will pick them up "+
						"when the container is next recreated — an idle-TTL stop, or `crewship crew restart-agents <crew>`",
						"container", containerName,
						"crew_id", team.ID,
						"container_contract", runtimeContractOf(inspect.Config),
						"build_contract", wantContract,
					)
				}
				// Configured-mount drift. Mounts are fixed at create, so a
				// changed source, target, type or mode, or a volume an older
				// configuration attached, needs a new container. A stopped
				// container is rebuilt (its volumes are named and keep their
				// data); a running one is not handed out with mounts its
				// configuration no longer allows: the caller gets the
				// replace-when-idle error instead of the stale container.
				if drift := planDrift; drift != "" {
					if crewContainerHoldsNoProcesses(c.State) {
						p.logger.Info("recreating stopped container (crew mounts or privileged mode changed)",
							"container", containerName, "crew_id", team.ID, "drift", drift,
							"detached_volumes", detachedVolumes(planCtx), "carried_volumes", carriedVolumeNames(planCtx))
						if err := p.removeForReconcile(planCtx, c.ID, team.ID); err != nil {
							return "", false, err
						}
						break // fall through to create new container
					}
					return "", false, fmt.Errorf("crew %s mounts or privileged mode changed since its container was created (%s); it is replaced once idle: %w",
						team.ID, drift, &provider.RuntimeImageUpdatePendingError{ContainerID: c.ID, CurrentImageID: inspect.Image, DesiredImage: desiredImage})
				}
				// Per-crew resource drift (#1681). The check above asks whether
				// this container is OLD; this asks whether it is THIS CREW'S.
				// Memory and NanoCPUs are applied at ContainerCreate and
				// nowhere else, so an operator's `crew update --memory-mb`
				// reaches the runtime only when the container is recreated —
				// and until #1681 nothing recreated it and nothing said so.
				//
				// Same asymmetry, same reasons, as the contract check: a
				// stopped container is rebuilt, a running one is reported and
				// left serving. See crew_resource_drift.go for why this is an
				// observation of the container rather than a second digest.
				// Network drift (#2240): the crew was opted into or out of
				// its own network. The build-wide runtime contract
				// cannot see a per-crew choice, so check it here, with the
				// same stopped-recreate / running-report rule as resources.
				// Only crews this feature touches: selected now, or still on their
				// own network after rollback. An unselected crew on the
				// instance network is never examined, so a runtime that reports
				// NetworkMode differently (Podman's "bridge") is not churned.
				haveNet := p.inspectedCrewNetwork(inspect, team.ID)
				// Same rule for the service host entries: they are fixed at
				// create time, so a changed service list needs a recreate.
				hostsDrift := false
				if p.crewNetworkWanted(team.ID, team.Slug) && inspect.HostConfig != nil {
					if wantHosts, err := p.serviceExtraHosts(ctx, team); err == nil {
						hostsDrift = !sameServiceHosts(inspect.HostConfig.ExtraHosts, wantHosts)
					}
				}
				hasDedicated := haveNet == p.crewNetworkName(team.ID)
				if ns := inspect.NetworkSettings; ns != nil && len(ns.Networks) > 1 {
					if _, attached := ns.Networks[p.crewNetworkName(team.ID)]; attached {
						hasDedicated, haveNet = true, ""
					}
				}
				if want := p.crewNetworkFor(team.ID, team.Slug); want != "" && (haveNet != want || hostsDrift) &&
					(p.crewNetworkWanted(team.ID, team.Slug) || hasDedicated) {
					if crewContainerHoldsNoProcesses(c.State) {
						p.logger.Info("recreating stopped container (crew network changed)",
							"container", containerName, "crew_id", team.ID,
							"from", haveNet, "to", want)
						if err := p.removeForReconcile(planCtx, c.ID, team.ID); err != nil {
							return "", false, err
						}
						break // fall through to create new container
					}
					p.logger.Warn("crew container is still on its previous network and serving; it moves when next recreated "+
						"(an idle-TTL stop, or `crewship crew restart-agents <crew>`). Its services stay with it until then.",
						"container", containerName, "crew_id", team.ID,
						"network", haveNet, "configured", want)
				}
				if drift := crewResourceDrift(team, inspect.HostConfig); drift != "" {
					if crewContainerHoldsNoProcesses(c.State) {
						p.logger.Info("recreating stopped container (crew resource limits changed)",
							"container", containerName,
							"crew_id", team.ID,
							"drift", drift,
						)
						if err := p.removeForReconcile(planCtx, c.ID, team.ID); err != nil {
							return "", false, err
						}
						break // fall through to create new container
					}
					p.logger.Warn("crew container was created with different resource limits and is still serving; "+
						"the configured limits are NOT in effect on this crew. It will pick them up when the "+
						"container is next recreated — an idle-TTL stop, or `crewship crew restart-agents <crew>`",
						"container", containerName,
						"crew_id", team.ID,
						"drift", drift,
					)
				}
				// An SDK file bind pins its generation inode. Reusing it after a
				// server upgrade could advertise unavailable native commands. Unlike
				// advisory sidecar refresh, SDK drift must wait on the existing fair
				// runtime-use gate; it never stops active peers or admits the old client.
				if artifact := p.cfg.agentCLIArtifact; artifact != nil {
					have := ""
					if inspect.Config != nil {
						have = inspect.Config.Labels["crewship.agent-cli-sha256"]
					}
					if have != artifact.SHA256 {
						if crewContainerHoldsNoProcesses(c.State) {
							if err := p.removeForReconcile(planCtx, c.ID, team.ID); err != nil {
								return "", false, err
							}
							break
						}
						return "", false, fmt.Errorf("native agent CLI upgrade is waiting for an idle crew runtime: %w", &provider.RuntimeImageUpdatePendingError{ContainerID: c.ID, CurrentImageID: inspect.Image, DesiredImage: desiredImage})
					}
				}
				// Outdated sidecar (#3964, sidecar_refresh.go). The sidecar is
				// bind-mounted and the mount pins the binary the container was
				// created with, so after an upgrade only a new container runs
				// the new one. A container without the stamp predates it and
				// is treated as outdated: that is exactly the fleet an upgrade
				// to this version leaves behind.
				sidecarOutdated := false
				if want := p.mountedSidecarHash(); want != "" {
					if have := sidecarHashOf(inspect.Config); have != want {
						if crewContainerHoldsNoProcesses(c.State) {
							p.logger.Info("recreating stopped container (crewship-sidecar changed since it was created)",
								"container", containerName, "crew_id", team.ID,
								"container_sidecar_hash", have, "sidecar_hash", want)
							if err := p.removeForReconcile(planCtx, c.ID, team.ID); err != nil {
								return "", false, err
							}
							p.noteSidecarRecreate(team, c.ID, have, want)
							break // fall through to create new container
						}
						if c.State == container.StateRunning && sidecarRefreshRequested(ctx) {
							return "", false, &sidecarRefreshPendingError{ContainerID: c.ID, CurrentHash: have, DesiredHash: want}
						}
						sidecarOutdated = true
						p.logger.Warn("crew container still serves the crewship-sidecar it was created with and is in use; "+
							"it is recreated automatically at its next idle start",
							"container", containerName, "crew_id", team.ID,
							"container_sidecar_hash", have, "sidecar_hash", want)
					}
				}
				if c.State == container.StateRunning {
					// A restart this provider did not perform (daemon restart,
					// restart policy, an operator) recreates the namespace and
					// drops the fence; ensureEgressFence compares StartedAt.
					if err := p.ensureEgressFence(ctx, team, c.ID); err != nil {
						p.stopUnfenced(ctx, team, c.ID, err)
						return "", false, err
					}
					// An outdated runtime is not cached as ready: the next start,
					// even inside the warm TTL, must reconcile and retry the
					// sidecar refresh.
					if !sidecarOutdated && !contractStale {
						p.setWarm(team.ID, c.ID, warmImage)
					}
					if err := p.qualifyAgentCLI(ctx, c.ID); err != nil {
						p.evictWarm(team.ID)
						return "", false, err
					}
					emitProv(devcontainer.ProvisionEvent{Step: devcontainer.ProvStepReady, Status: devcontainer.ProvStatusCompleted, Detail: "reused running container", Tag: reusedImage})
					return c.ID, true, nil
				}
				// Verify bind-mount directories still exist (macOS /tmp is wiped on
				// reboot). /secrets is deliberately absent: it is a tmpfs with no
				// host dir, so a host-side check would force a recreate on every
				// restart.
				// Built through safepath.JoinUnder for the same reason as in
				// prepareCrewDirs: the barrier belongs at the join, not several
				// hundred lines up. A component that fails validation cannot name
				// an existing bind mount either, so it takes the same path as a
				// missing dir — recreate rather than reuse.
				bindsMissing := false
				for _, components := range [][]string{
					{"workspaces", team.ID},
					{team.ID},
					{"crews", team.ID},
				} {
					d, joinErr := safepath.JoinUnder(p.cfg.OutputBasePath, components...)
					if joinErr != nil {
						p.logger.Warn("unsafe crew bind-mount path, recreating container",
							"container", containerName, "error", joinErr)
						bindsMissing = true
						break
					}
					if _, statErr := os.Stat(d); os.IsNotExist(statErr) {
						bindsMissing = true
						break
					}
				}
				if bindsMissing {
					p.logger.Info("bind-mount dirs missing, recreating container", "container", containerName)
					if err := p.removeForReconcile(planCtx, c.ID, team.ID); err != nil {
						return "", false, err
					}
					break // fall through to create new container
				}
				// Admission control (#1668). Starting a stopped container puts
				// a network namespace and the container's pages back on the
				// host, so it is gated exactly like a create. The already-
				// running fast path above returns before reaching here and is
				// therefore free, which is the point.
				releaseSlot, admitErr := p.admitContainerStart(ctx, team, emitProv)
				if admitErr != nil {
					return "", false, admitErr
				}
				defer releaseSlot()

				if err := p.runtimeUseGate(team.ID).CheckInvalidatedUses(); err != nil {
					return "", false, err
				}
				if _, err := p.client.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
					return "", false, fmt.Errorf("start existing container: %w", err)
				}
				if err := p.ensureEgressFence(ctx, team, c.ID); err != nil {
					p.stopUnfenced(ctx, team, c.ID, err)
					return "", false, err
				}
				// Note: postStartCommand runs ONCE when the container is
				// freshly created (see the create-path call in
				// EnsureCrewRuntime). On warm restart of a stopped container,
				// the hooks already ran at create time and the changes were
				// persisted to the container filesystem — re-running them
				// would cause issues for non-idempotent commands (e.g.
				// "mysql start" would hit port conflicts, "mkdir /foo" would
				// fail on EEXIST).
				//
				// This is a deliberate deviation from the devcontainer spec's
				// "run on every start" semantics, but matches what most
				// template authors actually want. If a future use case needs
				// ephemeral hooks that re-run on each restart, add a
				// per-feature opt-in flag rather than flipping this default.
				p.setWarm(team.ID, c.ID, warmImage)
				if err := p.qualifyAgentCLI(ctx, c.ID); err != nil {
					p.evictWarm(team.ID)
					return "", false, err
				}
				emitProv(devcontainer.ProvisionEvent{Step: devcontainer.ProvStepReady, Status: devcontainer.ProvStatusCompleted, Detail: "restarted stopped container", Tag: reusedImage})
				return c.ID, true, nil
			}
		}
	}
	return "", false, nil
}

// containerLifecycle maps an inspected state to ContainerStatus's vocabulary.
//
// "stopped" and "error" are read as proof that nothing runs in the container
// any more, so neither is reported while it has a process. Podman clears
// Running as soon as a stop begins, up to the whole grace period before the
// process ends: 5.4.2 answers Status "stopping", 5.7.0 "running". The pid is
// the one field that tells both from an ended container. Docker keeps Running
// set until the end.
func containerLifecycle(s *container.State) string {
	switch {
	case s.Running || s.Paused:
		// Paused is a frozen cgroup: every process is there and goes on later.
		return "running"
	case s.Restarting, s.Pid > 0 && s.Status == container.StateCreated:
		return "creating"
	case s.Pid > 0:
		return "stopping"
	case s.Dead || s.OOMKilled:
		return "error"
	default:
		return "stopped"
	}
}

// stopSettleLimit bounds how long a crew start waits for its container to
// finish stopping: the longest grace period Crewship gives, plus the kill and
// the runtime's own cleanup after it.
const stopSettleLimit = (crewStopTimeoutSeconds + 10) * time.Second

// awaitContainerStop waits until a container that is being stopped has ended
// and returns its final inspect, or nil when it was removed. Podman refuses to
// start a container in that moment, and a second one under the same name is no
// answer either. seen is the state the caller met.
//
// A stop whose stopper died with the container's monitor never ends by itself:
// Podman keeps the state until somebody asks for another stop, and that one
// corrects it although it reports an error. So a stop that outlasts
// stopSettleLimit gets one more, unless the caller gave up first.
func (p *Provider) awaitContainerStop(ctx context.Context, id string, seen *container.State) (*container.InspectResponse, error) {
	limit := p.stopSettle
	if limit <= 0 {
		limit = stopSettleLimit
	}
	p.logger.Info("crew container is still stopping, waiting for its end", "container_id", provider.ShortID(id))
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for waitCtx.Err() == nil {
		select {
		case <-waitCtx.Done():
		case <-tick.C:
			// One failed look says nothing about the container: ask again.
			if last, done, err := p.stoppingContainer(waitCtx, id); err == nil && done {
				return last, nil
			}
		}
	}
	unfinished := func(cause error) error {
		err := fmt.Errorf("crew runtime %s is still stopping, try again once it has stopped", provider.ShortID(id))
		if cause != nil {
			err = fmt.Errorf("%w: %w", err, cause)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return nil, unfinished(err)
	}

	finishCtx, cancelFinish := context.WithTimeout(ctx, limit)
	defer cancelFinish()
	last, done, err := p.stoppingContainer(finishCtx, id)
	if err != nil || done {
		return last, err
	}
	// The id survives a restart. A container that was started since is being
	// stopped by somebody else now, and that stop has its own time.
	if seen == nil || last.State.StartedAt != seen.StartedAt || last.State.Pid != seen.Pid {
		return nil, unfinished(nil)
	}
	grace := crewStopTimeoutSeconds
	if _, err := p.client.ContainerStop(finishCtx, id, client.ContainerStopOptions{Timeout: &grace}); err != nil {
		p.logger.Warn("repeated stop of a stopping crew container reported an error", "container_id", provider.ShortID(id), "error", err)
	}
	last, done, err = p.stoppingContainer(finishCtx, id)
	if err == nil && !done {
		return nil, unfinished(nil)
	}
	return last, err
}

// stoppingContainer looks at a container once. done: it is not stopping any
// more; a nil inspect then means that it was removed.
func (p *Provider) stoppingContainer(ctx context.Context, id string) (last *container.InspectResponse, done bool, err error) {
	res, err := p.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
		return nil, true, nil
	case err != nil:
		return nil, false, fmt.Errorf("inspect stopping runtime: %w", err)
	case res.Container.State == nil || res.Container.State.Status == "":
		return nil, false, fmt.Errorf("%w: inspect stopping runtime %s: missing state", provider.ErrRuntimeImageUpdatePending, provider.ShortID(id))
	}
	return &res.Container, containerLifecycle(res.Container.State) != "stopping", nil
}

// crewContainerHoldsNoProcesses reports whether a container in this state can
// be torn down without destroying live process state — the precondition for
// the runtime-contract rebuild above, where the whole argument is that a
// rebuild at this moment costs nothing.
//
// An ALLOWLIST rather than `state != running`, because `!= running` is wrong
// for at least one real state and would be wrong again for any state added
// later. `docker pause` is a single write to cgroup.freeze: every process is
// still there, still holding its pages, merely unschedulable — so a paused
// container is a running container that cannot answer, and tearing it down
// kills exactly what tearing down a running one kills. `removing` is the
// daemon already deleting it, and racing that buys nothing. Anything this list
// does not name gets the report-and-leave-alone path, which is the failure
// direction that costs an operator a warning rather than a workload.
func crewContainerHoldsNoProcesses(state container.ContainerState) bool {
	switch state {
	case container.StateExited, container.StateDead, container.StateCreated:
		return true
	default:
		return false
	}
}

// ociRuntime resolves the OCI runtime handed to the daemon for crew
// containers: the configured default, overridden by CREWSHIP_RUNTIME, falling
// back to runc. Extracted so the runtime-contract digest asks the same
// question the create path does rather than restating the chain
// (runtime_contract.go).
func (p *Provider) ociRuntime() string {
	if v := os.Getenv("CREWSHIP_RUNTIME"); v != "" {
		return v
	}
	if p.cfg.DefaultRuntime != "" {
		return p.cfg.DefaultRuntime
	}
	return "runc"
}

// crewDirs holds the host-side bind-mount paths prepared for a crew
// container: the three mount roots plus the full list of directories
// created (mount roots and crewPath subdirs), in creation order.
type crewDirs struct {
	contractSnapshot bool // canonical paths for digest generation only
	crewID           string
	identities       []os.FileInfo
	output           string
	workspace        string
	crew             string
	all              []string
}

// prepareCrewDirs creates the host-side bind-mount directory tree for the
// crew and scrubs the legacy host-side secrets dir.
func (p *Provider) prepareCrewDirs(team provider.CrewConfig) (crewDirs, error) {
	p.logger.Debug("image ok, creating dirs")

	dirs, err := crewBindLayout(p.cfg.OutputBasePath, team.ID)
	if err != nil {
		return crewDirs{}, err
	}
	if err := os.MkdirAll(p.cfg.OutputBasePath, 0755); err != nil {
		return crewDirs{}, fmt.Errorf("create dir %s: %w", p.cfg.OutputBasePath, err)
	}
	pinned, err := p.pinCrewBinds(dirs, true)
	if err != nil {
		return crewDirs{}, fmt.Errorf("create crew bind directories: %w", err)
	}
	defer pinned.close()
	for _, dir := range pinned {
		info, err := dir.Stat(".")
		if err != nil {
			return crewDirs{}, fmt.Errorf("stat prepared crew bind: %w", err)
		}
		dirs.identities = append(dirs.identities, info)
	}

	// /secrets is an in-memory tmpfs now (see secretsTmpfsSpec) — no host
	// dir. Earlier versions bind-mounted OutputBasePath/secrets/<crew-id>,
	// which persisted cleartext credentials on the host disk; scrub any
	// leftover from that era so old secrets don't outlive the fix.
	// Best-effort: a failed removal is only the pre-existing exposure.
	legacySecretsPath, err := safepath.JoinUnder(p.cfg.OutputBasePath, "secrets", team.ID)
	if err != nil {
		return crewDirs{}, fmt.Errorf("legacy secrets dir: %w", err)
	}
	if err := os.RemoveAll(legacySecretsPath); err != nil {
		p.logger.Warn("could not remove legacy host-side secrets dir; cleartext credentials may remain on disk",
			"path", legacySecretsPath, "error", err)
	}

	return dirs, nil
}

// fixBindMountOwnership fixes ownership of the bind-mount dirs for the
// container user (1001:1001). The host process may not run as root, so
// os.Chown can fail. In that case we use a short-lived Docker container
// (running as root) to chown the bind-mount paths. Windows has no host-side
// chown at all (os.Chown always errors), so skip straight to the
// in-container path — Docker Desktop's file sharing surfaces uid mapping
// inside the VM, where chown works. If the helper fails, abort preparation.
// Making the directories world-writable cannot repair volume ownership.
//
// volumes are the crew's NAMED volumes (/home/agent, /opt/crew-tools).
// They are handled here, and only here, because nothing else in the tree
// can: a named volume takes its initial ownership from the image content
// at its mount point, so a volume whose mount point the image does not
// carry comes up root-owned 0755 — against a container that runs as 1001
// with CapDrop: ALL, where not even root can chown it afterwards. The
// agent then cannot write its own home or its own tools directory, and
// #1715's restore failed on exactly that: `tar: probe.txt: Cannot open:
// Permission denied` into a completely empty volume.
//
// The host-chown fast path above cannot cover them (a named volume has
// no host path the server process can reach portably), so the presence
// of volumes forces the init container even when the binds chowned
// cleanly on the host. That costs one short-lived container per crew
// container creation — not per start — which is noise next to the image
// work already happening around it.
//
// The volume chown is deliberately NOT recursive. The volume ROOT's
// ownership is what decides whether the agent can create entries in it;
// the files inside were written by the agent already. A recursive chown
// of a 1.6 GB /home/agent on every create would cost seconds for nothing.
func (p *Provider) fixBindMountOwnership(ctx context.Context, runtimeImage string, dirs crewDirs, volumes []string) error {
	pinned, err := p.pinCrewBinds(dirs, false)
	if err != nil {
		return fmt.Errorf("pin crew ownership directories: %w", err)
	}
	defer pinned.close()
	var hostErr error
	if goruntime.GOOS != "windows" && len(volumes) == 0 && !p.relabelCrewBinds() {
		for _, dir := range pinned {
			if err := dir.Chown(".", 1001, 1001); err != nil {
				hostErr = fmt.Errorf("change crew bind ownership on host: %w", err)
				break
			}
		}
		if hostErr == nil {
			return p.checkCrewBinds(dirs)
		}
	}
	if err := p.runOwnershipHelper(ctx, runtimeImage, dirs, volumes); err != nil {
		return errors.Join(hostErr, err)
	}
	return nil
}

// The caller holds the original directories open through cleanup.
func (p *Provider) runOwnershipHelper(ctx context.Context, runtimeImage string, dirs crewDirs, volumes []string) error {
	host, volTargets, err := p.ownershipHelperMounts(dirs, volumes)
	if err != nil {
		return err
	}
	chownCmd := buildChownInitCmd(dirs.all, dirs.crew, volTargets)
	// The runtime image's ENV carries the crew's containerEnv and the
	// helper mounts the agent's home at /mntvol/0: start it with the
	// confined-exec environment and an absolute shell, so the agent's
	// PATH or LD_PRELOAD cannot run its own file as root here.
	helperImage, helperEnv, err := p.privilegedHelperImage(ctx, runtimeImage)
	if err != nil {
		return fmt.Errorf("crew bind preparation: %w", err)
	}
	if err := p.checkCrewBinds(dirs); err != nil {
		return err
	}
	spans := phasetime.From(ctx)
	spans.Mark("ownership_prepare")
	initResp, initErr := dockerutil.CreateCrewContainer(ctx, p.client, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:      helperImage,
			User:       "0:0",
			Env:        helperEnv,
			Entrypoint: dockerutil.PrivilegedHelperCommand("/bin/sh", "-c", chownCmd),
		},
		HostConfig: host,
	})
	if initErr != nil {
		return errors.Join(fmt.Errorf("create crew ownership helper: %w", initErr), p.checkCrewBinds(dirs))
	}
	spans.Mark("ownership_create")
	id := initResp.ID
	if id == "" {
		return errors.New("crew ownership helper created without an ID")
	}
	// Create and Start are separate daemon requests. Never start a helper
	// with changed sources or force-remove a container we did not start.
	if err := p.checkCrewBinds(dirs); err != nil {
		return errors.Join(err, p.removeOwnershipHelper(ctx, id, false))
	}
	if _, err := p.client.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return errors.Join(fmt.Errorf("start crew ownership helper: %w", err), p.removeOwnershipHelper(ctx, id, true))
	}

	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	wait := p.client.ContainerWait(waitCtx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case result := <-wait.Result:
		if result.Error != nil {
			initErr = fmt.Errorf("ownership helper exited with status %d: %s", result.StatusCode, result.Error.Message)
		} else if result.StatusCode != 0 {
			initErr = fmt.Errorf("ownership helper exited with status %d", result.StatusCode)
		}
	case err := <-wait.Error:
		initErr = fmt.Errorf("wait for ownership helper: %w", err)
	case <-waitCtx.Done():
		initErr = waitCtx.Err()
	}
	cancel()
	spans.Mark("ownership_run")
	return errors.Join(initErr, p.removeOwnershipHelper(ctx, id, initErr != nil), p.checkCrewBinds(dirs))
}

func (p *Provider) removeOwnershipHelper(ctx context.Context, id string, force bool) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_, err := p.client.ContainerRemove(cleanup, id, client.ContainerRemoveOptions{Force: force})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove crew ownership helper %s: %w", id, err)
	}
	return nil
}

func (p *Provider) ownershipHelperMounts(dirs crewDirs, volumes []string) (*container.HostConfig, []string, error) {
	volTargets := make([]string, 0, len(volumes))
	var mounts []mount.Mount
	var binds []string
	if p.relabelCrewBinds() {
		// Label these roots before chown and before mounting the same
		// data as noexec/nosuid local volumes in the crew container.
		// shared and agents are already reachable beneath dirs.crew.
		for _, dir := range []string{dirs.output, dirs.workspace, dirs.crew} {
			bind, err := sharedCrewBind(p.cfg.OutputBasePath, dir, "/mnt"+dir, "rw")
			if err != nil {
				return nil, nil, err
			}
			binds = append(binds, bind)
		}
	} else {
		for _, dir := range dirs.all {
			mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: dir, Target: "/mnt" + dir})
		}
	}
	for i, name := range volumes {
		target := fmt.Sprintf("/mntvol/%d", i)
		volTargets = append(volTargets, target)
		mounts = append(mounts, mount.Mount{Type: mount.TypeVolume, Source: name, Target: target})
	}
	// No network: the helper only chowns. A network namespace costs a setup
	// and a teardown per crew container creation, which on rootless Podman
	// also brings up and tears down the rootless network namespace when no
	// other container is on the bridge.
	return &container.HostConfig{NetworkMode: "none", Mounts: mounts, Binds: binds}, volTargets, nil
}

// buildCrewContainerConfig assembles the container env (merging and
// expanding devcontainer containerEnv, applying the agent login PATH) and
// constructs the container.Config / container.HostConfig pair for the crew
// container create call.
func (p *Provider) buildCrewContainerConfig(ctx context.Context, team provider.CrewConfig, containerName, runtimeImage, runtime string, memoryMB int, cpus float64, dirs crewDirs) (*container.Config, *container.HostConfig, error) {
	// A crew on its own network resolves its services from /etc/hosts
	// (fixed addresses): under the egress fence the agent has no DNS.
	svcHosts, err := p.serviceExtraHosts(ctx, team)
	if err != nil {
		return nil, nil, fmt.Errorf("service hosts: %w", err)
	}
	p.logger.Debug("calling ContainerCreate", "image", runtimeImage, "name", containerName)
	env := []string{
		"CREWSHIP_CREW_ID=" + team.ID,
	}
	// Merge devcontainer containerEnv (from runtime config) if present.
	// These come from the committed cached image's devcontainer_config,
	// passed through from crew config. CREWSHIP_-prefixed keys are reserved
	// for platform-managed vars and silently skipped.
	if team.ContainerEnv != nil {
		for k, v := range team.ContainerEnv {
			if strings.HasPrefix(k, "CREWSHIP_") {
				continue
			}
			env = append(env, k+"="+v)
		}
	}
	// Expand ${VAR} references in env values against the image's default
	// ENV. Devcontainer features sometimes emit literals like
	// "PATH=/usr/local/cargo/bin:${PATH}" expecting the runtime to do
	// shell expansion at container start. Without this, Docker stores the
	// literal "${PATH}" string and the runtime PATH ends up missing
	// /usr/bin / /bin entirely (mkdir / touch / etc. all become exit 127).
	imgEnv, imgEnvErr := imageEnvMap(ctx, p.client, runtimeImage)
	if imgEnvErr == nil {
		env = expandContainerEnv(env, imgEnv)
	} else {
		needsExpansion := false
		for _, e := range env {
			if eq := strings.IndexByte(e, '='); eq > 0 && strings.Contains(e[eq+1:], "${") {
				needsExpansion = true
				break
			}
		}
		if needsExpansion {
			return nil, nil, fmt.Errorf("inspect image env for containerEnv expansion (%s): %w", runtimeImage, imgEnvErr)
		}
		p.logger.Warn("could not inspect image for env expansion — passing containerEnv literally",
			"image", runtimeImage, "error", imgEnvErr)
	}
	cfg, hostCfg, err := p.assembleCrewSpec(team, runtimeImage, runtime, memoryMB, cpus, dirs, env, imgEnv)
	if err != nil {
		return nil, nil, err
	}
	if hostCfg != nil {
		hostCfg.ExtraHosts = append(hostCfg.ExtraHosts, svcHosts...)
		// Crew-specific carry state must stay out of the canonical contract.
		carried, err := p.carriedMountsFor(team.ID, hostCfg.Mounts, hostCfg.Binds, hostCfg.Tmpfs)
		if err != nil {
			return nil, nil, err
		}
		if len(carried) != 0 {
			hostCfg.Mounts = append(hostCfg.Mounts, carried...)
			names := make([]string, 0, len(carried))
			for _, m := range carried {
				names = append(names, m.Source)
			}
			// For operators inspecting the container. Only the server-side
			// record is used to classify its volumes.
			cfg.Labels[crewCarriedVolumesLabel] = strings.Join(names, ",")
		}
	}
	// Stamp what this build asked for, so a container created by an older
	// build can be recognised as such later — the whole of #1642. Written
	// here rather than inside assembleCrewSpec because the digest is computed
	// by running assembleCrewSpec over a canonical crew, and a spec that
	// carried its own digest could not be hashed without hashing the hash.
	//
	// Empty digest = this provider could not compute its contract. Stamping
	// "" would make every container it creates read as drifted to a provider
	// that CAN compute one; leaving the label off says "unknown", which is
	// what it is.
	if digest := p.crewRuntimeContractDigest(); digest != "" {
		cfg.Labels[crewRuntimeContractLabel] = digest
	}
	// The sidecar this container mounts, so a later reconcile can tell it was
	// created before an upgrade replaced the binary (#3964). Same rule as the
	// contract digest: no hash, no label.
	if artifact := p.cfg.agentCLIArtifact; artifact != nil {
		cfg.Labels["crewship.agent-cli-sha256"] = artifact.SHA256
	}
	if h := p.mountedSidecarHash(); h != "" {
		cfg.Labels[crewSidecarHashLabel] = h
	}
	// Installation attribution is not runtime-contract drift: existing legacy
	// containers remain report-only until naturally replaced.
	cfg.Labels = resourcelifecycle.WithInstanceLabel(cfg.Labels, p.cfg.InstanceID)
	p.overrideImageLabels(ctx, runtimeImage, cfg)
	return cfg, hostCfg, nil
}

// assembleCrewSpec turns fully-resolved inputs into the crew container's
// Config/HostConfig pair. Split from buildCrewContainerConfig so the pair can
// also be built for a CANONICAL crew, with no daemon call and no filesystem
// access, which is what crewRuntimeContractDigest hashes (runtime_contract.go).
//
// Everything here is a pure function of its arguments plus the provider's own
// configuration. Anything needing the daemon — the image inspect behind
// imgEnv — happens in the caller and arrives as a parameter.
func (p *Provider) assembleCrewSpec(team provider.CrewConfig, runtimeImage, runtime string, memoryMB int, cpus float64, dirs crewDirs, env []string, imgEnv map[string]string) (*container.Config, *container.HostConfig, error) {
	pidsLimit := int64(200)
	// Set the agent exec PATH explicitly. A non-login `docker exec` (how the
	// agent CLI runs) inherits only the image ENV PATH, which omits the
	// /etc/profile.d additions devcontainer features make (e.g. pipx's
	// /usr/local/py-utils/bin where ansible lands) — so those tools surface as
	// "command not found". team.LoginPath is the real login PATH captured at
	// provision; absent that we prepend the well-known feature bin dirs. imgEnv
	// is nil when inspect failed; applyAgentLoginPath tolerates that.
	env = applyAgentLoginPath(env, team.LoginPath, imgEnv)
	// Locale/timezone defaults, applied last so anything the image or the
	// devcontainer containerEnv already declared wins (see crewDefaultEnv).
	env = applyDefaultEnv(env, imgEnv, crewDefaultEnv)
	stopTimeout := crewStopTimeoutSeconds
	containerCfg := &container.Config{
		Image: runtimeImage,
		User:  "1001:1001",
		Env:   env,
		// Labels, so the crew container is discoverable by something other
		// than its name. Every GC/discovery path today (FindCrewContainer,
		// PruneCrewRuntimes, the orphan reaper) is name-based and driven off
		// the crews table, which means a container whose DB row is gone —
		// crew deleted while the daemon was unreachable, DB restored from an
		// older backup, container_prefix changed — is invisible to all of
		// them while keeping its mounts, network and credentials. The sidecar
		// has carried the same label set since the H7 audit (sidecar.go).
		//
		Labels: map[string]string{
			"managed-by":    "crewship",
			crewKindLabel:   crewRuntimeKind,
			crewCrewLabel:   team.Slug,
			crewCrewIDLabel: team.ID,
			// …and one label set for what it is NOT (#1644). The provisioner
			// labels its scratch container crewship.temp=provision and commits
			// it into crewship-cache:<hash>; commit copies the source
			// container's labels into the image, and the daemon merges an image
			// label into every container started from it for any key the create
			// request leaves unset. A crew container therefore INHERITED
			// crewship.temp=provision and looked, to a label filter, exactly
			// like a leaked scratch container — which on 2026-07-20 cost a
			// healthy crew on crewship-dev, force-removed by the orphan sweeper
			// an hour into its life.
			//
			// The sweeper grew a name-based guard for that
			// (hasTempContainerName), and the name is still the authority for
			// deletion. This closes the hole a layer earlier so the guard is
			// belt-and-braces rather than the only thing standing between a
			// live crew and a GC pass: every present and future sweeper, ours
			// or an operator's `docker ps --filter`, now sees a crew container
			// that does not claim to be temporary.
			//
			// The empty string is a real value, not a no-op: the daemon's merge
			// is keyed on key PRESENCE, so an explicitly-empty value wins over
			// the image's. Measured on docker 29.3.0 — a container created with
			// `--label crewship.temp=` from an image labelled
			// crewship.temp=provision reports {"crewship.temp":""} and drops
			// out of `docker ps --filter label=crewship.temp=provision`. Note a
			// KEY-ONLY filter (`--filter label=crewship.temp`) still matches it,
			// which is the second reason the sweeper keeps deciding on the name.
			devcontainer.TempContainerLabelKey: "",
		},
		// Explicit stop grace period so a plain `docker stop`, a daemon
		// shutdown and the restart policy all use the same window
		// StopCrewRuntime passes by hand, instead of Docker's 10 s default.
		StopTimeout: &stopTimeout,
		// Health checking off. There used to be a probe — `test -f
		// /workspace/.ready` every 30 s — and it was a tautology: /workspace
		// is a host-persistent bind, so entrypoint.sh's marker outlives the
		// container that wrote it and a freshly created container reports
		// healthy at t=0 without having booted anything. Nothing read the
		// answer either: ContainerStatus below switches on State.Running /
		// Restarting / Dead / OOMKilled and never touches State.Health
		// (waitSidecarHealthy, the repo's only State.Health reader, is scoped
		// to sidecars). It cost one container exec per crew per 30 s — at 50
		// crews, ~1.7 execs/s of pure daemon load — and bought nothing.
		//
		// Test: ["NONE"] and not a nil/omitted field. Per the image spec
		// (docker-image-spec HealthcheckConfig.Test) an absent or empty Test
		// means INHERIT, so leaving the field off hands health checking back
		// to the image's own HEALTHCHECK directive — common on app images and
		// several devcontainer bases. PID 1 here is `exec sleep infinity`, so
		// an inherited `HEALTHCHECK CMD curl -f localhost:3000/health` never
		// passes: the crew sits at "Up N hours (unhealthy)" forever and the
		// per-crew exec load comes back on the image's interval, which may be
		// far tighter than the 30 s we removed. ["NONE"] is the only value
		// that disables it (#1636).
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
	}
	// Force the bind-mounted entrypoint.sh so custom base images (debian,
	// ubuntu) use our init script instead of their default (typically
	// /bin/sh). Clear Cmd because the entrypoint ends with `exec sleep
	// infinity` — no CMD needed. Paths are guaranteed non-empty by
	// buildMounts below (it errors out otherwise).
	containerCfg.Entrypoint = []string{"/usr/local/bin/entrypoint.sh"}
	containerCfg.Cmd = nil
	crewMounts, err := p.buildMounts(team.ID, team.Slug, dirs.workspace, dirs.output, dirs.crew)
	if err != nil {
		return nil, nil, err
	}
	crewMounts, binds, err := p.crewRuntimeBinds(crewMounts, dirs.contractSnapshot)
	if err != nil {
		return nil, nil, err
	}
	// Feature- and config-declared mounts (configuredMounts).
	runtimeMounts := append([]mount.Mount(nil), crewMounts...)
	extraMounts, err := p.configuredMounts(team)
	if err != nil {
		return nil, nil, err
	}
	crewMounts = append(crewMounts, extraMounts...)

	// Build base HostConfig. Privileged features (DinD etc.) require
	// dropping the default no-new-privileges and relaxing capability drops.
	securityOpt := []string{"no-new-privileges"}
	// NET_RAW used to be added unconditionally — it lets a process open
	// AF_PACKET sockets, which is a DNS-tunneling exfil primitive (carry
	// stolen secrets out via base64-encoded subdomain lookups against an
	// attacker DNS server, even when the egress allowlist blocks every
	// other domain). Removed from the default set; features that
	// genuinely need ICMP / raw sockets (network debugging utilities)
	// can opt in via team.CapAdd, which the devcontainer features parser
	// restricts to an explicit allowlist (NET_BIND_SERVICE today; add
	// NET_RAW to the allowlist there if a real use case appears).
	capAdd := []string{}
	readonlyRoot := true
	if team.Privileged {
		// Privileged mode implies the security restrictions we normally
		// enforce are unnecessary (and actually incompatible — dockerd
		// can't run under no-new-privileges with ReadOnlyRootFS).
		securityOpt = nil
		readonlyRoot = false
	}
	// Additional feature-declared capabilities/security opts are appended
	// after the defaults; Docker dedupes capAdd server-side.
	capAdd = append(capAdd, team.CapAdd...)
	securityOpt = append(securityOpt, team.SecurityOpt...)

	memoryBytes := int64(memoryMB) * 1024 * 1024
	// Swap off. Docker defaults MemorySwap to 2x Memory when it is left unset,
	// so a crew configured for 4 GiB silently gets 4 GiB of RAM PLUS 4 GiB of
	// swap. That trade is wrong here: a clean OOM kill is a bounded, reportable
	// failure, whereas swapping turns it into minutes of thrash that degrades
	// every co-resident crew on the same host. MemorySwap == Memory is Docker's
	// documented way to say "no swap"; swappiness 0 additionally stops the
	// kernel from paging out anonymous memory under host pressure.
	// MemorySwappiness only on cgroup v1, where the knob exists at all. On v2
	// there is no memory.swappiness file and the runtimes disagree about how to
	// say so: docker 28.0.4 accepts the create and warns "Memory swappiness
	// discarded" (a warning nothing was reading until #1672), while podman
	// 6.0.2 accepts the create and then fails the START with `crun: cannot set
	// memory swappiness with cgroupv2` — leaving a container that exists, is
	// configured, and can never run. Both observed, not inferred.
	//
	// Nothing is lost by omitting it: swap is off because MemorySwap == Memory,
	// which is honoured on both generations, and on v2 swappiness was never in
	// effect on any runtime — docker simply declined to make that visible.
	//
	// An unknown cgroup version is treated as "not v1" deliberately; see
	// detectCgroupVersion.
	var memorySwappinessPtr *int64
	if p.cgroupVersion == "1" {
		memorySwappiness := int64(0)
		memorySwappinessPtr = &memorySwappiness
	}
	// /dev/shm and /tmp are tmpfs, so their contents are unswappable shmem
	// charged to the memory cgroup we just closed swap on — their caps have to
	// be derived from the same budget rather than set as free-standing
	// constants. crewTmpfsSizes owns the arithmetic and the reasoning.
	shmSize, tmpTmpfsSize := crewTmpfsSizes(memoryBytes)
	// The contract snapshot represents the instance. Keep the synthetic
	// crew out of network selection so a rollout or rollback only triggers
	// the per-crew network drift check above.
	networkName := p.cfg.Network
	if !dirs.contractSnapshot {
		networkName = p.crewNetworkFor(team.ID, team.Slug)
	}
	hostConfig := &container.HostConfig{
		Runtime:        runtime,
		ReadonlyRootfs: readonlyRoot,
		Privileged:     team.Privileged,
		// Init unconditionally. PID 1 is `exec sleep infinity`
		// (scripts/entrypoint.sh), which never calls wait(), and the sidecar is
		// launched as `… &` inside an `sh -c` exec so it is ALWAYS reparented
		// onto PID 1. Every such orphan becomes a permanent zombie counting
		// against PidsLimit below — a monotonic leak that ends in `fork:
		// Resource temporarily unavailable` for the whole crew. This used to be
		// boolPtrIf(team.Init), i.e. on only when a devcontainer feature asked
		// for it, which for essentially every real crew meant off. team.Init is
		// still carried on CrewConfig because the provisioner's
		// requirements-comparison reads it; it just no longer gates this.
		Init:        &crewInitAlways,
		SecurityOpt: securityOpt,
		CapDrop:     []string{"ALL"},
		CapAdd:      capAdd,
		// Supplementary groups for every exec in this container — the only
		// mechanism that works given the `User: "1001:1001"` colon form. See
		// crewGroupGID / sidecarGroupGID.
		GroupAdd: []string{crewGroupGID, sidecarGroupGID},
		// ExtraHosts makes host.docker.internal resolve to the Docker host
		// on both macOS and Linux, enabling containers to reach crewshipd
		// for assignment IPC calls via the sidecar.
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
		// Restart policy and /dev/shm sizing — parity with the sidecar, which
		// has had a restart policy since the H7 audit (sidecar.go). on-failure
		// with a bounded retry count so a container whose PID 1 dies comes back
		// without a crash-looping container pinning a CPU forever.
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 3},
		ShmSize:       shmSize,
		Resources: container.Resources{
			Memory:           memoryBytes,
			MemorySwap:       memoryBytes,
			MemorySwappiness: memorySwappinessPtr,
			NanoCPUs:         int64(cpus * 1e9),
			PidsLimit:        &pidsLimit,
			Ulimits:          crewUlimits(),
		},
		Mounts: crewMounts,
		Binds:  binds,
		Tmpfs: map[string]string{
			// noexec,nosuid mirrors /secrets (secretsTmpfsSpec) — cheap
			// defense-in-depth: rw still permits staging a file here, but
			// noexec blocks execve()-ing it directly and nosuid strips any
			// setuid/setgid bit. Every script step and tmux exec wrapper
			// invokes files under /tmp via an explicit interpreter
			// (`sh <path>`, `bash <path>`, …), never execve()s them
			// directly, so noexec does not break those paths.
			//
			// size is in bytes and scales with the memory limit alongside
			// ShmSize above; see crewTmpfsSizes.
			"/tmp": fmt.Sprintf("rw,noexec,nosuid,size=%d", tmpTmpfsSize),
			// In-memory /secrets. On Docker it is owned by the agent UID and
			// must ride here rather than the Mounts API, which rejects uid/gid
			// TmpfsOptions. On Podman the same directives are rejected on BOTH
			// paths and every crew container failed at create until this became
			// runtime-aware — see secretsTmpfsSpecFor and secretsTmpfsSpecPodman.
			"/secrets": secretsTmpfsSpecFor(p.detected.Runtime),
		},
		NetworkMode: container.NetworkMode(networkName),
	}
	if err := checkConfiguredTargets(extraMounts, runtimeMounts, binds, hostConfig.Tmpfs); err != nil {
		return nil, nil, fmt.Errorf("crew %s: %w", team.ID, err)
	}
	return containerCfg, hostConfig, nil
}

// runByoiSidecarCheck runs the bind-mounted sidecar binary with --version
// inside the freshly started container so an ABI mismatch (musl base vs.
// glibc sidecar) surfaces as a clear error. The WithTimeout's cancel is
// released as soon as the check returns rather than leaking until
// EnsureCrewRuntime itself returns (which may be much later — post-start
// hooks, etc.). Exec setup/poll failures are tolerated (return nil); only a
// non-zero exit from the binary itself fails the check.
func (p *Provider) runByoiSidecarCheck(ctx context.Context, containerID, image string) error {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd, env, err := dockerutil.ConfineExec("0:0", []string{"/usr/local/bin/crewship-sidecar", "--version"}, nil)
	if err != nil {
		return nil
	}
	// A custom image that sets a presence-only loader variable makes every
	// privileged step a silent no-op, this check included: refuse it here,
	// at start, with the reason.
	if err := p.checkConfinedExecContainerEnv(checkCtx, containerID); errors.Is(err, dockerutil.ErrPresenceLoaderEnv) {
		return fmt.Errorf("custom base image %q: %w", image, err)
	}
	execCfg := client.ExecCreateOptions{
		Cmd:          cmd,
		Env:          env,
		User:         "0:0",
		AttachStdout: true,
		AttachStderr: true,
	}
	ex, execErr := p.client.ExecCreate(checkCtx, containerID, execCfg)
	if execErr != nil {
		return nil
	}
	if _, startErr := p.client.ExecStart(checkCtx, ex.ID, client.ExecStartOptions{}); startErr != nil {
		return nil
	}
	// Poll exit code briefly.
	exitCode, stillRunning, ierr := p.waitExecExit(checkCtx, ex.ID, 20)
	if ierr != nil || stillRunning {
		return nil
	}
	if exitCode != 0 {
		p.logger.Error("sidecar binary incompatible with container libc — " +
			"host-built sidecar expects glibc; Alpine/musl bases must use a glibc-compatible image")
		return fmt.Errorf("sidecar sanity check failed (exit %d) — custom base image %q is likely musl-based or missing glibc symbols; use a glibc base (debian, ubuntu, mcr devcontainers)", exitCode, image)
	}
	return nil
}

// forceTeardown stops a crew container with a 10-second grace period,
// force-removes it and drops the crew's warm-cache entry. Removal failures
// stop reconciliation so callers do not report a failed teardown as success.
//
// Volumes are never removed with the container (removeReplacedContainer):
// the image's anonymous volumes may be carried and named volumes detached.
// The bind-backed noexec volume records for /workspace, /output and /crew
// (see noexecBindMount, #1400) are removed by name afterwards; removing one
// drops only its metadata record, never the host `device` directory.
func (p *Provider) forceTeardown(ctx context.Context, containerID, crewID string) error {
	// Docker may remove the container but report a volume-cleanup error.
	// Invalidate readiness even on failure; the next attempt must inspect.
	p.evictWarm(crewID)
	inspect, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	c := inspect.Container
	if err := p.verifyReplacementVolumes(ctx, c.Mounts, crewID, crewSlugFromInspect(c.Config)); err != nil {
		return err
	}
	// Forced path: a bounded drain that never blocks the teardown.
	_ = p.drainGatewayAudit(ctx, containerID, false)
	timeout := 10
	if _, err := p.client.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout}); err != nil && !cerrdefs.IsNotFound(err) {
		// Force removal is still permitted for crash recovery if graceful
		// stop failed. The remove result decides whether recreation is safe.
		p.logger.Warn("stop runtime before forced removal failed", "container", containerID, "error", err)
	}
	if err := p.removeReplacedContainer(ctx, containerID, crewID, true, c.Mounts); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove runtime: %w", err)
	}
	p.forgetFenced(containerID)
	return nil
}

// errExecExitUnknown reports an exec the engine marked stopped without ever
// recording its exit code within the poll cap.
var errExecExitUnknown = errors.New("exec stopped but the engine did not record its exit code")

// waitExecExit polls ContainerExecInspect for execID every 50ms until the
// exec stops with a recorded exit code or maxPolls polls have been made. It
// returns the exit code once known, stillRunning=true when the poll cap was hit
// while the exec was still running, errExecExitUnknown when the engine kept
// reporting a stopped exec with no code, or the first inspect error.
func (p *Provider) waitExecExit(ctx context.Context, execID string, maxPolls int) (exitCode int, stillRunning bool, err error) {
	unknown := false
	for i := 0; i < maxPolls; i++ {
		inspect, ierr := p.client.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		if ierr != nil {
			return 0, false, ierr
		}
		// Podman can report a stopped session with exit code -1 before it
		// records the real code. No process exits negative; keep polling.
		if !inspect.Running && inspect.ExitCode >= 0 {
			return inspect.ExitCode, false, nil
		}
		unknown = !inspect.Running
		if i+1 < maxPolls {
			select {
			case <-ctx.Done():
				return 0, false, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	if unknown {
		p.logger.Warn("exec stopped without a recorded exit code", "exec", provider.ShortID(execID))
		return 0, false, errExecExitUnknown
	}
	return 0, true, nil
}

// runPostStartCommands executes each post-start hook sequentially as the
// agent user (UID 1001). Per-command timeout is 60 s. Non-fatal: a failing
// hook is logged as a warning and we move on — agents can retry their own
// logic.
func (p *Provider) runPostStartCommands(ctx context.Context, containerID string, cmds []string) {
	if len(cmds) == 0 {
		return
	}
	for _, cmd := range cmds {
		runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		// strict mode — fail loud on first error, matches install.sh behavior.
		execCfg := client.ExecCreateOptions{
			Cmd:          []string{"bash", "-lc", "set -e\n" + cmd},
			User:         "1001:1001",
			Env:          []string{"HOME=/home/agent", "USER=agent"},
			AttachStdout: true,
			AttachStderr: true,
		}
		// Same fence checks as Exec (#1368): a hook — /crew/init.sh is
		// agent-writable — must not run in a start the fence was not
		// confirmed for.
		fence, err := p.guardFencedExec(runCtx, containerID)
		if err != nil {
			cancel()
			p.logger.Warn("postStartCommand refused: egress fence not confirmed",
				"container", provider.ShortID(containerID), "cmd", cmd, "error", err)
			return
		}
		ex, err := p.client.ExecCreate(runCtx, containerID, execCfg)
		if err != nil {
			cancel()
			p.logger.Warn("postStartCommand exec create failed",
				"container", provider.ShortID(containerID), "cmd", cmd, "error", err)
			continue
		}
		if err := p.fenceBeforeStart(runCtx, fence); err != nil {
			cancel()
			p.logger.Warn("postStartCommand refused: container restarted", "container", provider.ShortID(containerID), "error", err)
			return
		}
		if _, err := p.client.ExecStart(runCtx, ex.ID, client.ExecStartOptions{}); err != nil {
			cancel()
			p.logger.Warn("postStartCommand exec start failed",
				"container", provider.ShortID(containerID), "cmd", cmd, "error", err)
			continue
		}
		if err := p.fenceAfterStart(runCtx, fence); err != nil {
			cancel()
			return
		}
		// Poll exit code briefly; cap at ~60s total via runCtx timeout.
		exitCode, stillRunning, ierr := p.waitExecExit(runCtx, ex.ID, 1200) // 1200 * 50ms = 60s
		switch {
		case ierr != nil:
			p.logger.Warn("postStartCommand result unknown",
				"container", provider.ShortID(containerID), "cmd", cmd, "error", ierr)
		case stillRunning:
			p.logger.Warn("postStartCommand still running after 60s",
				"container", provider.ShortID(containerID), "cmd", cmd)
		default:
			if exitCode != 0 {
				p.logger.Warn("postStartCommand exited non-zero",
					"container", provider.ShortID(containerID), "cmd", cmd, "exit_code", exitCode)
			} else {
				p.logger.Debug("postStartCommand completed",
					"container", provider.ShortID(containerID), "cmd", cmd)
			}
		}
		cancel()
	}
}

// shellQuote wraps s in single quotes for safe interpolation into a
// `sh -c "..."` command string. Inside single quotes the shell treats every
// character literally, so the only thing that needs special handling is an
// embedded single quote, expressed via the classic close-quote / escaped
// literal-quote / reopen-quote idiom. This neutralises spaces, ;, |, &,
// $(...), backticks, redirections and every other metacharacter. Crew IDs are
// server-generated CUIDs today, but quoting here makes the command robust if a
// path component ever becomes user-influenced.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildChownInitCmd assembles the root-owned init container's shell command
// that fixes bind-mount ownership for the container user (1001:1001) and then
// re-flips .memory subtrees to the sidecar group (1002). A shell is genuinely
// required: the command chains `find` invocations (with -name/-path globs) and
// sequential volume updates. Every interpolated filesystem path is run through
// shellQuote so the command does exactly what it did before for a normal path,
// while no path component can inject shell syntax. See Issue #530 for the
// .memory ownership rationale.
// volumeTargets are the in-init-container mount points of the crew's
// NAMED volumes. Their roots get a non-recursive chown + chmod 755 so the
// agent can create entries in them — see fixBindMountOwnership for why
// nothing else in the tree is able to do this, and why it is not -R. The
// shell must stop on any failed ownership change before a later chmod
// can mask it, on both Docker and Podman.
func buildChownInitCmd(allDirs []string, crewPath string, volumeTargets []string) string {
	mnt := func(p string) string { return shellQuote("/mnt" + p) }

	chownCmd := "set -e"
	if len(allDirs) > 0 {
		chownCmd += "; chown -R 1001:1001"
		for _, dir := range allDirs {
			chownCmd += " " + mnt(dir)
		}
		chownCmd += " ; " + memory.MemoryOwnershipCmd(mnt(crewPath))
	}
	for _, target := range volumeTargets {
		chownCmd += ` ; chown 1001:1001 ` + shellQuote(target) + ` ; chmod 755 ` + shellQuote(target)
	}
	return chownCmd
}

// StopCrewRuntime gracefully stops a crew container with a 30-second timeout.
func (p *Provider) StopCrewRuntime(ctx context.Context, containerID string) error {
	return p.stopCrewRuntime(ctx, containerID, crewStopTimeoutSeconds)
}

// StopRevokedNetworkRuntime ends access without waiting for live runs. The
// final stop is serialized with setup so an absent container cannot confirm
// revocation while an earlier setup is still about to start it.
func (p *Provider) StopRevokedNetworkRuntime(ctx context.Context, crewID, slug string) error {
	gate := p.runtimeUseGate(crewID)
	gate.InvalidateUses()
	name := p.CrewContainerName(crewID, slug)
	lock := p.lockForCrew(crewID)
	if !lock.tryLock() {
		// Interrupt any live runtime immediately, even when setup is busy.
		// This attempt cannot confirm revocation until setup has quiesced.
		_ = p.stopRevokedCrewContainers(ctx, crewID, name)
		if err := lock.lock(ctx); err != nil {
			return err
		}
	}
	defer lock.unlock()
	gate.InvalidateUses()
	p.evictWarm(crewID)
	return p.stopRevokedCrewContainers(ctx, crewID, name)
}

func (p *Provider) stopRevokedCrewContainers(ctx context.Context, crewID, name string) error {
	var stops sync.WaitGroup
	var errMu sync.Mutex
	var stopErrs []error
	recordError := func(err error) {
		errMu.Lock()
		stopErrs = append(stopErrs, err)
		errMu.Unlock()
	}
	stop := func(id string) {
		stops.Go(func() {
			if err := p.stopCrewRuntime(ctx, id, 1); err != nil && !cerrdefs.IsNotFound(err) {
				recordError(err)
			}
		})
	}

	// A slug edit can leave a runtime under the previous name. Confirm stop
	// for every runtime with this crew's immutable installation/crew labels.
	// Issue stops independently so one slow audit drain or stop does not
	// consume the revocation deadline before the other runtimes are tried.
	stop(name)
	if p.cfg.InstanceID != "" {
		filters := make(client.Filters).Add("label", crewCrewIDLabel+"="+crewID)
		listed, err := p.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
		if err != nil {
			recordError(fmt.Errorf("list crew runtimes for revocation: %w", err))
		}
		for _, c := range listed.Items {
			if c.Labels[resourcelifecycle.InstanceLabel] != p.cfg.InstanceID || c.Labels[crewCrewIDLabel] != crewID ||
				c.Labels[crewKindLabel] != crewRuntimeKind || slices.ContainsFunc(c.Names, func(alias string) bool {
				return strings.TrimPrefix(alias, "/") == name
			}) {
				continue
			}
			stop(c.ID)
		}
	}
	stops.Wait()
	return errors.Join(stopErrs...)
}

// stopIdleCrewRuntime stops a runtime whose idleness the caller confirmed
// under the crew's exclusive gate; see idleCrewStopTimeoutSeconds.
func (p *Provider) stopIdleCrewRuntime(ctx context.Context, containerID string) error {
	return p.stopCrewRuntime(ctx, containerID, idleCrewStopTimeoutSeconds)
}

func (p *Provider) stopCrewRuntime(ctx context.Context, containerID string, timeout int) error {
	// The audit spool dies with the container's tmpfs: store it first, and
	// keep the runtime running when it cannot be stored (gateway_audit_drain.go).
	if err := p.drainGatewayAudit(ctx, containerID, true); err != nil {
		return fmt.Errorf("stop crew runtime %s: %w", provider.ShortID(containerID), err)
	}
	p.evictWarmContainer(containerID)
	if _, err := p.client.ContainerStop(ctx, containerID, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
		return fmt.Errorf("stop crew runtime %s: %w", provider.ShortID(containerID), err)
	}
	return nil
}

// RemoveCrewRuntime forcefully removes a crew container. A running one has
// its MCP gateway audit spool drained first; see gateway_audit_drain.go.
func (p *Provider) RemoveCrewRuntime(ctx context.Context, containerID string) error {
	if err := p.drainGatewayAudit(ctx, containerID, true); err != nil {
		return fmt.Errorf("remove crew runtime %s: %w", provider.ShortID(containerID), err)
	}
	p.forgetFenced(containerID)
	p.evictWarmContainer(containerID)
	if _, err := p.client.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("remove crew runtime %s: %w", provider.ShortID(containerID), err)
	}
	return nil
}

// ContainerStatus inspects a container and returns its current state
// (running/creating/stopping/stopped/error). See containerLifecycle.
func (p *Provider) ContainerStatus(ctx context.Context, containerID string) (*provider.ContainerStatus, error) {
	inspectResult, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil, fmt.Errorf("container inspect: %w: %s", provider.ErrContainerNotFound, containerID)
		}
		return nil, fmt.Errorf("container inspect: %w", err)
	}
	inspect := inspectResult.Container
	if inspect.State == nil {
		return nil, fmt.Errorf("container inspect: %s reported no state", containerID)
	}
	state := containerLifecycle(inspect.State)

	// The limits this container actually runs under, from the same inspect —
	// the EFFECTIVE half of the configured-vs-effective gap (#1681). Reported,
	// never compared here: this function has the container and not the crew,
	// and whoever holds the crew's configuration does the comparing.
	memoryMB, cpus := containerCrewLimits(inspect.HostConfig)

	return &provider.ContainerStatus{
		ID:      containerID,
		State:   state,
		Uptime:  inspect.State.StartedAt,
		ImageID: inspect.Image,
		// Free: the inspect above already carries the label, so reporting
		// whether this container predates the current container
		// configuration costs no extra daemon call (#1642).
		RuntimeContract: p.runtimeContractStatus(inspect.Config),
		MemoryMB:        memoryMB,
		CPUs:            cpus,
	}, nil
}

// ContainerStats returns CPU and memory usage metrics for a running container.
func (p *Provider) ContainerStats(ctx context.Context, containerID string) (*provider.ContainerMetrics, error) {
	// IncludePreviousSample keeps the daemon's two-sample (1s apart)
	// collection so PreCPUStats is populated and CPUPercent stays a 1s
	// delta. Without it, moby v2's Stream:false defaults to one-shot mode:
	// PreCPUStats comes back zeroed and the >=0 wraparound guard below
	// would silently turn CPUPercent into a cumulative since-start average.
	resp, err := p.client.ContainerStats(ctx, containerID, client.ContainerStatsOptions{
		Stream:                false,
		IncludePreviousSample: true,
	})
	if err != nil {
		return nil, fmt.Errorf("container stats: %w", err)
	}
	defer resp.Body.Close()
	var stats container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return nil, fmt.Errorf("decode stats: %w", err)
	}
	var cpuPct float64
	// Guard against uint64 counter wraparound
	if stats.CPUStats.CPUUsage.TotalUsage >= stats.PreCPUStats.CPUUsage.TotalUsage &&
		stats.CPUStats.SystemUsage >= stats.PreCPUStats.SystemUsage {
		cpuDelta := float64(stats.CPUStats.CPUUsage.TotalUsage - stats.PreCPUStats.CPUUsage.TotalUsage)
		sysDelta := float64(stats.CPUStats.SystemUsage - stats.PreCPUStats.SystemUsage)
		if sysDelta > 0 && cpuDelta >= 0 {
			numCPUs := float64(stats.CPUStats.OnlineCPUs)
			if numCPUs == 0 {
				numCPUs = float64(len(stats.CPUStats.CPUUsage.PercpuUsage))
			}
			if numCPUs == 0 {
				numCPUs = 1
			}
			cpuPct = (cpuDelta / sysDelta) * numCPUs * 100.0
		}
	}
	memUsed := int64(stats.MemoryStats.Usage - stats.MemoryStats.Stats["cache"])
	if memUsed < 0 {
		memUsed = int64(stats.MemoryStats.Usage)
	}
	memLimit := int64(stats.MemoryStats.Limit)
	var memPct float64
	if memLimit > 0 {
		memPct = float64(memUsed) / float64(memLimit) * 100.0
	}
	var netRx, netTx int64
	for _, iface := range stats.Networks {
		netRx += int64(iface.RxBytes)
		netTx += int64(iface.TxBytes)
	}
	return &provider.ContainerMetrics{
		CPUPercent: cpuPct, MemoryUsed: memUsed, MemoryLimit: memLimit,
		MemoryPct: memPct, NetRx: netRx, NetTx: netTx,
		PIDs: int(stats.PidsStats.Current), Timestamp: time.Now().UTC(),
	}, nil
}
