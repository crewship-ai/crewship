//go:build linux && podman_provision_cache

package devcontainer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// Run against the explicitly configured Podman socket with the fixture base
// already pulled. The second provision gets a fresh in-memory image list.
func TestPodmanProvisionWarmCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	api, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Close() })
	if !strings.HasPrefix(api.DaemonHost(), "unix://") {
		t.Fatal("require a Podman Unix endpoint")
	}
	if ok, err := dockerutil.DetectPodman(ctx, api); err != nil || !ok {
		t.Fatalf("require Podman, got detected=%t err=%v", ok, err)
	}

	base := os.Getenv("PODMAN_CACHE_BASE")
	if base == "" {
		t.Fatal("require a local PODMAN_CACHE_BASE fixture")
	}
	if _, err := api.ImageInspect(ctx, base); err != nil {
		t.Fatalf("require locally prepared fixture %s: %v", base, err)
	}
	var identity [32]byte
	if _, err := rand.Read(identity[:]); err != nil {
		t.Fatal(err)
	}
	instance := hex.EncodeToString(identity[:])
	baseTag := "localhost/crewship-ci-podman-base:" + instance[:12]
	var imageRefs []string
	var setupID string
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if setupID != "" {
			zero := 0
			_, _ = api.ContainerStop(cleanup, setupID, client.ContainerStopOptions{Timeout: &zero})
			if _, err := api.ContainerRemove(cleanup, setupID, client.ContainerRemoveOptions{}); err != nil {
				t.Errorf("remove setup container: %v", err)
			}
		}
		for _, ref := range append(imageRefs, baseTag) {
			if _, err := api.ImageRemove(cleanup, ref, client.ImageRemoveOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
				t.Errorf("remove fixture image %s: %v", ref, err)
			}
		}
	})

	setup, err := dockerutil.CreateContainer(ctx, api, client.ContainerCreateOptions{
		Config:     &container.Config{Image: base, Cmd: []string{"sleep", "infinity"}},
		HostConfig: &container.HostConfig{NetworkMode: "none"},
		Name:       tempContainerName(),
	})
	if err != nil {
		t.Fatal(err)
	}
	setupID = setup.ID
	if _, err := api.ContainerStart(ctx, setup.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}

	log := testLogger()
	installer := NewInstaller(api, log)
	// The fixture feature uses POSIX shell commands only. Keep the fixture
	// independent of package repositories and the production feature catalog.
	const setupShell = `printf '#!/bin/sh\nexec /bin/sh "%s"\n' '$@' > /bin/bash; chmod 0755 /bin/bash`
	if out, code, err := installer.execInContainerAsUser(ctx, setup.ID, []string{"sh", "-ec", setupShell}, "0:0", nil); err != nil || code != 0 {
		t.Fatalf("prepare base shell: exit=%d, %v, %s", code, err, out)
	}
	committed, err := api.ContainerCommit(ctx, setup.ID, client.ContainerCommitOptions{Reference: baseTag})
	if err != nil {
		t.Fatal(err)
	}
	resolvedBase, err := dockerutil.VerifiedCommitID(ctx, api, committed.ID)
	if err != nil {
		t.Fatal(err)
	}

	const ref = "ghcr.io/crewship-ai/fixtures/podman-warm-cache:1"
	featureDir := t.TempDir()
	covSeedFeature(t, featureDir, ref, `{"id":"podman-warm-cache","version":"1"}`)
	download := NewFeatureDownloader(featureDir, log)
	cfg := &Config{Image: resolvedBase, Features: map[string]map[string]any{ref: {}}}
	provision := func() (*ProvisionResult, []ProvisionEvent) {
		t.Helper()
		p := NewProvisioner(api, installer, download, log)
		p.SetInstanceID(instance)
		p.digestResolver = dockerutil.NewDigestResolver(0, time.Nanosecond)
		var events []ProvisionEvent
		result, err := p.Provision(ctx, resolvedBase, cfg, "", WithProvisionSink(func(ev ProvisionEvent) {
			events = append(events, ev)
		}))
		if err != nil {
			t.Fatal(err)
		}
		return result, events
	}

	first, cold := provision()
	if !hasStep(cold, ProvStepFeatureInstall, ProvStatusCompleted) || hasStep(cold, ProvStepCacheHit, ProvStatusCompleted) {
		t.Fatalf("cold provisioning did not install the fixture feature: %v", steps(cold))
	}
	id, err := dockerutil.VerifiedCommitID(ctx, api, first.CachedImage)
	if err != nil || id != first.CachedImage {
		t.Fatalf("cold artifact %q is not an immutable Podman ID: %v", first.CachedImage, err)
	}
	alias := namespacedTag(cacheImageRepoPrefix, instance, first.ConfigHash)
	imageRefs = []string{alias, id}
	listed, err := api.ImageInspect(ctx, alias)
	if err != nil || dockerutil.ConfigImageID(listed.ID) != id {
		t.Fatalf("expected cache alias %q to resolve to %q: %v", alias, id, err)
	}

	second, warm := provision()
	cache := requireStep(t, warm, ProvStepCacheHit)
	if cache.Status != ProvStatusCompleted || cache.Tag != alias ||
		hasStep(warm, ProvStepContainerCreate, ProvStatusCompleted) || second.CachedImage != id {
		t.Fatalf("warm cache changed image or built a container: image=%q want=%q events=%v", second.CachedImage, id, steps(warm))
	}
	t.Logf("%s kept immutable image %s", ProvStepCacheHit, id)
}
