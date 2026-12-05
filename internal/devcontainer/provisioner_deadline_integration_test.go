//go:build integration

package devcontainer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

func verifyProvisionDeadlineRecovery(t *testing.T, api *client.Client, base string) {
	ctx, stop := context.WithTimeout(t.Context(), 65*time.Second)
	defer stop()

	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	instance := hex.EncodeToString(entropy[:])
	namespace := instance[:16]
	marker := "/tmp/fixture-post-create-" + namespace
	testLog := testLogger()
	installer := NewInstaller(api, testLog)
	p := NewProvisioner(api, installer, NewFeatureDownloader(t.TempDir(), testLog), testLog)
	p.SetInstanceID(instance)
	command := fmt.Sprintf(`set -eu
printf '%%s' %s > %s
trap 'rm -f %s %s.armed %s.entered' EXIT
for n in 1 2 3 4 5 6 7 8 9 10 11 12; do
  if test -f %s.armed; then
    printf '%%s' %s > %s.entered
    sleep 12
    exit 97
  fi
  sleep 0.125
done
mkdir -p /home/agent/fixture
date +%%s%%N > /home/agent/fixture/artifact-generation`, namespace, marker, marker, marker, marker,
		marker, namespace, marker)
	cfg := &Config{Image: base, PostCreateCommand: command}

	provision := func(ctx context.Context, force bool, sink ProvisionSink) (*ProvisionResult, error) {
		return p.Provision(ctx, base, cfg, "", WithForceRebuild(force), WithProvisionSink(sink))
	}

	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		images, err := api.ImageList(cleanup, client.ImageListOptions{All: true})
		if err != nil {
			t.Errorf("list private fixture outputs: %v", err)
			return
		}
		for _, image := range images.Items {
			if image.Labels[ImageInstanceLabel] != instance || image.Labels[ImageKindLabel] != ImageKindCrew {
				continue
			}
			if _, err := api.ImageRemove(cleanup, image.ID, client.ImageRemoveOptions{}); err != nil {
				t.Errorf("remove private fixture image %s: %v", image.ID, err)
			}
		}
	}()
	first, err := provision(ctx, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	alias := p.cacheTag(first.ConfigHash)
	type buildExit struct {
		err error
		at  time.Time
	}
	result := make(chan buildExit, 1)
	bounded, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	deadline, _ := bounded.Deadline()
	created := make(chan string, 1)
	go func() {
		_, err := provision(bounded, true, func(ev ProvisionEvent) {
			if ev.Step == ProvStepContainerCreate && ev.Status == ProvStatusCompleted {
				created <- ev.Detail
			}
		})
		result <- buildExit{err, time.Now()}
	}()

	watch, finishWatch := context.WithTimeout(ctx, 5*time.Second)
	defer finishWatch()
	var chosen string
	select {
	case chosen = <-created:
	case early := <-result:
		t.Fatalf("owned rebuild exited before creating scratch: %v", early.err)
	case <-watch.Done():
		t.Fatal("owned rebuild did not create its scratch")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = api.ContainerRemove(cleanup, chosen, client.ContainerRemoveOptions{Force: true})
	}()
	for watch.Err() == nil {
		out, code, err := installer.execInContainerAsUser(watch, chosen, []string{"cat", marker}, "0:0", nil)
		if err == nil && code == 0 && out == namespace {
			break
		}
		time.Sleep(45 * time.Millisecond)
	}
	if _, code, err := installer.execInContainerAsUser(watch, chosen,
		[]string{"touch", marker + ".armed"}, "0:0", nil); err != nil || code != 0 {
		t.Fatalf("arm the owned scratch hook: %d %v", code, err)
	}
	for watch.Err() == nil {
		out, code, err := installer.execInContainerAsUser(watch, chosen, []string{"cat", marker + ".entered"}, "0:0", nil)
		if err == nil && code == 0 && out == namespace {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if watch.Err() != nil {
		t.Fatal("owned hook did not prove it entered the sleep")
	}
	// The warm caller targets the same tag. It must not pass the held
	// lock, and must see the earlier image once the canceled rebuild leaves.
	type lookup struct {
		image string
		err   error
	}
	waiter := make(chan lookup, 1)
	go func() {
		out, err := provision(ctx, false, nil)
		if err != nil {
			waiter <- lookup{err: err}
			return
		}
		waiter <- lookup{image: out.CachedImage}
	}()
	select {
	case early := <-waiter:
		t.Fatalf("cache waiter bypassed the running rebuild: %+v", early)
	case <-time.After(150 * time.Millisecond):
	}

	var failed buildExit
	timer := time.NewTimer(time.Until(deadline.Add(3 * time.Second)))
	defer timer.Stop()
	select {
	case failed = <-result:
	case <-timer.C:
		t.Fatal("Docker provisioning remained blocked after the context deadline")
	}
	if !errors.Is(failed.err, context.DeadlineExceeded) {
		t.Fatalf("wanted canceled provisioning deadline, got %v", failed.err)
	}
	select {
	case found := <-waiter:
		if found.err != nil || found.image != first.CachedImage {
			t.Fatalf("waiter did not recover the preserved image: %+v", found)
		}
	case <-ctx.Done():
		t.Fatal("same-tag cache waiter remained blocked")
	}
	overrun := failed.at.Sub(deadline)
	pinned, err := api.ImageInspect(ctx, alias)
	if failed.err == nil || err != nil || dockerutil.ConfigImageID(pinned.ID) != first.CachedImage {
		t.Fatalf("failed rebuild altered the exact cache alias: job=%v inspect=%v", failed.err, err)
	}
	remaining, err := api.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range remaining.Items {
		if item.ID == chosen {
			t.Fatal("provision returned while the owned scratch still existed")
		}
	}
	retry, err := provision(ctx, true, nil)
	if err != nil || retry.CachedImage == first.CachedImage {
		t.Fatalf("explicit retry did not publish a new image or release the build lock: %v", err)
	}
	t.Logf("real deadline overrun_ms=%d failed=%t scratch_removed=true alias_preserved=true retry=true", overrun.Milliseconds(), failed.err != nil)
	if overrun > 3*time.Second {
		t.Fatalf("real postCreate passed the deadline by %s", overrun)
	}
}
