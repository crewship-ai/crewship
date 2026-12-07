package api

// Orphan-resource garbage collection: stale temp containers from
// crashed provision runs, plus unreferenced crewship-cache:* images and
// intermediate crewship-feat:* BuildKit feature images.
// Extracted from crew_provisioning.go for readability.

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
)

// without standing up a real Docker daemon. Satisfied by *docker.Client.
type orphanGCClient interface {
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerRemove(ctx context.Context, containerID string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ImageList(ctx context.Context, options client.ImageListOptions) (client.ImageListResult, error)
	ImageRemove(ctx context.Context, imageID string, options client.ImageRemoveOptions) (client.ImageRemoveResult, error)
}

// ProvisioningHandler provides endpoints for the devcontainer feature catalog

const (
	tempContainerMaxAge = 1 * time.Hour
	orphanGCInterval    = 30 * time.Minute
	orphanGCSweepCap    = 200 // defensive — don't stall on pathological state

	// cacheImageMinAge is a safety window: a crewship-cache:* image younger
	// than this is skipped by the orphan sweeper even if no crew row points
	// at it. Rationale — Provision() writes the DB row AFTER `docker commit`.
	// Between those two steps (seconds at most) the image legitimately looks
	// "unreferenced". A 5-minute floor is many orders of magnitude larger
	// than the actual race window, at zero operational cost.
	cacheImageMinAge = 5 * time.Minute

	// cacheGCAutoDeleteEnv gates destructive removal of unreferenced
	// crewship-cache:* images AND intermediate crewship-feat:* BuildKit feature
	// images. Default (unset/false) is log-only — an operator has to opt in to
	// deletion because dropping an image someone just built locally is
	// surprising.
	cacheGCAutoDeleteEnv = "CREWSHIP_CACHE_GC_AUTODELETE"
)

// runStartupAndPeriodicGC performs one sweep at process startup and then

func (h *ProvisioningHandler) reconcileImageReferences(ctx context.Context) {
	h.reconcileImageReferencesRetaining(ctx, deletedCrewImageRetention)
}

// reconcileImageReferencesRetaining releases pins whose image no selection
// needs, keeping a deleted crew's selections for deletedRetention.
func (h *ProvisioningHandler) reconcileImageReferencesRetaining(ctx context.Context, deletedRetention time.Duration) {
	h.mu.RLock()
	references := h.imageReferences
	h.mu.RUnlock()
	if references == nil {
		return
	}
	writer, ok := quiesce.Enter(ctx)
	if !ok {
		return
	}
	defer writer.Leave()
	ctx, cancel := context.WithTimeout(writer.Context(), 30*time.Second)
	defer cancel()
	err := references.Reconcile(ctx, resourcelifecycle.Images(h.db), func(ctx context.Context) ([]resourcelifecycle.ImageReference, error) {
		return resourcelifecycle.SelectedImageReferencesRetaining(ctx, h.db, h.gcNow(), deletedRetention)
	})
	h.mu.Lock()
	if err == nil {
		h.lastCompleteReferenceSweep = time.Now().UTC()
	}
	last := h.lastCompleteReferenceSweep
	h.mu.Unlock()
	var lastComplete any
	if !last.IsZero() {
		lastComplete = last
	}
	if err != nil {
		var partial *dockerprovider.ReferenceSweepError
		var deferred any // unknown if the inventory itself failed
		if errors.As(err, &partial) {
			deferred = partial.Deferred
		}
		h.logger.Warn("environment reference reconciliation incomplete", "deferred", deferred, "last_complete", lastComplete, "error", err)
		return
	}
	h.logger.Debug("environment reference reconciliation complete", "deferred", 0, "last_complete", lastComplete)
}

func (h *ProvisioningHandler) runStartupAndPeriodicGC(ctx context.Context) {
	// Startup sweep — tolerate failures (Docker may not yet be reachable).
	h.reconcileImageReferences(ctx)
	h.sweepOrphanTempContainers(ctx)
	h.sweepOrphanCacheImages(ctx)
	h.reclaimImageStorage(ctx)

	ticker := time.NewTicker(orphanGCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.gcWake:
			h.reconcileImageReferences(ctx)
			h.sweepOrphanCacheImages(ctx)
			h.reclaimImageStorage(ctx)
		case <-ticker.C:
			h.reconcileImageReferences(ctx)
			h.sweepOrphanTempContainers(ctx)
			h.sweepOrphanCacheImages(ctx)
			h.reclaimImageStorage(ctx)
		}
	}
}

// sweepOrphanTempContainers removes temp containers created by the provisioner
// that have outlived a full provisioning run (tempContainerMaxAge). A normal
// run cleans up via defer; this sweeper only catches the crash/SIGKILL path.
// Filtered by the Provisioner's label so we never touch unrelated containers.

// hasTempContainerName reports whether any of a container's names marks it
// as a provisioner scratch container. Docker reports names with a leading
// slash, and a container can carry several.
func hasTempContainerName(names []string) bool {
	for _, n := range names {
		if strings.HasPrefix(strings.TrimPrefix(n, "/"), devcontainer.TempContainerNamePrefix) {
			return true
		}
	}
	return false
}

func (h *ProvisioningHandler) sweepOrphanTempContainers(ctx context.Context) {
	if h.gcClient == nil {
		return
	}
	start := time.Now()
	labelFilter := devcontainer.TempContainerLabelKey + "=" + devcontainer.TempContainerLabelValue
	// Filter by name as well as label, so orphanGCSweepCap is spent on
	// plausible candidates. The label alone matches every crew container on
	// the host (it rides in on the cache image), and on a shared daemon
	// those vastly outnumber leaked scratch containers — Docker returns
	// newest-first, so an old orphan lands past the cap and never gets
	// cleaned up. The sweeper would be safe but blind.
	//
	// Docker's name filter is an unanchored substring match, which is why
	// hasTempContainerName below remains the authoritative check: this
	// narrows the list, it does not decide anything.
	listResult, err := h.gcClient.ContainerList(ctx, client.ContainerListOptions{
		All: true,
		Filters: make(client.Filters).
			Add("label", labelFilter).
			Add("name", devcontainer.TempContainerNamePrefix),
	})
	if err != nil {
		h.logger.Warn("orphan temp-container GC: list failed", "error", err)
		return
	}
	containers := listResult.Items
	cutoff := h.gcNow().Add(-tempContainerMaxAge).Unix()
	removed := 0
	for i, c := range containers {
		if i >= orphanGCSweepCap {
			h.logger.Warn("orphan temp-container GC: sweep cap hit; remaining containers skipped",
				"cap", orphanGCSweepCap, "total", len(containers))
			break
		}
		if c.Created >= cutoff {
			continue
		}
		// Age and label are not enough to authorise deletion. The label
		// travels into the committed cache image and back out into every
		// crew container started from it, so matching on it alone means
		// force-removing live crews an hour into their lives — which is
		// exactly what happened on crewship-dev on 2026-07-20. Only the
		// name proves this container came from createTempContainer;
		// names are never copied into images.
		//
		// Scratch containers leaked by a SIGKILL *before* this check
		// existed carry a Docker-assigned random name and are no longer
		// swept. That is the intended trade: an abandoned `sleep infinity`
		// costs a few MB, deleting somebody's running crew costs their work.
		if !hasTempContainerName(c.Names) {
			continue
		}
		if _, err := h.gcClient.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
			h.logger.Warn("orphan temp-container GC: remove failed", "container", c.ID, "error", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		h.logger.Info("orphan temp-container GC: removed stale temp containers",
			"removed", removed, "scanned", len(containers), "duration", time.Since(start))
	} else {
		h.logger.Debug("orphan temp-container GC: nothing to remove",
			"scanned", len(containers), "duration", time.Since(start))
	}
}

// sweepOrphanCacheImages finds orphaned images to reclaim: crewship-cache:*
// images that have no referencing crew row across ALL workspaces (leaks from a
// crash window between ContainerCommit and the crews.cached_image UPDATE), plus
// intermediate crewship-feat:* BuildKit feature images (regenerable, never
// referenced by a crew row). Removal of both is opt-in via
// CREWSHIP_CACHE_GC_AUTODELETE=true — default is log-only for visibility.

func (h *ProvisioningHandler) sweepLegacyCacheImages(ctx context.Context) {
	if h.gcClient == nil {
		return
	}
	// 1. Collect every cached_image still referenced by any crew across all
	//    workspaces (no workspace filter — an image referenced by another
	//    tenant's crew must never be deleted).
	rows, err := h.db.QueryContext(ctx,
		`SELECT DISTINCT cached_image, 1 FROM crews
		 WHERE cached_image IS NOT NULL AND cached_image != ''
		       AND deleted_at IS NULL
		 UNION ALL
		 SELECT image_id, 0 FROM environment_revisions`)
	if err != nil {
		h.logger.Warn("orphan cache-image GC: query failed", "error", err)
		return
	}
	defer rows.Close()
	referenced := make(map[string]struct{})
	// Published revisions identify artifacts even after a same-definition
	// rebuild moves the tag. History records provenance, not a retention pin:
	// only current crew selections keep the bytes alive. Unknown dangling
	// images remain outside this collector's ownership.
	knownArtifacts := make(map[string]struct{})
	for rows.Next() {
		var tag string
		var selected bool
		if err := rows.Scan(&tag, &selected); err != nil {
			h.logger.Warn("orphan cache-image GC: scan failed", "error", err)
			return
		}
		if selected {
			referenced[devcontainer.CanonicalCacheRef(tag)] = struct{}{}
		} else if dockerutil.IsLocalImageID(tag) {
			knownArtifacts[tag] = struct{}{}
		}
	}
	// Critical: if iteration died mid-stream, `referenced` is incomplete and
	// using it to decide orphans could delete a still-live cache image.
	if err := rows.Err(); err != nil {
		h.logger.Warn("orphan cache-image GC: rows iteration failed", "error", err)
		return
	}

	// 2. Compare against the local image set. Any crewship-cache:* tag with
	//    no referencing row AND older than cacheImageMinAge is an orphan.
	//    The age floor closes the race between ContainerCommit and the DB
	//    UPDATE inside Provision() — a freshly-committed image legitimately
	//    looks "unreferenced" until the caller persists the link.
	listed, err := h.gcClient.ImageList(ctx, client.ImageListOptions{})
	if err != nil {
		h.logger.Warn("orphan cache-image GC: image list failed", "error", err)
		return
	}
	autoDelete := strings.EqualFold(os.Getenv(cacheGCAutoDeleteEnv), "true") ||
		os.Getenv(cacheGCAutoDeleteEnv) == "1"

	safeCutoff := time.Now().Add(-cacheImageMinAge).Unix()
	// Delete the inspected ID, never a moving tag. Docker refuses non-force
	// removal when another alias or a container still uses the artifact.
	orphans := make([]string, 0, len(listed.Items))
	candidates := map[string]image.Summary{}
	tooYoung := 0
	for _, img := range listed.Items {
		if img.ID == "" || img.Labels[devcontainer.ImageInstanceLabel] != "" {
			continue // labelled artifacts belong to the ownership-aware collector
		}
		_, inUse := referenced[img.ID]
		_, managed := knownArtifacts[img.ID]
		foreignAlias := false
		for _, tag := range img.RepoTags {
			if tag == "<none>:<none>" {
				continue
			}
			tag = devcontainer.CanonicalCacheRef(tag)
			cacheAlias := strings.HasPrefix(tag, devcontainer.FeatureImageTagPrefix) || strings.HasPrefix(tag, cacheImagePrefix)
			foreignAlias = foreignAlias || !cacheAlias
			if _, ok := referenced[tag]; ok {
				inUse = true
			}
			managed = managed || cacheAlias
		}
		if inUse || !managed || foreignAlias {
			continue
		}
		if img.Created > safeCutoff {
			tooYoung++
			continue
		}
		orphans = append(orphans, img.ID)
		candidates[img.ID] = img
	}
	if len(orphans) == 0 {
		h.logger.Debug("orphan cache-image GC: nothing to report", "skipped_too_young", tooYoung)
		return
	}
	if !autoDelete {
		h.logger.Info("orphan cache-image GC: unreferenced cache/feature images detected (log-only, set CREWSHIP_CACHE_GC_AUTODELETE=true to remove crewship-cache:* and crewship-feat:*)",
			"orphans", orphans, "count", len(orphans), "skipped_too_young", tooYoung)
		return
	}
	for _, imageID := range orphans {
		h.removeCollectedImage(ctx, candidates[imageID], nil)
	}

}

// cleanupOldJobs removes completed/failed jobs older than 1h from the jobs map.
// Called periodically from the provisioning handler lifetime.
