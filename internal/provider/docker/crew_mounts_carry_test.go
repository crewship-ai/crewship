package docker

import (
	"context"
	"encoding/json"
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

const replacementTestID = "replacement-cid-0123456789ab"

// Keep the old container's inspect until create. The new container's
// top-level Mounts are an independent observation, so a correct request
// can still get a mismatched reply. Podman reports named sources in Binds.
func serveReplacement(f *covRT, runtime, inspectedID string, actual ...map[string]any) {
	f.createFn = func(req container.CreateRequest) (string, int) {
		if req.Config == nil || req.Config.User != "1001:1001" {
			return "ownership-helper", 201
		}
		host := req.HostConfig
		if runtime == "podman" {
			host = &container.HostConfig{}
			for _, m := range carriedIn(req.HostConfig) {
				mode := "rw"
				if m.ReadOnly {
					mode = "ro"
				}
				host.Binds = append(host.Binds, m.Source+":"+m.Target+":"+mode+",rprivate,nosuid,nodev,rbind")
			}
		}
		body, _ := json.Marshal(map[string]any{
			"Id": inspectedID, "State": map[string]any{"Status": "created", "Running": false},
			"Config": req.Config, "HostConfig": host, "Mounts": actual,
		})
		f.inspectBody = string(body)
		return replacementTestID, 201
	}
}

// Ordinary creates must not pay for either engine lookup. There is no
// client on this provider, so either lookup would fail the test.
func TestReplacement_NoCarryNeedsNoInspect(t *testing.T) {
	p := &Provider{cfg: covRTConfig(t)}
	if err := p.verifyCarrySources(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := p.confirmCreatedCarry(t.Context(), covTeam().ID, replacementTestID, nil); err != nil {
		t.Fatal(err)
	}
}

// A restart can leave a pending transfer with the old container already
// gone. Do not let the engine create an empty volume under a missing name.
func TestReplacement_CarrySourceUnavailable(t *testing.T) {
	t.Parallel()
	first := mount.Mount{Type: mount.TypeVolume, Source: strings.Repeat("12", 32), Target: "/data"}
	second := mount.Mount{Type: mount.TypeVolume, Source: strings.Repeat("34", 32), Target: "/cache", ReadOnly: true}
	for label, reply := range map[string]string{
		"missing":          "",
		"different volume": volumeBody(first.Source, nil, nil),
		"unreadable":       "{",
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			f := &covRT{volumeBodies: map[string]string{first.Source: volumeBody(first.Source, nil, nil)}}
			if reply != "" {
				f.volumeBodies[second.Source] = reply
			}
			p := f.provider(t, covRTConfig(t))
			if err := p.saveCarry(withCarriedVolumes(t.Context(), []mount.Mount{first, second}), covTeam().ID); err != nil {
				t.Fatal(err)
			}
			if _, err := p.EnsureCrewRuntime(t.Context(), configured()); !errors.Is(err, provider.ErrRuntimeStorageUnverified) {
				t.Fatalf("create error = %v", err)
			}
			rec, err := p.readCarry(covTeam().ID)
			if err != nil || len(rec.Pending) != 2 || rec.Pending[0].Source != first.Source ||
				rec.Pending[1].Source != second.Source || !rec.Pending[1].ReadOnly || rec.ContainerID != "" {
				t.Fatalf("pending transfer = %+v, %v", rec, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, req := range f.creates {
				if req.Config != nil && req.Config.User == "1001:1001" {
					t.Fatal("created the replacement without confirming every volume")
				}
			}
		})
	}
}

func TestReplacement_ConfirmCreatedCarryBeforeStart(t *testing.T) {
	t.Parallel()
	want := mount.Mount{Type: mount.TypeVolume, Source: strings.Repeat("ef", 32), Target: "/data", ReadOnly: true}
	dockerMount := actualVolume(want.Source, want.Target, false)
	podmanMount := actualVolume(want.Source, want.Target, false)
	podmanMount["Source"] = "/var/lib/containers/storage/volumes/" + want.Source + "/_data"
	for _, tc := range []struct {
		name, runtime, inspectedID string
		actual                     map[string]any
		ok                         bool
	}{
		{"docker", "docker", replacementTestID, dockerMount, true},
		{"podman", "podman", replacementTestID, podmanMount, true},
		{"wrong container", "docker", "another-container", dockerMount, false},
		{"missing mount", "docker", replacementTestID, nil, false},
		{"wrong source", "docker", replacementTestID, actualVolume(strings.Repeat("ab", 32), want.Target, false), false},
		{"wrong destination", "docker", replacementTestID, actualVolume(want.Source, "/other", false), false},
		{"wrong mode", "podman", replacementTestID, actualVolume(want.Source, want.Target, true), false},
		{"inspect failed", "docker", replacementTestID, dockerMount, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &covRT{volumeBodies: map[string]string{want.Source: volumeBody(want.Source, nil, nil)}}
			var mounts []map[string]any
			if tc.actual != nil {
				mounts = append(mounts, tc.actual)
			}
			serveReplacement(f, tc.runtime, tc.inspectedID, mounts...)
			if tc.name == "inspect failed" {
				f.inspectStatus = 500
			}
			p := f.provider(t, covRTConfig(t))
			p.detected.Runtime = tc.runtime
			if err := p.saveCarry(withCarriedVolumes(t.Context(), []mount.Mount{want}), covTeam().ID); err != nil {
				t.Fatal(err)
			}
			id, createErr := p.EnsureCrewRuntime(t.Context(), configured())
			f.realCreate(t)
			rec, err := p.readCarry(covTeam().ID)
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			started := slices.Contains(f.starts, replacementTestID)
			if tc.ok {
				if createErr != nil || id != replacementTestID || !started || len(rec.Pending) != 0 || !rec.carriedInto(id, want.Source) {
					t.Fatalf("create = %q, %v, starts = %v, record = %+v", id, createErr, f.starts, rec)
				}
				return
			}
			if !errors.Is(createErr, provider.ErrRuntimeStorageUnverified) || started || slices.Contains(f.deletes, replacementTestID) {
				t.Fatalf("create error = %v, starts = %v, deletes = %v", createErr, f.starts, f.deletes)
			}
			if rec.ContainerID != "" || len(rec.Pending) != 1 || rec.Pending[0].Source != want.Source ||
				rec.Pending[0].Target != want.Target || !rec.Pending[0].ReadOnly {
				t.Fatalf("pending transfer = %+v", rec)
			}
		})
	}
}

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
	first := &covRT{
		volumeBodies: map[string]string{want.Source: volumeBody(want.Source, nil, nil)},
		inspectBody:  next.inspectBody,
		createFn: func(req container.CreateRequest) (string, int) {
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
	var writeErr *os.PathError
	if _, err := p.EnsureCrewRuntime(ctx, configured()); !errors.Is(err, provider.ErrRuntimeStorageUnverified) || !errors.As(err, &writeErr) || writeErr.Path != tmp {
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
