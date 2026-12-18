package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/crewship-ai/crewship/internal/provider"
)

// Neither a pending transfer (old container already gone) nor a confirmed
// volume on a stale container may be treated as absent on a read error.
func TestReplacement_CarryReadFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		data string // an empty string puts a directory in place of the file
	}{
		{"unreadable", ""},
		{"truncated", `{"pending":[`},
		{"invalid entry", `{"pending":[{"Type":"volume","Source":"invalid","Target":"/data"}]}`},
		{"empty record", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := strings.Repeat("ac", 32)
			f, cfg := reuseFixture(t, "exited", actualVolume(name, "/data", true))
			staleContract(t, f)
			specVolume(t, f, name, "/data")
			p := f.provider(t, cfg)
			file := p.carryFile(covTeam().ID)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.data == "" {
				if err := os.Mkdir(file, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(file, []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err := p.EnsureCrewRuntime(ctx, configured()); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
				t.Fatalf("reconcile error = %v", err)
			}
			if err := p.saveCarry(ctx, covTeam().ID); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
				t.Fatalf("save over an unreadable record = %v", err)
			}
			f.mu.Lock()
			changed := len(f.deletes)+len(f.creates)+len(f.starts) != 0
			f.mu.Unlock()
			if changed {
				t.Fatal("replaced or started a container despite an unreadable record")
			}

			empty := &covRT{}
			if _, err := empty.provider(t, cfg).EnsureCrewRuntime(ctx, configured()); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
				t.Fatalf("create error = %v", err)
			}
			empty.mu.Lock()
			defer empty.mu.Unlock()
			for _, req := range empty.creates {
				if req.Config != nil && req.Config.User == "1001:1001" {
					t.Fatal("created an agent container without the pending volume")
				}
			}
		})
	}
}

// A directory at the temporary file path reliably fails the atomic write
// even when tests run as root. The previous record must remain readable.
func TestReplacement_CarryWriteFailureBeforeRemoval(t *testing.T) {
	t.Parallel()
	name := strings.Repeat("bc", 32)
	f, cfg := reuseFixture(t, "exited", actualVolume(name, "/data", true))
	staleContract(t, f)
	specVolume(t, f, name, "/data")
	p := f.provider(t, cfg)
	crew := covTeam().ID
	if _, err := p.recordCarried(crew, "old-cid", []mount.Mount{{Source: name}}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p.carryFile(crew)+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := p.EnsureCrewRuntime(context.Background(), configured()); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
		t.Fatalf("replace error = %v", err)
	}
	rec, err := p.readCarry(crew)
	if err != nil || !rec.carriedInto("old-cid", name) || len(rec.Pending) != 0 {
		t.Fatalf("old record = %+v, %v", rec, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deletes)+len(f.creates) != 0 {
		t.Fatal("replaced the old container without a durable pending record")
	}
}

// The engine finished creating the replacement but the server could not
// record its ID. A new provider sees that same unstarted container. It
// must confirm the pending mounts before reuse, including on a bare start.
func TestReplacement_CarryConfirmationRetryAfterRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	crew := covTeam().ID
	want := mount.Mount{Type: mount.TypeVolume, Source: strings.Repeat("cd", 32), Target: "/data", ReadOnly: true}
	next, cfg := reuseFixture(t, "created", actualVolume(want.Source, want.Target, false))
	specVolume(t, next, want.Source, want.Target)
	first := &covRT{createFn: func(req container.CreateRequest) (string, int) {
		if req.Config != nil && req.Config.User == "1001:1001" {
			return "old-cid", 201 // the ID in the next provider's inspect
		}
		return "ownership-helper", 201
	}}
	p := first.provider(t, cfg)
	if err := p.saveCarry(withCarriedVolumes(ctx, []mount.Mount{want}), crew); err != nil {
		t.Fatal(err)
	}
	tmp := p.carryFile(crew) + ".tmp"
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := p.EnsureCrewRuntime(ctx, configured()); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
		t.Fatalf("confirmation error = %v", err)
	}
	if mounts := carriedIn(first.realCreate(t).HostConfig); len(mounts) != 1 || mounts[0].Source != want.Source || !mounts[0].ReadOnly {
		t.Fatalf("created with mounts %+v", mounts)
	}
	first.mu.Lock()
	started := slices.Contains(first.starts, "old-cid")
	first.mu.Unlock()
	if started {
		t.Fatal("started the replacement before confirmation")
	}
	restarted := next.provider(t, cfg)
	if _, err := restarted.EnsureCrewRuntime(ctx, unknownMounts()); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
		t.Fatalf("retry with storage still unavailable = %v", err)
	}
	rec, err := restarted.readCarry(crew)
	if err != nil || len(rec.Pending) != 1 || rec.Pending[0].Source != want.Source || !rec.Pending[0].ReadOnly {
		t.Fatalf("lost pending transfer: %+v, %v", rec, err)
	}
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if id, err := restarted.EnsureCrewRuntime(ctx, unknownMounts()); err != nil || id != "old-cid" {
		t.Fatalf("retry = %q, %v", id, err)
	}
	rec, err = restarted.readCarry(crew)
	if err != nil || len(rec.Pending) != 0 || !rec.carriedInto("old-cid", want.Source) {
		t.Fatalf("confirmation = %+v, %v", rec, err)
	}
	next.mu.Lock()
	defer next.mu.Unlock()
	if len(next.deletes)+len(next.creates) != 0 || !slices.Equal(next.starts, []string{"old-cid"}) {
		t.Fatalf("unexpected recovery: deletes %v, creates %d, starts %v", next.deletes, len(next.creates), next.starts)
	}
}

func TestReplacement_PendingCarryMismatch(t *testing.T) {
	t.Parallel()
	want := mount.Mount{Type: mount.TypeVolume, Source: strings.Repeat("de", 32), Target: "/data"}
	for label, actual := range map[string]map[string]any{
		"wrong volume": actualVolume(strings.Repeat("12", 32), want.Target, true),
		"wrong target": actualVolume(want.Source, "/other", true),
		"wrong mode":   actualVolume(want.Source, want.Target, false),
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			f, cfg := reuseFixture(t, "created", actual)
			p := f.provider(t, cfg)
			if err := p.writeCarry(covTeam().ID, carryRecord{Pending: []mount.Mount{want}}); err != nil {
				t.Fatal(err)
			}
			if _, err := p.EnsureCrewRuntime(context.Background(), configured()); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
				t.Fatalf("retry error = %v", err)
			}
			rec, err := p.readCarry(covTeam().ID)
			if err != nil || len(rec.Pending) != 1 || rec.Pending[0].Source != want.Source || rec.ContainerID != "" {
				t.Fatalf("unexpected confirmation: %+v, %v", rec, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.deletes)+len(f.creates)+len(f.starts) != 0 {
				t.Fatal("replaced or started a container with mismatched mounts")
			}
		})
	}
}
