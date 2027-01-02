package api

// crewship-cache:* image inventory + the local-image-list memoization
// shared with the orphan sweeper. Owns CacheList / CacheDelete public
// handlers. Extracted from crew_provisioning.go.

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// cacheArtifactReferences joins immutable IDs and legacy tag references. An
// image may have several aliases; all describe the same underlying artifact.
func cacheArtifactReferences(refs map[string][]string, img image.Summary) []string {
	crews := append([]string{}, refs[img.ID]...)
	for _, tag := range slices.Concat(img.RepoTags, img.RepoDigests) {
		crews = append(crews, refs[devcontainer.CanonicalCacheRef(tag)]...)
	}
	slices.Sort(crews)
	return slices.Compact(crews)
}

type cachedImageList struct {
	images    []image.Summary
	fetchedAt time.Time
}

// imageListCacheTTL is short on purpose: cache images mutate only via our
// own Provision (which we can't invalidate from here without coupling) and
// CacheDelete (which we DO invalidate). The TTL bounds the staleness window

// for the admin UI while still cutting the common-case poll cost.
const imageListCacheTTL = 10 * time.Second

// Rate limit constants. Per-workspace bucket.
//
// maxConcurrentProvisionsPerWorkspace must be at least as large as the number
// of crews a fresh seed creates (currently 4) so `crewship seed` can fire all
// trigger requests without any of them blocking behind the rate limiter. We
// picked 8 as a modest ceiling above the seed count — high enough for demo
// and small-team workspaces to provision everything in parallel, low enough

const cacheImagePrefix = "crewship-cache:"

// cacheDeleteGateBudget bounds the work a manual cache delete does while it
// holds the image-use gate exclusively.
const cacheDeleteGateBudget = 15 * time.Second

// CacheImageInfo describes a cached devcontainer image for the CLI/UI.

type CacheImageInfo struct {
	Tag          string   `json:"tag"`
	Size         int64    `json:"size"`
	CreatedAt    int64    `json:"created_at"` // Unix seconds (Docker image.Summary.Created is int64).
	ReferencedBy []string `json:"referenced_by"`
	// The rest is set for instance administrators only.
	UsedByAnotherWorkspace bool `json:"used_by_another_workspace,omitempty"`
	KeptForRollback        bool `json:"kept_for_rollback,omitempty"`
}

const usedByAnotherWorkspace = "used by another workspace"

// cacheImageUses says which images live crews need, as one workspace may see
// it: its own crews by name, everyone else's only as a fact.
type cacheImageUses struct {
	own, others         map[string][]string // reference of the current image -> crew slugs
	keptOwn, keptOthers map[string][]string // references a crew can go back to
	builds              []cacheBuild        // of the own crews
}

// cacheBuild is the image a crew runs and the tag this installation published
// that crew's build under.
type cacheBuild struct{ image, tag string }

// cacheImageUses separates crews by workspace id: slugs repeat across
// workspaces. What is shown follows from the current images alone; the ones a
// crew can go back to only protect, whichever workspace is asking.
func (h *ProvisioningHandler) cacheImageUses(ctx context.Context, workspaceID string) (cacheImageUses, error) {
	uses := cacheImageUses{own: map[string][]string{}, others: map[string][]string{}, keptOwn: map[string][]string{}, keptOthers: map[string][]string{}}
	h.mu.RLock()
	installation := h.instanceID
	h.mu.RUnlock()
	rows, err := h.db.QueryContext(ctx,
		`SELECT workspace_id, slug, COALESCE(cached_image,''), COALESCE(last_selected_image,''), COALESCE(previous_image,''), COALESCE(config_hash,'')
		 FROM crews WHERE deleted_at IS NULL`)
	if err != nil {
		return uses, err
	}
	defer rows.Close()
	for rows.Next() {
		var workspace, slug, current, last, previous, hash string
		if err := rows.Scan(&workspace, &slug, &current, &last, &previous, &hash); err != nil {
			return uses, err
		}
		add := func(refs map[string][]string, ref string) {
			if ref != "" {
				key := devcontainer.CanonicalCacheRef(ref)
				refs[key] = append(refs[key], slug)
			}
		}
		used, kept := uses.others, uses.keptOthers
		if workspace == workspaceID {
			used, kept = uses.own, uses.keptOwn
			if tag := devcontainer.CacheImageTag(installation, hash); current != "" && tag != "" {
				uses.builds = append(uses.builds, cacheBuild{devcontainer.CanonicalCacheRef(current), tag})
			}
		}
		add(used, current)
		add(kept, last)
		add(kept, previous)
	}
	return uses, rows.Err()
}

// shows reports whether the workspace may know this tag of the image. Crews
// hold an image by its id, and one image can carry tags of any origin: shown
// is the tag an own crew names, and the one this installation published that
// very image under for an own crew that runs it. Any other stays hidden.
func (u cacheImageUses) shows(img image.Summary, tag string) bool {
	if len(u.own[tag]) > 0 {
		return true
	}
	return slices.ContainsFunc(u.builds, func(b cacheBuild) bool {
		return b.tag == tag && len(cacheArtifactReferences(map[string][]string{b.image: {""}}, img)) > 0
	})
}

// keeps reports whether any crew, of any workspace, can go back to the image.
func (u cacheImageUses) keeps(img image.Summary) bool {
	return len(cacheArtifactReferences(u.keptOwn, img)) > 0 || len(cacheArtifactReferences(u.keptOthers, img)) > 0
}

// CacheList returns the crewship-cache:* images the caller's workspace uses,
// with the slugs of its own crews. The image store belongs to the whole host,
// so only an instance administrator sees all of it, images no crew uses
// included, and even they get no crew names from other workspaces.
func (h *ProvisioningHandler) CacheList(w http.ResponseWriter, r *http.Request) {
	role := RoleFromContext(r.Context())
	if !canRole(role, "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if h.docker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "cache management not available (Docker client not configured)",
		})
		return
	}

	uses, err := h.cacheImageUses(r.Context(), WorkspaceIDFromContext(r.Context()))
	if err != nil {
		replyInternalError(w, h.logger, "query referenced cache images", err)
		return
	}
	imgs, err := h.listLocalImagesCached(r.Context())
	if err != nil {
		replyInternalError(w, h.logger, "docker image list", err)
		return
	}
	everything := isInstanceAdmin(r, h.db)
	out := make([]CacheImageInfo, 0, len(imgs))
	for _, img := range imgs {
		for _, tag := range img.RepoTags {
			tag = devcontainer.CanonicalCacheRef(tag)
			if !strings.HasPrefix(tag, cacheImagePrefix) || !everything && !uses.shows(img, tag) {
				continue
			}
			info := CacheImageInfo{Tag: tag, Size: img.Size, CreatedAt: img.Created, ReferencedBy: cacheArtifactReferences(uses.own, img)}
			if everything {
				info.UsedByAnotherWorkspace = len(cacheArtifactReferences(uses.others, img)) > 0
				info.KeptForRollback = len(info.ReferencedBy) == 0 && !info.UsedByAnotherWorkspace && uses.keeps(img)
			}
			out = append(out, info)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"images": out})
}

// listLocalImagesCached returns the local Docker image set with a short-lived
// memoization. Callers must treat the slice as read-only.

func (h *ProvisioningHandler) listLocalImagesCached(ctx context.Context) ([]image.Summary, error) {
	// Fast path: cache hit under RLock. With a 10 s TTL the vast majority
	// of admin-UI polls land here, so they shouldn't serialize on each
	// other or on an unrelated invalidate.
	h.imgListMu.RLock()
	if h.imgListCache.images != nil && time.Since(h.imgListCache.fetchedAt) < imageListCacheTTL {
		cached := h.imgListCache.images
		h.imgListMu.RUnlock()
		return cached, nil
	}
	h.imgListMu.RUnlock()

	// Miss: take the write lock and re-check. Concurrent misses queue
	// here, but only the first one calls Docker — the rest find the
	// cache fresh on re-check and return immediately.
	h.imgListMu.Lock()
	defer h.imgListMu.Unlock()
	if h.imgListCache.images != nil && time.Since(h.imgListCache.fetchedAt) < imageListCacheTTL {
		return h.imgListCache.images, nil
	}
	listResult, err := h.gcClient.ImageList(ctx, client.ImageListOptions{})
	if err != nil {
		return nil, err
	}
	imgs := listResult.Items
	h.imgListCache = cachedImageList{images: imgs, fetchedAt: time.Now()}
	return imgs, nil
}

// invalidateImageListCache forces the next listLocalImagesCached call to hit
// Docker. Called after CacheDelete; Provision can't reach us from the
// devcontainer package without coupling, so we rely on the TTL for that path.

func (h *ProvisioningHandler) invalidateImageListCache() {
	h.imgListMu.Lock()
	h.imgListCache = cachedImageList{}
	h.imgListMu.Unlock()
}

const cacheImageNotFound = "cached image not found"

// cacheTagVisible reports whether the workspace's own crews use the image the
// tag stands for now, and the tag is one it may know.
func (h *ProvisioningHandler) cacheTagVisible(ctx context.Context, workspaceID, tag string) (bool, error) {
	uses, err := h.cacheImageUses(ctx, workspaceID)
	if err != nil {
		return false, err
	}
	inventory, err := h.gcClient.ImageList(ctx, client.ImageListOptions{All: true})
	if err != nil {
		return false, err
	}
	for _, img := range inventory.Items {
		if slices.ContainsFunc(img.RepoTags, func(alias string) bool { return devcontainer.CanonicalCacheRef(alias) == tag }) && uses.shows(img, tag) {
			return true, nil
		}
	}
	return false, nil
}

// CacheDelete removes a single crewship-cache:* image. Refuses if the image
// is referenced by any crew (across all workspaces, not just the caller's —
// we never want to delete a live crew's cache from another workspace).
// Query param ?force=true bypasses the referenced check.

func (h *ProvisioningHandler) CacheDelete(w http.ResponseWriter, r *http.Request) {
	role := RoleFromContext(r.Context())
	if !canRole(role, "delete") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	if h.docker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "cache management not available (Docker client not configured)",
		})
		return
	}

	tag := r.PathValue("tag")
	if tag == "" {
		replyError(w, http.StatusBadRequest, "tag is required")
		return
	}
	// Hard-enforce the crewship-cache namespace — we never delete an
	// arbitrary Docker image on behalf of a caller.
	if !strings.HasPrefix(tag, cacheImagePrefix) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "only crewship-cache:* tags may be deleted",
		})
		return
	}

	releaseImages, idle := resourcelifecycle.Images(h.db).TryCollect()
	if !idle {
		replyError(w, http.StatusConflict, "environment acquisition or restore is active; retry image deletion later")
		return
	}
	defer releaseImages()
	// The exclusive gate holds back crew create, update, onboarding and
	// restore. Bound the daemon and database work done under it, so a wedged
	// daemon costs this request, not every crew edit.
	ctx, cancel := context.WithTimeout(r.Context(), cacheDeleteGateBudget)
	defer cancel()
	workspaceID, everything := WorkspaceIDFromContext(ctx), isInstanceAdmin(r, h.db)
	if !everything {
		// Before anything below can answer differently for an image that is
		// there: one of another workspace, or of nobody, does not exist here.
		visible, err := h.cacheTagVisible(ctx, workspaceID, tag)
		if err != nil {
			replyInternalError(w, h.logger, "resolve image deletion target", err)
			return
		}
		if !visible {
			replyError(w, http.StatusNotFound, cacheImageNotFound)
			return
		}
	}
	releaseArtifact, available := resourcelifecycle.Images(h.db).TryCollectImages(tag)
	if !available {
		replyError(w, http.StatusConflict, "this image is being acquired or built; retry deletion later")
		return
	}
	defer releaseArtifact()
	// Output tags and immutable base IDs are both acquisition keys.
	inventory, inventoryErr := h.gcClient.ImageList(ctx, client.ImageListOptions{All: true})
	if inventoryErr != nil {
		replyInternalError(w, h.logger, "resolve image deletion target", inventoryErr)
		return
	}
	var candidate *image.Summary
	for i := range inventory.Items {
		img := &inventory.Items[i]
		if !slices.ContainsFunc(img.RepoTags, func(alias string) bool { return devcontainer.CanonicalCacheRef(alias) == tag }) {
			continue
		}
		if candidate != nil {
			replyError(w, http.StatusConflict, "cache tag has ambiguous image identity")
			return
		}
		candidate = img
	}
	if candidate != nil {
		seen := map[string]bool{tag: true, "": true}
		var candidateRefs []string
		for _, ref := range slices.Concat([]string{candidate.ID, devcontainer.ImageAcquisitionRef(candidate.Labels)}, candidate.RepoTags, candidate.RepoDigests) {
			key := devcontainer.CanonicalCacheRef(ref)
			if !seen[key] {
				candidateRefs = append(candidateRefs, key)
				seen[key] = true
			}
		}
		releaseID, available := resourcelifecycle.Images(h.db).TryCollectImages(candidateRefs...)
		if !available {
			replyError(w, http.StatusConflict, "this image is in use by a build; retry deletion later")
			return
		}
		defer releaseID()
	}

	force := r.URL.Query().Get("force") == "true"
	removeRef := tag
	// A forced delete removes the named tag, as it always has. Forcing by
	// image ID would drop every other alias of the artifact too, including
	// a crewship-env/* tag a restore published.
	if !force && candidate != nil && dockerutil.IsLocalImageID(candidate.ID) {
		removeRef = candidate.ID
	}

	// Read under the reservations above, forced or not: a crew that chose this
	// image since the list was shown is seen, and one that wants it now waits.
	uses, err := h.cacheImageUses(ctx, workspaceID)
	if err != nil {
		replyInternalError(w, h.logger, "query referenced cache images", err)
		return
	}
	// Without an image in the inventory only the name can be compared.
	target := image.Summary{RepoTags: []string{tag}}
	if candidate != nil {
		target = *candidate
	}
	own, shared := cacheArtifactReferences(uses.own, target), len(cacheArtifactReferences(uses.others, target)) > 0
	kept := uses.keeps(target)
	if !everything && (candidate == nil || !uses.shows(*candidate, tag)) {
		replyError(w, http.StatusNotFound, cacheImageNotFound)
		return
	}
	// A tag can point at an artifact pinned by ID. Resolve against a fresh
	// daemon list, not the UI memoization; stale aliases must not hide use.
	if !force || !everything {
		hasPinned := false
		for _, refs := range []map[string][]string{uses.own, uses.others, uses.keptOwn, uses.keptOthers} {
			for ref := range refs {
				hasPinned = hasPinned || dockerutil.IsLocalImageID(ref)
			}
		}
		if hasPinned && candidate == nil && len(own) == 0 && !shared && !kept {
			replyError(w, http.StatusNotFound, cacheImageNotFound)
			return
		}
		if hasPinned && candidate != nil && !dockerutil.IsLocalImageID(candidate.ID) {
			replyError(w, http.StatusConflict, "cached image identity could not be established")
			return
		}
	}
	if !everything && (shared || len(cacheArtifactReferences(uses.keptOthers, target)) > 0) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":         "image is also " + usedByAnotherWorkspace + "; only an instance administrator can delete it",
			"referenced_by": own, "used_by_another_workspace": true,
		})
		return
	}
	if !force && (len(own) > 0 || shared || kept) {
		message := "image is referenced by live crews"
		switch {
		case len(own) == 0 && shared:
			message = "image is " + usedByAnotherWorkspace
		case len(own) == 0:
			message = "image is kept so that a crew can go back to it"
		case shared:
			message += " and " + usedByAnotherWorkspace
		}
		if own == nil {
			own = []string{}
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":         message + "; pass ?force=true to delete anyway",
			"referenced_by": own, "used_by_another_workspace": shared,
		})
		return
	}

	// Use the narrow gcClient interface — same underlying *client.Client, but
	// keeps the destructive surface aligned with the orphan sweeper for both
	// readability and test parity.
	_, err = h.gcClient.ImageRemove(ctx, removeRef, client.ImageRemoveOptions{Force: force, PruneChildren: true})
	if err != nil {
		h.logger.Error("docker image remove", "tag", tag, "error", err)
		replyError(w, http.StatusInternalServerError, "Failed to remove cached image")
		return
	}
	// Cached image list no longer reflects local state.
	h.invalidateImageListCache()
	writeJSON(w, http.StatusOK, map[string]string{"tag": tag, "status": "deleted"})
}

// isEmptyRequirements reports whether an AggregatedRequirements value has no
// runtime customizations. Used to store NULL instead of "{}" in the DB so the
// absence of requirements is trivially distinguishable at query time.
