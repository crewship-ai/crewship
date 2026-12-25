package api

// Image reclaim under storage pressure.
//
// Crew images are kept generously by default: collection of owned images is
// opt-in (CREWSHIP_IMAGE_GC), a soft-deleted crew keeps its selections for a
// week and an unused image waits a day. That is right while the disk has room,
// and wrong when it does not: a server that builds crews for a day fills its
// disk with images of crews that no longer exist, and the next build is
// refused (or the database volume runs out).
//
// Reclaim runs when the image store's free space drops below the pressure
// floor. It then:
//  1. releases pins of every image no live crew selects, deleted crews
//     included, without waiting out their retention;
//  2. removes Crewship's own crew and feature images nothing uses or protects,
//     without the age and unused windows;
//  3. trims the build cache down to buildCacheReserve.
//
// The current, last and previous selections of live crews, configured bases
// and service images stay protected, and every removal goes through the same
// gates and final checks as normal collection. Docker's refusal to remove an
// image a container uses is the last safety net.

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/moby/moby/client"
)

const (
	// imageReclaimMinFreeEnv sets the pressure floor in whole GiB. The floor
	// is the larger of this value and imageReclaimMinFreePercent of the
	// volume. 0 turns reclaim off.
	imageReclaimMinFreeEnv          = "CREWSHIP_IMAGE_RECLAIM_MIN_FREE_GB"
	defaultImageReclaimMinFreeBytes = uint64(20) << 30
	imageReclaimMinFreePercent      = 20

	// reclaimImageMinAge keeps images younger than this even under pressure:
	// a build commits its image before the crew row points at it.
	reclaimImageMinAge = 15 * time.Minute

	// buildCacheReserve is the build cache left after a reclaim pass.
	buildCacheReserve = int64(10) << 30
)

// imageReclaimResult reports one reclaim pass.
type imageReclaimResult struct {
	Ran        bool
	FreedBytes uint64
	FreeBytes  uint64
}

func (r imageReclaimResult) retained() string {
	if !r.Ran {
		return "reclaim did not run"
	}
	return "the rest is used by live crews or other programs"
}

type buildCachePruner interface {
	BuildCachePrune(ctx context.Context, opts client.BuildCachePruneOptions) (client.BuildCachePruneResult, error)
}

// imageReclaimFloor returns the free-space floor for a volume of total bytes,
// or 0 when reclaim is off.
func imageReclaimFloor(total uint64) (floor uint64, invalid bool) {
	minFree := defaultImageReclaimMinFreeBytes
	if raw, set := os.LookupEnv(imageReclaimMinFreeEnv); set && strings.TrimSpace(raw) != "" {
		gb, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || gb < 0 || gb > 1<<20 {
			invalid = true
		} else if gb == 0 {
			return 0, false
		} else {
			minFree = uint64(gb) << 30
		}
	}
	if share := total / 100 * imageReclaimMinFreePercent; share > minFree {
		return share, invalid
	}
	return minFree, invalid
}

func (h *ProvisioningHandler) measureImageStorage(ctx context.Context) (diskusage.Stats, error) {
	if h.imageStorageUsage != nil {
		return h.imageStorageUsage(ctx)
	}
	root, err := h.imageStorageRoot(ctx)
	if err != nil {
		return diskusage.Stats{}, err
	}
	return diskusage.Usage(root)
}

// WakeImageCollection asks the collector for a pass now, for instance right
// after a crew was deleted. It never blocks.
func (h *ProvisioningHandler) WakeImageCollection() {
	if h == nil || h.gcWake == nil {
		return
	}
	select {
	case h.gcWake <- struct{}{}:
	default:
	}
}

// reclaimImageStorage runs one reclaim pass when the image store is under
// pressure. It returns at once when another pass is running, the store cannot
// be measured, or there is room.
func (h *ProvisioningHandler) reclaimImageStorage(ctx context.Context) imageReclaimResult {
	if h == nil || h.gcClient == nil || ctx.Err() != nil {
		return imageReclaimResult{}
	}
	if !h.reclaimMu.TryLock() {
		return imageReclaimResult{}
	}
	defer h.reclaimMu.Unlock()
	before, err := h.measureImageStorage(ctx)
	if err != nil {
		if errors.Is(err, errPodmanCapacity) {
			h.warnStorageUnknown(err)
		} else {
			h.logger.Debug("image reclaim: image storage not measurable", "error", err)
		}
		return imageReclaimResult{}
	}
	floor, invalid := imageReclaimFloor(before.TotalBytes)
	if invalid {
		h.logger.Warn("image reclaim: unusable setting, keeping the default", "setting", imageReclaimMinFreeEnv)
	}
	if floor == 0 || before.FreeBytes >= floor {
		return imageReclaimResult{FreeBytes: before.FreeBytes}
	}
	h.logger.Info("image reclaim: storage under pressure", "free_gib", gib(before.FreeBytes), "floor_gib", gib(floor))

	h.reconcileImageReferencesRetaining(ctx, 0)
	h.mu.RLock()
	owner := h.instanceID
	h.mu.RUnlock()
	if owner != "" {
		always := func(context.Context) (bool, time.Time) { return true, time.Time{} }
		passCtx, cancel := context.WithTimeout(ctx, time.Minute)
		h.collectOwnedImagesAs(passCtx, always, imageCollectionMode{minAge: reclaimImageMinAge})
		cancel()
	}
	if pruner, ok := h.gcClient.(buildCachePruner); ok {
		pruneCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		res, err := pruner.BuildCachePrune(pruneCtx, client.BuildCachePruneOptions{All: true, ReservedSpace: buildCacheReserve})
		cancel()
		if err != nil {
			h.logger.Info("image reclaim: build cache not trimmed", "error", err)
		} else {
			h.logger.Info("image reclaim: build cache trimmed", "freed_gib", gib(res.Report.SpaceReclaimed))
		}
	}

	result := imageReclaimResult{Ran: true, FreeBytes: before.FreeBytes}
	if after, err := h.measureImageStorage(ctx); err == nil {
		result.FreeBytes = after.FreeBytes
		if after.FreeBytes > before.FreeBytes {
			result.FreedBytes = after.FreeBytes - before.FreeBytes
		}
	}
	h.logger.Info("image reclaim: pass complete", "freed_gib", gib(result.FreedBytes), "free_gib", gib(result.FreeBytes), "floor_gib", gib(floor))
	return result
}
