package devcontainer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

func TestBuildLimits_CacheHitBypassesBusyBuildSlot(t *testing.T) {
	cfg := &Config{Image: offlineBaseImage, ContainerEnv: map[string]string{"FOO": "bar"}}
	hash := configHash(offlineBaseImage, cfg, "", dockerfileGenFingerprint(offlineBaseImage, cfg))
	mock := &mockCommitClient{existingImages: []string{offlineBaseImage, cacheImageTag(hash)}}
	p := NewProvisioner(mock, nil, nil, testLogger())
	p.SetBuildLimits(BuildLimits{MaxConcurrent: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	release, err := p.acquireBuild(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	var steps []string
	res, err := p.Provision(ctx, offlineBaseImage, cfg, "", WithProvisionSink(func(ev ProvisionEvent) {
		steps = append(steps, ev.Step)
	}))
	if err != nil || res.CachedImage != fixtureImageID || slices.Contains(steps, ProvStepCapacityHold) {
		t.Fatalf("cache hit entered the build queue: result=%+v error=%v steps=%v", res, err, steps)
	}

	blocked, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	var held bool
	_, err = p.Provision(blocked, offlineBaseImage, cfg, "", WithForceRebuild(true),
		WithProvisionSink(func(ev ProvisionEvent) {
			if ev.Step == ProvStepCapacityHold && ev.Status == ProvStatusStarted && ev.Reason == "build_concurrency" {
				held = true
				stopWaiting()
			}
		}))
	if !errors.Is(err, context.Canceled) || !held || len(mock.createdContainers) != 0 {
		t.Fatalf("forced build did not honor cancellation before engine work: error=%v held=%v creates=%d",
			err, held, len(mock.createdContainers))
	}
}

func TestBuildLimits_ScratchResourcesAndReleaseAfterFailure(t *testing.T) {
	mock := &mockCommitClient{
		existingImages: []string{offlineBaseImage},
		createErr:      errors.New("fixture create failed"),
	}
	p := NewProvisioner(mock, nil, nil, testLogger())
	p.SetBuildLimits(BuildLimits{MaxConcurrent: 1, ScratchMemoryMB: 2048, ScratchCPUs: 1.5})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cfg := &Config{Image: offlineBaseImage, ContainerEnv: map[string]string{"FOO": "bar"}}
	_, err := p.Provision(ctx, offlineBaseImage, cfg, "", WithForceRebuild(true))
	if !errors.Is(err, mock.createErr) || len(mock.createdContainers) != 1 {
		t.Fatalf("want fixture create error and recorded limits: error=%v creates=%d", err, len(mock.createdContainers))
	}
	got := mock.createdContainers[0].hostCfg.Resources
	if got.Memory != 2<<30 || got.MemorySwap != got.Memory || got.NanoCPUs != 1_500_000_000 {
		t.Fatalf("scratch requested memory=%d memorySwap=%d nanoCPUs=%d", got.Memory, got.MemorySwap, got.NanoCPUs)
	}
	release, err := p.acquireBuild(ctx, nil)
	if err != nil {
		t.Fatalf("failed build held its slot: %v", err)
	}
	release()
}

func TestBuildLimits_BuildOnlyWaitsForSameServerSlots(t *testing.T) {
	p := NewBuildOnlyProvisioner(&fakeBuilder{available: true}, nil, testLogger())
	p.SetBuildLimits(BuildLimits{MaxConcurrent: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	release, err := p.acquireBuild(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	blocked, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	_, err = p.ProvisionByBuild(blocked, offlineBaseImage, &Config{}, "", WithProvisionSink(func(ev ProvisionEvent) {
		if ev.Step == ProvStepCapacityHold && ev.Status == ProvStatusStarted {
			stopWaiting()
		}
	}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("build-only path did not wait for admission: %v", err)
	}
}

func TestBuildLimits_Exit137GivesDiagnosticOnlyForCappedScratch(t *testing.T) {
	docker := newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{exitCode: 137}
	})
	installer := NewInstaller(docker, testLogger())
	ctx := context.Background()
	_, status, err := installer.execInContainer(ctx, "temp", []string{"fixture"}, nil)
	if status != 137 || err != nil {
		t.Fatalf("ordinary exec outcome changed: status=%d error=%v", status, err)
	}

	ctx = context.WithValue(ctx, scratchMemoryLimitContextKey{}, int64(2048))
	_, status, err = installer.execInContainer(ctx, "temp", []string{"fixture"}, nil)
	if status != 137 || err == nil || !strings.Contains(err.Error(), "check the engine's OOM events") ||
		!strings.Contains(err.Error(), "2048 MiB") {
		t.Fatalf("capped exec lacks an actionable exit 137 diagnostic: status=%d error=%v", status, err)
	}
}
