//go:build integration && linux

package devcontainer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// Use a disposable fixture and an already-local base with sh, bash, git and
// standard coreutils. No repository pull or installed Crewship database is
// part of this test.
func TestPodmanFeatureLayerLifecycle_Real(t *testing.T) {
	socket := os.Getenv("CREWSHIP_PODMAN_TEST_SOCKET")
	base := os.Getenv("CREWSHIP_PODMAN_TEST_BASE_ID")
	configs := os.Getenv(podmanFeatureBaseConfigsEnv)
	if socket == "" || base == "" || !filepath.IsAbs(configs) {
		t.Fatal("set CREWSHIP_PODMAN_TEST_SOCKET, CREWSHIP_PODMAN_TEST_BASE_ID and an absolute CREWSHIP_EXPERIMENTAL_PODMAN_BASE_CONFIG_DIR for the fixture")
	}
	if !filepath.IsAbs(socket) || !dockerutil.IsLocalImageID(base) {
		t.Fatal("require an absolute Unix socket path and an immutable local base ID")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	api, err := client.New(client.WithHost("unix://" + socket))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Close() })
	if _, err := dockerutil.VerifiedCommitID(ctx, api, base); err != nil {
		t.Fatalf("require preloaded test base: %v", err)
	}

	var identity [32]byte
	if _, err := rand.Read(identity[:]); err != nil {
		t.Fatal(err)
	}
	instance := hex.EncodeToString(identity[:])
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		images, err := api.ImageList(cleanup, client.ImageListOptions{All: true})
		if err != nil {
			t.Errorf("list fixture images for cleanup: %v", err)
			return
		}
		for _, img := range images.Items {
			if img.Labels[ImageInstanceLabel] != instance {
				continue
			}
			// Remove final images before their source feature images.
			if img.Labels[ImageKindLabel] == ImageKindCrew {
				removePodmanTestImage(t, cleanup, api, img.ID)
			}
		}
		for _, img := range images.Items {
			if img.Labels[ImageInstanceLabel] == instance && img.Labels[ImageKindLabel] == ImageKindFeature {
				removePodmanTestImage(t, cleanup, api, img.ID)
			}
		}
	})

	t.Setenv(podmanFeatureBuilderEnv, "1")
	if builder := newPodmanFeatureBuilder(api, configs); builder == nil || !builder.supportsBase(base) {
		t.Fatal("the test base needs a matching compatible raw config blob")
	}
	downloader := NewFeatureDownloader(t.TempDir(), testLogger())
	firstRef := writePodmanTestFeature(t, downloader, "perf-first", "", `
		mkdir -p /home/agent /usr/local/bin
		ln -s "$(command -v git)" /usr/local/bin/crewship-probe-git
		head -c 16 /dev/urandom | od -An -tx1 > /opt/feature-version
	`, `printf 'feature:%s\n' "$(id -u)" > /home/agent/lifecycle`)
	nextRef := writePodmanTestFeature(t, downloader, "perf-next", "perf-first", `
		touch /opt/feature-next
	`, `printf 'next:%s\n' "$(id -u)" >> /home/agent/lifecycle`)
	installer := NewInstaller(api, testLogger())
	p := NewProvisioner(api, installer, downloader, testLogger())
	p.SetInstanceID(instance)
	build := func(addFeature, force bool) *ProvisionResult {
		t.Helper()
		features := map[string]map[string]any{firstRef: {}}
		if addFeature {
			features[nextRef] = map[string]any{}
		}
		cfg := &Config{
			Image:    base,
			Features: features,
			ContainerEnv: map[string]string{
				"CREWSHIP_PROBE_FINAL_ENV": "baked",
			},
			PostCreateCommand: `test -z "${CREWSHIP_PROBE_FINAL_ENV:-}" && printf 'root:%s\n' "$(id -u)" >> /home/agent/lifecycle`,
		}
		var built bool
		res, err := p.Provision(ctx, base, cfg, "",
			WithForceRebuild(force), WithRequiredBinaries([]string{"crewship-probe-git"}),
			WithProvisionSink(func(ev ProvisionEvent) {
				built = built || ev.Step == ProvStepImageBuildDone && ev.Status == ProvStatusCompleted
			}))
		if err != nil || res == nil || !built || !dockerutil.IsLocalImageID(res.CachedImage) {
			t.Fatalf("opted-in provision add=%t force=%t = %#v, %v, feature build=%t", addFeature, force, res, err, built)
		}
		return res
	}
	inspect := func(id, hooks string, added bool) string {
		t.Helper()
		created, err := dockerutil.CreateContainer(ctx, api, client.ContainerCreateOptions{
			Config: &container.Config{Image: id, Entrypoint: []string{"sleep", "infinity"}, User: "1001:1001"},
			HostConfig: &container.HostConfig{
				ReadonlyRootfs: true, NetworkMode: "none", CapDrop: []string{"ALL"},
			},
			Name: tempContainerName(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			zero := 0
			_, _ = api.ContainerStop(cleanup, created.ID, client.ContainerStopOptions{Timeout: &zero})
			if _, err := api.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
				t.Errorf("remove fixture runtime: %v", err)
			}
		}()
		if _, err := api.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		script := `test "$CREWSHIP_PROBE_FINAL_ENV" = baked && test "$(cat /home/agent/lifecycle)" = "$1" && crewship-probe-git --version >&2 && `
		if added {
			script += "test -f /opt/feature-next && "
		}
		out, code, err := installer.execInContainerAsUser(ctx, created.ID,
			[]string{"sh", "-c", script + "cat /opt/feature-version", "fixture", hooks}, "1001:1001", nil)
		if err != nil || code != 0 || !strings.Contains(out, "git version ") {
			t.Fatalf("run CLI and inspect lifecycle on %s: exit=%d, %v, %q", id, code, err, out)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		return strings.TrimSpace(lines[len(lines)-1])
	}

	initial := build(false, false)
	firstVersion := inspect(initial.CachedImage, "feature:1001\nroot:1001", false)
	added := build(true, false)
	hooks := "feature:1001\nnext:1001\nroot:1001"
	if got := inspect(added.CachedImage, hooks, true); got != firstVersion {
		t.Fatalf("adding a feature reran the unchanged prefix: %q, want %q", got, firstVersion)
	}
	rebuilt := build(true, true)
	if rebuilt.CachedImage == added.CachedImage || inspect(rebuilt.CachedImage, hooks, true) == firstVersion {
		t.Fatal("explicit rebuild reused the previous feature installation")
	}
	selected, err := api.ImageInspect(ctx, p.cacheTag(rebuilt.ConfigHash))
	if err != nil || dockerutil.ConfigImageID(selected.ID) != rebuilt.CachedImage || inspect(added.CachedImage, hooks, true) != firstVersion {
		t.Fatalf("published tag or previous immutable artifact changed: selected=%s, err=%v", selected.ID, err)
	}
}

func writePodmanTestFeature(t *testing.T, downloader *FeatureDownloader, id, after, install, postCreate string) string {
	t.Helper()
	ref := "example.invalid/features/" + id + ":1"
	dir := downloader.cachePathFor(ref)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	metadata := fmt.Sprintf(`{"id":%q,"installsAfter":[%q],"postCreateCommand":%q}`, id, after, postCreate)
	for name, contents := range map[string]string{"install.sh": install, "devcontainer-feature.json": metadata} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return ref
}

func removePodmanTestImage(t *testing.T, ctx context.Context, api *client.Client, id string) {
	t.Helper()
	if _, err := api.ImageRemove(ctx, id, client.ImageRemoveOptions{}); err != nil {
		t.Errorf("remove labelled fixture image %s: %v", id, err)
	}
}
