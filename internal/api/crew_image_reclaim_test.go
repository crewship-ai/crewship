package api

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

type pruningGCClient struct {
	*fakeGCClient
	prunes []client.BuildCachePruneOptions
	podman bool
}

func (p *pruningGCClient) BuildCachePrune(_ context.Context, opts client.BuildCachePruneOptions) (client.BuildCachePruneResult, error) {
	p.prunes = append(p.prunes, opts)
	return client.BuildCachePruneResult{}, nil
}

// storageReadings answers successive measurements with the given free GiB on
// a 100 GiB volume; the last value repeats.
func storageReadings(freeGiB ...uint64) func(context.Context) (diskusage.Stats, error) {
	i := 0
	return func(context.Context) (diskusage.Stats, error) {
		free := freeGiB[min(i, len(freeGiB)-1)]
		i++
		return diskusage.Stats{TotalBytes: 100 << 30, FreeBytes: free << 30}, nil
	}
}

type reclaimRig struct {
	h       *ProvisioningHandler
	fake    *pruningGCClient
	deleted image.Summary
	live    image.Summary
}

// One crew deleted an hour ago and one live crew, each selecting its own
// owned image. Owned-image collection is left at its default (off).
func newReclaimRig(t *testing.T, deletedImageAge time.Duration) reclaimRig {
	t.Helper()
	deleted := collectionImage("a", collectionOwner, devcontainer.ImageKindCrew)
	deleted.Created = time.Now().Add(-deletedImageAge).Unix()
	live := collectionImage("b", collectionOwner, devcontainer.ImageKindCrew)
	fake := &pruningGCClient{fakeGCClient: &fakeGCClient{images: []image.Summary{deleted, live}}}
	h := newGCTestHandler(t, fake.fakeGCClient)
	h.gcClient = fake
	h.instanceID = collectionOwner
	user := seedTestUser(t, h.db)
	ws := seedTestWorkspace(t, h.db, user)
	gone := seedCrewRow(t, h.db, "gone", ws, "Gone", "gone")
	kept := seedCrewRow(t, h.db, "kept", ws, "Kept", "kept")
	if _, err := h.db.Exec(`UPDATE crews SET cached_image=?, deleted_at=? WHERE id=?`, deleted.ID, time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), gone); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`UPDATE crews SET cached_image=? WHERE id=?`, live.ID, kept); err != nil {
		t.Fatal(err)
	}
	return reclaimRig{h: h, fake: fake, deleted: deleted, live: live}
}

func TestImageReclaimFreesDeletedCrewsUnderPressure(t *testing.T) {
	rig := newReclaimRig(t, 48*time.Hour)
	rig.h.imageStorageUsage = storageReadings(5, 9)

	// Without pressure the normal pass keeps everything: collection is off
	// and the deleted crew is inside its retention.
	rig.h.sweepOrphanCacheImages(t.Context())
	if len(rig.fake.removedImages) != 0 {
		t.Fatalf("normal pass removed %v", rig.fake.removedImages)
	}

	got := rig.h.reclaimImageStorage(t.Context())
	if strings.Join(rig.fake.removedImages, ",") != rig.deleted.ID {
		t.Fatalf("reclaim removed %v, want only the deleted crew's image", rig.fake.removedImages)
	}
	if len(rig.fake.prunes) != 1 || rig.fake.prunes[0].ReservedSpace != buildCacheReserve || !rig.fake.prunes[0].All {
		t.Fatalf("build cache prunes = %+v", rig.fake.prunes)
	}
	if !got.Ran || got.FreedBytes != 4<<30 || got.FreeBytes != 9<<30 {
		t.Fatalf("result = %+v", got)
	}
}

func TestImageReclaimLeavesStorageWithRoomAlone(t *testing.T) {
	rig := newReclaimRig(t, 48*time.Hour)
	rig.h.imageStorageUsage = storageReadings(50)
	if got := rig.h.reclaimImageStorage(t.Context()); got.Ran {
		t.Fatalf("reclaim ran with room: %+v", got)
	}
	if len(rig.fake.removedImages) != 0 || len(rig.fake.prunes) != 0 {
		t.Fatalf("removed %v, pruned %v", rig.fake.removedImages, rig.fake.prunes)
	}
}

func TestImageReclaimKeepsImagesBuiltMomentsAgo(t *testing.T) {
	rig := newReclaimRig(t, 5*time.Minute)
	rig.h.imageStorageUsage = storageReadings(5)
	rig.h.reclaimImageStorage(t.Context())
	if len(rig.fake.removedImages) != 0 {
		t.Fatalf("removed %v", rig.fake.removedImages)
	}
}

// No crew in this database selects the image. A tag outside Crewship's own
// names still keeps it, and without that tag the same pass removes it.
func TestImageReclaimKeepsForeignTaggedImages(t *testing.T) {
	for _, tc := range []struct {
		name string
		tag  string
		kept bool
	}{{"tagged", "keep-image:one", true}, {"tagged by podman", "localhost/keep-image:one", true}, {"untagged", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			img := collectionImage("c", collectionOwner, devcontainer.ImageKindCrew)
			img.Created = time.Now().Add(-48 * time.Hour).Unix()
			if tc.tag != "" {
				img.RepoTags = append(img.RepoTags, tc.tag)
			}
			fake := &pruningGCClient{fakeGCClient: &fakeGCClient{images: []image.Summary{img}}}
			h := newGCTestHandler(t, fake.fakeGCClient)
			h.gcClient = fake
			h.instanceID = collectionOwner
			h.imageStorageUsage = storageReadings(5)
			if got := h.reclaimImageStorage(t.Context()); !got.Ran {
				t.Fatalf("reclaim did not run: %+v", got)
			}
			if kept := len(fake.removedImages) == 0; kept != tc.kept {
				t.Fatalf("removed %v, want kept=%v", fake.removedImages, tc.kept)
			}
		})
	}
}

func TestImageReclaimSkipsUnmeasurableStorage(t *testing.T) {
	rig := newReclaimRig(t, 48*time.Hour)
	var logs strings.Builder
	rig.h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	defer func() {
		if strings.Count(logs.String(), "level=WARN") != 1 {
			t.Errorf("want one warning, got %s", logs.String())
		}
	}()
	rig.h.imageStorageUsage = func(context.Context) (diskusage.Stats, error) {
		return diskusage.Stats{}, errPodmanCapacity
	}
	rig.h.reclaimImageStorage(t.Context())
	if got := rig.h.reclaimImageStorage(t.Context()); got.Ran || len(rig.fake.removedImages) != 0 {
		t.Fatalf("result %+v, removed %v", got, rig.fake.removedImages)
	}
}

func TestImageReclaimFloor(t *testing.T) {
	tests := []struct {
		env         string
		total       uint64
		want        uint64
		wantInvalid bool
	}{
		{"", 100 << 30, 20 << 30, false},
		{"", 500 << 30, 100 << 30, false},
		{"30", 100 << 30, 30 << 30, false},
		{"0", 500 << 30, 0, false},
		{"lots", 100 << 30, 20 << 30, true},
	}
	for _, tt := range tests {
		t.Setenv(imageReclaimMinFreeEnv, tt.env)
		got, invalid := imageReclaimFloor(tt.total)
		if got != tt.want || invalid != tt.wantInvalid {
			t.Errorf("env %q total %d: floor %d invalid %v, want %d %v", tt.env, tt.total, got, invalid, tt.want, tt.wantInvalid)
		}
	}
}

func TestBuildStorageCheckReclaimsBeforeRefusing(t *testing.T) {
	for _, tt := range []struct {
		name      string
		afterFree uint64
		wantErr   bool
	}{
		{"reclaim made room", 10 << 30, false},
		{"still short after reclaim", 1 << 30, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			free := uint64(1 << 30)
			reclaims := 0
			check := buildStorageCheck{
				usage: diskusage.Usage,
				imageUsage: func(context.Context) (diskusage.Stats, error) {
					return diskusage.Stats{TotalBytes: 100 << 30, FreeBytes: free}, nil
				},
				dockerMinFree: 4 << 30,
				reclaim: func(context.Context) imageReclaimResult {
					reclaims++
					freed := tt.afterFree - free
					free = tt.afterFree
					return imageReclaimResult{Ran: true, FreedBytes: freed, FreeBytes: free}
				},
			}
			err := check.check(t.Context())
			if reclaims != 1 {
				t.Fatalf("reclaims = %d", reclaims)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if err != nil && (!errors.Is(err, ErrBuildStorage) || !strings.Contains(err.Error(), "Crewship freed")) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestWakeImageCollectionNeverBlocks(t *testing.T) {
	h := &ProvisioningHandler{gcWake: make(chan struct{}, 1)}
	h.WakeImageCollection()
	h.WakeImageCollection()
	if len(h.gcWake) != 1 {
		t.Fatalf("pending wakes = %d", len(h.gcWake))
	}
	(*ProvisioningHandler)(nil).WakeImageCollection()
}

func (p *pruningGCClient) ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error) {
	name := "Engine"
	if p.podman {
		name = "Podman Engine"
	}
	return client.ServerVersionResult{Components: []system.ComponentVersion{{Name: name}}}, nil
}

func TestImageReclaimPodmanNeverPrunesGlobalCache(t *testing.T) {
	rig := newReclaimRig(t, 48*time.Hour)
	rig.fake.podman = true
	foreign := collectionImage("c", strings.Repeat("d", 64), devcontainer.ImageKindCrew)
	foreign.RepoTags = nil
	held := collectionImage("e", collectionOwner, devcontainer.ImageKindCrew)
	held.RepoTags = nil
	rig.fake.images = append(rig.fake.images, foreign, held)
	rig.fake.containers = []container.Summary{{ImageID: held.ID}}
	rig.h.imageStorageUsage = storageReadings(5)
	got := rig.h.reclaimImageStorage(t.Context())
	if !got.Ran || strings.Join(rig.fake.removedImages, ",") != rig.deleted.ID || len(rig.fake.prunes) != 0 {
		t.Fatalf("result %+v removed %v prunes %v", got, rig.fake.removedImages, rig.fake.prunes)
	}
}
