package resourcelifecycle

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"time"

	"github.com/crewship-ai/crewship/internal/quiesce"
)

// A crew's home and tools volumes belong to the crew. They hold /home/agent
// (about 850 MB once the agent CLI is installed) and /opt/crew-tools, and
// nothing else in the product removed them: the container pass above keeps
// every volume on purpose, and before the volumes carried owner labels no
// label-driven cleanup could find them. On dev1 about 150 of them, 54 GB,
// outlived their crews within nine days of reseeds and restores.
//
// The rules, in order:
//
//   - Removal requires a creation timestamp and labels identifying this
//     installation, a crew id and the crew-home or crew-tools kind. A volume from an
//     older install carries managed-by=crewship alone and is only listed
//     in the admin preview because its ownership cannot be established.
//   - A volume of a live crew is never a candidate.
//   - A volume of a soft-deleted crew becomes one CrewVolumeGrace after the
//     deletion, once the container pass has observed the crew's containers
//     gone. Until then the crew can be restored from a backup with its home.
//   - A volume whose crew has no row at all (a restored or reseeded database)
//     becomes one after this process has observed it unused, without a crew,
//     for CrewVolumeGrace without a gap. A restart or a database restore
//     starts that window again, like the rowless container observation.
//   - A volume a container still references is never removed, and the remove
//     is never forced: the runtime refuses a volume that gained a reference.
//   - Each removal is logged before it happens, and a volume is logged once as
//     scheduled when it first becomes a candidate.

// CrewHomeVolumeKind and CrewToolsVolumeKind are the crewship.kind labels of
// a crew's persistent /home/agent and /opt/crew-tools volumes.
const (
	CrewHomeVolumeKind  = "crew-home"
	CrewToolsVolumeKind = "crew-tools"
)

// CrewVolumeGrace is how long a crew's volumes outlive the crew: after a soft
// delete, or after the volume was first seen unused without any crew row.
const CrewVolumeGrace = 24 * time.Hour

// crewVolumeObservationGap is the longest gap between two observations of a
// rowless volume that still counts as continuous. Ticks run every 30 s.
const crewVolumeObservationGap = 10 * time.Minute

// ErrVolumeInUse means a container references the volume. It is skipped, not
// an error of the pass.
var ErrVolumeInUse = errors.New("volume in use")

// CrewVolume is a crew home or tools volume as the runtime reports it.
type CrewVolume struct {
	Name      string `json:"name" yaml:"name"`
	CreatedAt string `json:"created_at,omitempty" yaml:"created_at,omitempty"`
	// InstanceID, CrewID and Kind come from the labels. A legacy volume has
	// no labels beyond managed-by=crewship: Labelled is false, InstanceID is
	// empty and CrewID and Kind were read from its name.
	InstanceID string `json:"instance_id,omitempty" yaml:"instance_id,omitempty"`
	CrewID     string `json:"crew_id" yaml:"crew_id"`
	Kind       string `json:"kind" yaml:"kind"`
	Labelled   bool   `json:"labelled" yaml:"labelled"`
	// InUse is true when any container, running or stopped, references it.
	InUse bool `json:"in_use" yaml:"in_use"`
}

// CrewVolumeRuntime is an optional Runtime extension for a runtime that keeps
// crew home and tools volumes. A runtime without it (Apple) is unaffected.
type CrewVolumeRuntime interface {
	// ListCrewVolumes reports every crew home and tools volume on the daemon:
	// labelled ones of any installation, and unlabelled legacy ones whose
	// names follow <prefix>-home-<slug>-<crew id> or <prefix>-tools-….
	ListCrewVolumes(ctx context.Context, prefix string) ([]CrewVolume, error)
	// RemoveCrewVolume inspects the volume again, refuses it unless it still
	// matches v (name, labels, crew), and removes it without force. It returns
	// ErrNotFound when it is already gone and ErrVolumeInUse when a container
	// references it.
	RemoveCrewVolume(ctx context.Context, v CrewVolume) error
}

func crewVolumeKind(kind string) bool {
	return kind == CrewHomeVolumeKind || kind == CrewToolsVolumeKind
}

// ownedCrewVolume identifies volumes that may be considered for deletion.
func ownedCrewVolume(v CrewVolume, instance string) bool {
	return v.Name != "" && v.CreatedAt != "" && v.Labelled && instance != "" &&
		v.InstanceID == instance && v.CrewID != "" && crewVolumeKind(v.Kind)
}

// crewOwner is what the crews table says about one crew id.
type crewOwner struct {
	deleted   bool
	deletedAt time.Time // zero when deleted_at does not parse
}

func (c *Controller) crewOwners(ctx context.Context) (map[string]crewOwner, error) {
	rows, err := c.DB.QueryContext(ctx, `SELECT id,deleted_at FROM crews`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]crewOwner{}
	for rows.Next() {
		var id string
		var deleted sql.NullString
		if err := rows.Scan(&id, &deleted); err != nil {
			return nil, err
		}
		o := crewOwner{deleted: deleted.Valid}
		if deleted.Valid {
			o.deletedAt = parseDeletedAt(deleted.String)
		}
		out[id] = o
	}
	return out, rows.Err()
}

// parseDeletedAt reads the timestamp forms deleted_at has been written in. A
// value it cannot read yields zero, which never satisfies the grace period.
func parseDeletedAt(s string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Controller) volumePrefix() string {
	if c.VolumePrefix != "" {
		return c.VolumePrefix
	}
	return "crewship"
}

// pastGrace reports whether a soft-deleted owner's grace has run out.
func pastGrace(o crewOwner, now time.Time) bool {
	return o.deleted && !o.deletedAt.IsZero() && now.Sub(o.deletedAt) >= CrewVolumeGrace
}

// crewVolumeObservations carries the rowless candidates of the previous pass.
// Only a live process that keeps observing the same volume earns removal.
type crewVolumeObservations struct {
	generation uint64
	at         time.Time
	first      map[CrewVolumeTarget]time.Time
	announced  map[CrewVolumeTarget]bool
}

// cleanCrewVolumes is the automatic pass. states are the tombstoned crews of
// this tick with their container counts; a deleted crew's volumes wait until
// its containers are gone. Errors are logged and leave the volume for a later
// tick: the pass never fails the container scan it follows.
func (c *Controller) cleanCrewVolumes(ctx context.Context, rt Runtime, states map[string]Status, budget int) {
	vr, ok := rt.(CrewVolumeRuntime)
	previous := c.volumes
	c.volumes = crewVolumeObservations{}
	if !ok || budget <= 0 || ctx.Err() != nil {
		return
	}
	now := c.now()
	generation := Images(c.DB).restoreGeneration.Load()
	gap := now.Sub(previous.at)
	if previous.generation != generation || gap < 0 || gap > crewVolumeObservationGap {
		previous = crewVolumeObservations{}
	}
	listCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	listed, err := vr.ListCrewVolumes(listCtx, c.volumePrefix())
	cancel()
	if err != nil {
		slog.WarnContext(ctx, "crew volume inventory failed", "code", "crew_volume_inventory_failed")
		return
	}
	listed = slices.DeleteFunc(listed, func(v CrewVolume) bool {
		return !ownedCrewVolume(v, c.InstanceID) || v.InUse
	})
	if len(listed) == 0 {
		return
	}
	owners, err := c.crewOwners(ctx)
	if err != nil {
		slog.WarnContext(ctx, "crew volume owner inventory failed", "code", "owner_inventory_failed")
		return
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].Name < listed[j].Name })
	next := crewVolumeObservations{generation: generation, at: now, first: map[CrewVolumeTarget]time.Time{}, announced: map[CrewVolumeTarget]bool{}}
	for _, v := range listed {
		target := CrewVolumeTarget{Name: v.Name, CreatedAt: v.CreatedAt}
		owner, hasRow := owners[v.CrewID]
		var due time.Time
		reason := ""
		switch {
		case hasRow && !owner.deleted:
			continue
		case hasRow:
			s, tombstone := states[v.CrewID]
			if owner.deletedAt.IsZero() || !tombstone || s.Error != "" || s.Remaining > 0 {
				continue
			}
			due, reason = owner.deletedAt.Add(CrewVolumeGrace), "crew_deleted"
		default:
			first, seen := previous.first[target]
			if !seen {
				first = now
			}
			next.first[target] = first
			due, reason = first.Add(CrewVolumeGrace), "no_crew"
		}
		if now.Before(due) {
			if !previous.announced[target] {
				// The dry run of this removal: what will go, and when.
				slog.InfoContext(ctx, "crew volume scheduled for removal", "volume", v.Name, "crew_id", v.CrewID, "reason", reason, "due", due.UTC().Format(time.RFC3339))
			}
			next.announced[target] = true
			continue
		}
		next.announced[target] = true
		if budget <= 0 {
			continue
		}
		if err := quiesce.Yield(ctx); err != nil {
			c.volumes = next
			return
		}
		budget--
		removed, err := c.removeCrewVolume(ctx, vr, v, generation, false)
		switch {
		case err != nil:
			slog.WarnContext(ctx, "crew volume removal deferred", "volume", v.Name, "crew_id", v.CrewID, "code", "crew_volume_remove_failed")
		case removed:
			delete(next.first, target)
			slog.InfoContext(ctx, "removed crew volume", "volume", v.Name, "crew_id", v.CrewID, "reason", reason)
		default:
			// Busy, revived or referenced again: a rowless volume starts its
			// observation over.
			delete(next.first, target)
		}
	}
	c.volumes = next
}

// removeCrewVolume holds the gate that crew create, update, revive and backup
// restore take, proves the owner is still gone, and removes the volume
// without force. It returns false without an error when the gate is busy or
// the owner came back. explicit skips the grace for an admin prune.
func (c *Controller) removeCrewVolume(ctx context.Context, vr CrewVolumeRuntime, v CrewVolume, generation uint64, explicit bool) (bool, error) {
	if !ownedCrewVolume(v, c.InstanceID) || v.InUse {
		return false, nil
	}
	g := Images(c.DB)
	release, ok := g.TryCollect()
	if !ok {
		return false, nil
	}
	defer release()
	if g.restoreGeneration.Load() != generation {
		return false, nil
	}
	if !g.provisioning.TryLock() {
		return false, nil
	}
	defer g.provisioning.Unlock()
	stepCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var deleted sql.NullString
	err := c.DB.QueryRowContext(stepCtx, `SELECT deleted_at FROM crews WHERE id=?`, v.CrewID).Scan(&deleted)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	case !deleted.Valid:
		return false, nil
	case !explicit && !pastGrace(crewOwner{deleted: true, deletedAt: parseDeletedAt(deleted.String)}, c.now()):
		return false, nil
	}
	slog.InfoContext(stepCtx, "removing crew volume", "volume", v.Name, "crew_id", v.CrewID, "labelled", v.Labelled)
	err = vr.RemoveCrewVolume(stepCtx, v)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrVolumeInUse):
		return false, nil
	default:
		return false, err
	}
}

// CrewVolumePrune is one volume of an admin prune and what happened to it.
type CrewVolumePrune struct {
	CrewVolume
	// Reason: no_crew (no crews row) or crew_deleted (soft-deleted crew).
	Reason string `json:"reason" yaml:"reason"`
	// Action: would_remove, removed, kept_in_use, kept_unverified, kept_busy, failed.
	Action string `json:"action" yaml:"action"`
}

// CrewVolumePruneResult is the outcome of PruneCrewVolumes.
type CrewVolumePruneResult struct {
	DryRun  bool              `json:"dry_run" yaml:"dry_run"`
	Prefix  string            `json:"prefix" yaml:"prefix"`
	Scanned int               `json:"scanned" yaml:"scanned"`
	Items   []CrewVolumePrune `json:"items" yaml:"items"`
	// Skipped counts volumes left alone because their crew is live or they
	// belong to another installation.
	SkippedLiveCrew          int `json:"skipped_live_crew" yaml:"skipped_live_crew"`
	SkippedOtherInstallation int `json:"skipped_other_installation" yaml:"skipped_other_installation"`
}

// ErrCrewVolumesUnsupported means the runtime keeps no crew volumes it can
// list (Apple, or no container runtime).
var ErrCrewVolumesUnsupported = errors.New("crew volumes are not supported by this runtime")

// CrewVolumePruneRequestMaxBytes bounds one admin prune request.
const CrewVolumePruneRequestMaxBytes = 64 << 10

// CrewVolumeTarget identifies a concrete volume from a prune preview.
type CrewVolumeTarget struct {
	Name      string `json:"name" yaml:"name"`
	CreatedAt string `json:"created_at" yaml:"created_at"`
}

// PruneCrewVolumes is the explicit admin action behind
// `crewship crew volumes prune --orphaned`. The dry run lists orphaned
// volumes, including legacy volumes with unproven ownership. An explicit
// prune skips the grace period for identified volumes from that preview.
func (c *Controller) PruneCrewVolumes(ctx context.Context, dryRun bool, targets []CrewVolumeTarget) (CrewVolumePruneResult, error) {
	res := CrewVolumePruneResult{DryRun: dryRun, Items: []CrewVolumePrune{}}
	if c == nil || c.DB == nil || c.InstanceID == "" || c.Connect == nil {
		return res, ErrCrewVolumesUnsupported
	}
	res.Prefix = c.volumePrefix()
	// A backup copies the database and the daemon state together: wait out
	// an open window rather than remove volumes under it.
	writer, err := quiesce.EnterWait(ctx)
	if err != nil {
		return res, err
	}
	defer writer.Leave()
	ctx = writer.Context()
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	rt, err := c.Connect(connectCtx)
	cancel()
	if err != nil {
		return res, err
	}
	defer rt.Close()
	vr, ok := rt.(CrewVolumeRuntime)
	if !ok {
		return res, ErrCrewVolumesUnsupported
	}
	generation := Images(c.DB).restoreGeneration.Load()
	listed, err := vr.ListCrewVolumes(ctx, res.Prefix)
	if err != nil {
		return res, err
	}
	owners, err := c.crewOwners(ctx)
	if err != nil {
		return res, err
	}
	sort.Slice(listed, func(i, j int) bool { return listed[i].Name < listed[j].Name })
	res.Scanned = len(listed)
	selected := make(map[CrewVolumeTarget]struct{}, len(targets))
	for _, target := range targets {
		selected[target] = struct{}{}
	}
	for _, v := range listed {
		if !dryRun {
			if _, ok := selected[CrewVolumeTarget{Name: v.Name, CreatedAt: v.CreatedAt}]; !ok {
				continue
			}
		}
		if v.Name == "" || v.CrewID == "" || !crewVolumeKind(v.Kind) {
			continue
		}
		if v.Labelled && v.InstanceID != c.InstanceID {
			res.SkippedOtherInstallation++
			continue
		}
		owner, hasRow := owners[v.CrewID]
		if hasRow && !owner.deleted {
			res.SkippedLiveCrew++
			continue
		}
		item := CrewVolumePrune{CrewVolume: v, Reason: "no_crew"}
		if hasRow {
			item.Reason = "crew_deleted"
		}
		switch {
		case !ownedCrewVolume(v, c.InstanceID):
			item.Action = "kept_unverified"
		case v.InUse:
			item.Action = "kept_in_use"
		case dryRun:
			item.Action = "would_remove"
		default:
			if err := quiesce.Yield(ctx); err != nil {
				return res, err
			}
			removed, err := c.removeCrewVolume(ctx, vr, v, generation, true)
			switch {
			case err != nil:
				item.Action = "failed"
				slog.WarnContext(ctx, "crew volume prune failed", "volume", v.Name, "crew_id", v.CrewID, "code", "crew_volume_remove_failed")
			case removed:
				item.Action = "removed"
			default:
				item.Action = "kept_busy"
			}
		}
		res.Items = append(res.Items, item)
	}
	return res, nil
}
