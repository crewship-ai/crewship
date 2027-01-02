package resourcelifecycle

import (
	"context"
	"sort"
	"testing"
	"time"
)

type fakeCrewVolumeRuntime struct {
	*fakeRuntime
	volumes  map[string]CrewVolume
	prefix   string
	removed  []string
	inUseNow map[string]bool // refused at remove time, as a reference won after the listing
}

func (f *fakeCrewVolumeRuntime) ListCrewVolumes(_ context.Context, prefix string) ([]CrewVolume, error) {
	f.prefix = prefix
	out := []CrewVolume{}
	for _, v := range f.volumes {
		out = append(out, v)
	}
	return out, nil
}

func (f *fakeCrewVolumeRuntime) RemoveCrewVolume(_ context.Context, v CrewVolume) error {
	if _, ok := f.volumes[v.Name]; !ok {
		return ErrNotFound
	}
	if f.volumes[v.Name].InUse || f.inUseNow[v.Name] {
		return ErrVolumeInUse
	}
	f.removed = append(f.removed, v.Name)
	delete(f.volumes, v.Name)
	return nil
}

const testVolumeCreatedAt = "2026-12-01T12:00:00Z"

func labelledVolume(name, crew, instance string) CrewVolume {
	return CrewVolume{Name: name, CreatedAt: testVolumeCreatedAt, InstanceID: instance, CrewID: crew, Kind: CrewHomeVolumeKind, Labelled: true}
}

// volumeFixture: "deleted" was soft-deleted at deletedAt, "live" is live,
// "gone" has no row at all. The clock starts at start.
func volumeFixture(t *testing.T, deletedAt, start time.Time) (*Controller, *fakeCrewVolumeRuntime, *time.Time) {
	t.Helper()
	c, f := fixture(t)
	if _, err := c.DB.Exec(`UPDATE crews SET deleted_at=? WHERE id='deleted'`, deletedAt.UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	vr := &fakeCrewVolumeRuntime{fakeRuntime: f, volumes: map[string]CrewVolume{}, inUseNow: map[string]bool{}}
	c.Connect = func(context.Context) (Runtime, error) { return vr, nil }
	now := start
	c.Now = func() time.Time { return now }
	return c, vr, &now
}

func (f *fakeCrewVolumeRuntime) add(vs ...CrewVolume) {
	for _, v := range vs {
		f.volumes[v.Name] = v
	}
}

func (f *fakeCrewVolumeRuntime) has(name string) bool { _, ok := f.volumes[name]; return ok }

// A deleted crew's volumes are removed once the grace period after the
// deletion has passed and its containers are gone, not before.
func TestCrewVolumesOfDeletedCrewWaitForGraceAndContainers(t *testing.T) {
	start := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c, vr, now := volumeFixture(t, start.Add(-time.Hour), start)
	vr.add(
		labelledVolume("crewship-home-eng-deleted", "deleted", c.InstanceID),
		CrewVolume{Name: "crewship-tools-eng-deleted", CreatedAt: testVolumeCreatedAt, InstanceID: c.InstanceID, CrewID: "deleted", Kind: CrewToolsVolumeKind, Labelled: true},
		labelledVolume("crewship-home-eng-live", "live", c.InstanceID),
	)
	c.Tick(context.Background())
	if len(vr.removed) != 0 {
		t.Fatalf("removed inside the grace period: %v", vr.removed)
	}

	// Past the grace period, but a container of the crew is still there (the
	// controller could not remove it): the volumes must wait for it.
	*now = start.Add(CrewVolumeGrace)
	vr.items["stuck"] = item("stuck", "deleted", c.InstanceID)
	vr.failStage = "remove"
	c.Tick(context.Background())
	if len(vr.removed) != 0 {
		t.Fatalf("removed while the crew's container remains: %v", vr.removed)
	}

	vr.failStage = ""
	c.Tick(context.Background()) // the container pass removes "stuck"
	if _, ok := vr.items["stuck"]; ok {
		t.Fatal("container was not reaped")
	}
	c.Tick(context.Background())
	sort.Strings(vr.removed)
	if len(vr.removed) != 2 || vr.removed[0] != "crewship-home-eng-deleted" || vr.removed[1] != "crewship-tools-eng-deleted" {
		t.Fatalf("removed %v, want the deleted crew's home and tools", vr.removed)
	}
	if !vr.has("crewship-home-eng-live") {
		t.Fatal("removed a live crew's volume")
	}
	if vr.prefix != "crewship" {
		t.Fatalf("listed with prefix %q, want the default", vr.prefix)
	}
}

// A volume whose crew has no row is removed only after this process has
// observed it, unused and without a crew, for the whole grace period without
// a gap. A gap or a restore starts the window again.
func TestCrewVolumesWithoutCrewRowNeedContinuousObservation(t *testing.T) {
	start := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c, vr, now := volumeFixture(t, start, start)
	vol := labelledVolume("crewship-home-eng-gone", "gone", c.InstanceID)
	vol.CreatedAt = start.Format(time.RFC3339)
	vr.add(vol)
	step := 5 * time.Minute
	tickUntil := func(end time.Time) {
		for ; !now.After(end); *now = now.Add(step) {
			c.Tick(context.Background())
		}
	}
	tickUntil(start.Add(CrewVolumeGrace / 2))

	// A gap longer than the observation interval: the clock starts over.
	*now = now.Add(time.Hour)
	restart := *now
	tickUntil(restart.Add(CrewVolumeGrace - step))
	if len(vr.removed) != 0 {
		t.Fatalf("removed before a continuous grace period: %v", vr.removed)
	}

	// A database restore also starts it over.
	Images(c.DB).Restore()()
	restored := *now
	tickUntil(restored.Add(CrewVolumeGrace - step))
	if len(vr.removed) != 0 {
		t.Fatalf("removed before a grace period after the restore: %v", vr.removed)
	}
	// A different volume with the same name starts a new observation as well.
	recreated := *now
	vol.CreatedAt = recreated.Format(time.RFC3339)
	vr.add(vol)
	tickUntil(recreated.Add(CrewVolumeGrace - step))
	if len(vr.removed) != 0 {
		t.Fatalf("recreated volume inherited an earlier removal window: %v", vr.removed)
	}
	tickUntil(recreated.Add(CrewVolumeGrace))
	if len(vr.removed) != 1 || vr.removed[0] != "crewship-home-eng-gone" {
		t.Fatalf("removed %v, want the rowless crew's volume", vr.removed)
	}
}

// A crew that comes back (restored from a backup) keeps its volume, and a
// volume a container references is never removed.
func TestCrewVolumesSkipRestoredCrewAndVolumesInUse(t *testing.T) {
	start := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c, vr, now := volumeFixture(t, start.Add(-48*time.Hour), start)
	used := labelledVolume("crewship-home-eng-deleted", "deleted", c.InstanceID)
	used.InUse = true
	vr.add(used, labelledVolume("crewship-home-eng-gone", "gone", c.InstanceID))
	vr.inUseNow["crewship-home-eng-gone"] = true
	for i := 0; i <= int(CrewVolumeGrace/(5*time.Minute))+1; i++ {
		c.Tick(context.Background())
		*now = now.Add(5 * time.Minute)
	}
	if len(vr.removed) != 0 || !vr.has("crewship-home-eng-deleted") || !vr.has("crewship-home-eng-gone") {
		t.Fatalf("removed a volume in use: %v", vr.removed)
	}

	// The rowless crew is restored: its row is back before the next tick.
	delete(vr.inUseNow, "crewship-home-eng-gone")
	if _, err := c.DB.Exec(`INSERT INTO crews(id,deleted_at) VALUES('gone',NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= int(CrewVolumeGrace/(5*time.Minute))+1; i++ {
		c.Tick(context.Background())
		*now = now.Add(5 * time.Minute)
	}
	if len(vr.removed) != 0 {
		t.Fatalf("removed the volume of a restored crew: %v", vr.removed)
	}
}

// Only this installation's labelled volumes are removed automatically:
// another installation's, and unlabelled legacy volumes, are left alone.
func TestCrewVolumesLeaveOtherInstallationsAndUnverifiedVolumes(t *testing.T) {
	start := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c, vr, now := volumeFixture(t, start.Add(-48*time.Hour), start)
	c.VolumePrefix = "lab"
	missingCreatedAt := labelledVolume("lab-home-eng-unverified", "deleted", c.InstanceID)
	missingCreatedAt.CreatedAt = ""
	vr.add(
		missingCreatedAt,
		labelledVolume("lab-home-eng-deleted", "deleted", "installation-b"),
		CrewVolume{Name: "lab-home-eng-gone", CrewID: "gone", Kind: CrewHomeVolumeKind},
		CrewVolume{Name: "lab-tools-eng-deleted", CrewID: "deleted", Kind: CrewToolsVolumeKind},
	)
	for i := 0; i <= int(CrewVolumeGrace/(5*time.Minute))+1; i++ {
		c.Tick(context.Background())
		*now = now.Add(5 * time.Minute)
	}
	if len(vr.removed) != 0 {
		t.Fatalf("removed %v automatically", vr.removed)
	}
	if vr.prefix != "lab" {
		t.Fatalf("listed with prefix %q, want the configured one", vr.prefix)
	}
}

// A confirmed prune only removes the labelled volumes selected in the preview.
func TestPruneCrewVolumesDryRunThenRemove(t *testing.T) {
	start := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c, vr, _ := volumeFixture(t, start.Add(-time.Hour), start)
	inUse := labelledVolume("crewship-tools-eng-gone", "gone", c.InstanceID)
	inUse.Kind, inUse.InUse, inUse.CreatedAt = CrewToolsVolumeKind, true, start.Format(time.RFC3339)
	deleted := labelledVolume("crewship-home-eng-deleted", "deleted", c.InstanceID)
	deleted.CreatedAt = start.Format(time.RFC3339)
	replaced := labelledVolume("crewship-home-eng-replaced", "replaced", c.InstanceID)
	replaced.CreatedAt = deleted.CreatedAt
	missingCreatedAt := labelledVolume("crewship-home-eng-unverified", "deleted", c.InstanceID)
	missingCreatedAt.CreatedAt = ""
	vr.add(
		missingCreatedAt,
		CrewVolume{Name: "crewship-home-eng-gone", CrewID: "gone", Kind: CrewHomeVolumeKind},
		inUse,
		deleted, replaced,
		CrewVolume{Name: "crewship-home-eng-live", CrewID: "live", Kind: CrewHomeVolumeKind},
		labelledVolume("crewship-home-eng-other", "other", "installation-b"),
	)
	res, err := c.PruneCrewVolumes(context.Background(), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(vr.removed) != 0 {
		t.Fatalf("dry run removed %v", vr.removed)
	}
	actions := map[string]string{}
	for _, it := range res.Items {
		actions[it.Name] = it.Action + "/" + it.Reason
	}
	want := map[string]string{
		"crewship-home-eng-gone":     "kept_unverified/no_crew",
		"crewship-home-eng-replaced": "would_remove/no_crew",
		missingCreatedAt.Name:        "kept_unverified/crew_deleted",
		"crewship-tools-eng-gone":    "kept_in_use/no_crew",
		"crewship-home-eng-deleted":  "would_remove/crew_deleted",
	}
	if len(actions) != len(want) {
		t.Fatalf("dry run items %v, want %v", actions, want)
	}
	for name, a := range want {
		if actions[name] != a {
			t.Fatalf("%s: %q, want %q", name, actions[name], a)
		}
	}
	if !res.DryRun || res.Scanned != 7 || res.SkippedLiveCrew != 1 || res.SkippedOtherInstallation != 1 {
		t.Fatalf("summary %+v", res)
	}

	var targets []CrewVolumeTarget
	for _, it := range res.Items {
		if it.Action == "would_remove" {
			targets = append(targets, CrewVolumeTarget{Name: it.Name, CreatedAt: it.CreatedAt})
		}
	}
	replaced.CreatedAt = start.Add(time.Minute).Format(time.RFC3339)
	newlyOrphaned := labelledVolume("crewship-home-eng-new", "new", c.InstanceID)
	newlyOrphaned.CreatedAt = deleted.CreatedAt
	vr.add(replaced, newlyOrphaned)
	targets = append(targets, CrewVolumeTarget{Name: missingCreatedAt.Name})
	res, err = c.PruneCrewVolumes(context.Background(), false, targets)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(vr.removed)
	if len(vr.removed) != 1 || vr.removed[0] != deleted.Name {
		t.Fatalf("removed %v", vr.removed)
	}
	for _, name := range []string{"crewship-home-eng-gone", "crewship-tools-eng-gone", "crewship-home-eng-live", "crewship-home-eng-other", replaced.Name, newlyOrphaned.Name, missingCreatedAt.Name} {
		if !vr.has(name) {
			t.Fatalf("prune removed %s", name)
		}
	}
	if len(res.Items) != 2 || res.Items[0].Name != deleted.Name || res.Items[0].Action != "removed" ||
		res.Items[1].Name != missingCreatedAt.Name || res.Items[1].Action != "kept_unverified" {
		t.Fatalf("prune items %+v", res.Items)
	}
}

// A controller without a runtime that keeps crew volumes reports that,
// rather than an empty success.
func TestPruneCrewVolumesUnsupported(t *testing.T) {
	var c *Controller
	if _, err := c.PruneCrewVolumes(context.Background(), true, nil); err != ErrCrewVolumesUnsupported {
		t.Fatalf("nil controller: %v", err)
	}
	c2, _ := fixture(t)
	if _, err := c2.PruneCrewVolumes(context.Background(), true, nil); err != ErrCrewVolumesUnsupported {
		t.Fatalf("runtime without volumes: %v", err)
	}
}
