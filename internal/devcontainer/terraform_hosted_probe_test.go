//go:build terraform_hosted_probe && linux

package devcontainer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

const (
	hostedTerraformBase    = "docker.io/library/node@sha256:d20a7b8b4184bf74fe77499b5460a3d69e582bc733d50287e40c3fe791764851"
	hostedCommonUtils      = "ghcr.io/devcontainers/features/common-utils@sha256:08e5a6ad4b672301c2010944217aeea4f428a87f4349d9bbf8bc97211238674b"
	hostedTerraformFeature = "ghcr.io/devcontainers/features/terraform@sha256:bc1c2b37b85835269260a71914cfc70a6ca2e3d6f601f9a1769386f6f4e63390"
)

func TestHostedTerraformProvisionBenchmark(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 7*time.Minute)
	defer stop()
	host := os.Getenv("DOCKER_HOST")
	mode := os.Getenv("TERRAFORM_PROBE_RUNTIME")
	if !strings.HasPrefix(host, "unix:///") || (mode != "docker" && mode != "podman") {
		t.Fatal("require a coordinated local Unix runtime")
	}
	api, err := client.New(client.WithHost(host))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Close() })
	podman, err := dockerutil.DetectPodman(ctx, api)
	if err != nil || podman != (mode == "podman") {
		t.Fatalf("unexpected runtime: podman=%t, err=%v", podman, err)
	}
	if _, err := api.ImageInspect(ctx, hostedTerraformBase); err != nil {
		t.Fatalf("expected the pinned test base to be pre-pulled: %v", err)
	}
	var seed [32]byte
	if _, err := rand.Read(seed[:]); err != nil {
		t.Fatal(err)
	}
	instance := hex.EncodeToString(seed[:])
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		images, err := api.ImageList(cleanup, client.ImageListOptions{All: true})
		if err != nil {
			t.Errorf("inventory fixture images: %v", err)
			return
		}
		for _, kind := range []string{ImageKindCrew, ImageKindFeature} {
			for _, image := range images.Items {
				if image.Labels[ImageInstanceLabel] == instance && image.Labels[ImageKindLabel] == kind {
					if _, err := api.ImageRemove(cleanup, image.ID, client.ImageRemoveOptions{}); err != nil {
						t.Errorf("remove private fixture image: %v", err)
					}
				}
			}
		}
	})
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	fetch := NewFeatureDownloader(t.TempDir(), logger)
	installer := NewInstaller(api, logger)
	p := NewProvisioner(api, installer, fetch, logger)
	p.SetInstanceID(instance)

	build := func(cfg *Config, phase string, warm bool) *ProvisionResult {
		t.Helper()
		out.Reset()
		var events []ProvisionEvent
		started := time.Now()
		result, err := p.Provision(ctx, hostedTerraformBase, cfg, "", WithProvisionSink(func(ev ProvisionEvent) {
			events = append(events, ev)
		}))
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("%s failed after %s: %v", phase, elapsed, err)
		}
		if result == nil || !dockerutil.IsLocalImageID(result.CachedImage) ||
			hasStep(events, ProvStepCacheHit, ProvStatusCompleted) != warm {
			t.Fatalf("%s unexpected cache state or image identity: %v", phase, steps(events))
		}
		var featureLayerHit bool
		for _, event := range events {
			if event.Step == ProvStepImageBuildDone && strings.Contains(event.Detail, "cache_hit") {
				featureLayerHit = true
			}
		}
		t.Logf("BENCH runtime=%s phase=%s ms=%d cache_hit=%t intermediate_cache_hit=%t image=%s",
			mode, phase, elapsed.Milliseconds(), warm, featureLayerHit, result.CachedImage)
		for _, line := range strings.Split(out.String(), "\n") {
			if strings.Contains(line, "\"msg\":\"provisioning timings\"") {
				t.Log(line)
			}
		}
		if cfg.Features[hostedTerraformFeature] != nil {
			var resolved bool
			for _, feature := range result.Features {
				resolved = resolved || (feature.ID == "terraform" && feature.Digest == strings.Split(hostedTerraformFeature, "@")[1])
			}
			if !resolved {
				t.Fatal("Terraform result did not record the exact OCI digest")
			}
		}
		return result
	}
	for pair := 1; pair <= 2; pair++ {
		hook := fmt.Sprintf("printf 'hosted-fixture-%d' > /home/agent/.terraform-benchmark", pair)
		base := &Config{Image: hostedTerraformBase, Features: map[string]map[string]any{
			hostedCommonUtils: {"username": "agent", "userUid": "1001", "userGid": "1001", "installZsh": false, "upgradePackages": false},
		}, PostCreateCommand: hook}
		a := build(base, fmt.Sprintf("cold_final_%d", pair), false)
		base.Features[hostedTerraformFeature] = map[string]any{"version": "1.11.4", "tflint": "none", "terragrunt": "none"}
		b := build(base, fmt.Sprintf("add_terraform_%d", pair), false)
		if b.CachedImage == a.CachedImage {
			t.Fatal("Terraform did not create a distinct immutable artifact")
		}
		smokeHostedTerraform(t, api, installer, ctx, b.CachedImage)
		for sample := 1; sample <= 3; sample++ {
			warm := build(base, fmt.Sprintf("warm_%d_%d", pair, sample), true)
			if warm.CachedImage != b.CachedImage {
				t.Fatal("warm build did not reuse the exact verified artifact")
			}
		}
	}
}

func smokeHostedTerraform(t *testing.T, api *client.Client, installer *Installer, ctx context.Context, image string) {
	t.Helper()
	created, err := dockerutil.CreateContainer(ctx, api, client.ContainerCreateOptions{
		Config: &container.Config{Image: image, User: "1001:1001", Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", "sleep infinity"}},
		HostConfig: &container.HostConfig{NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"},
			Tmpfs: map[string]string{"/tmp": "rw,size=32m,mode=1777"}},
		Name: tempContainerName(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		zero := 0
		_, _ = api.ContainerStop(cleanup, created.ID, client.ContainerStopOptions{Timeout: &zero})
		if _, err := api.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{}); err != nil {
			t.Error(err)
		}
	}()
	if _, err := api.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	script := `test "$(id -u)" = 1001
printf '%s\n' '268000fca5c61021c6396893d9483007ba589ad9d0aaccbd7dfa8c78bf7dbe23  /usr/local/bin/terraform' | sha256sum -c -
HOME=$(mktemp -d /tmp/tf-home.XXXXXX)
cd "$HOME"
mkdir plugins
printf '%s\n' 'output "fixture" { value = "offline" }' > main.tf
printf '%s\n' 'disable_checkpoint = true' > cli.tfrc
run() { env -i HOME="$HOME" PATH=/usr/bin:/bin CHECKPOINT_DISABLE=1 TF_IN_AUTOMATION=1 TF_CLI_CONFIG_FILE="$HOME/cli.tfrc" /usr/local/bin/terraform "$@"; }
run --version | grep -Fx 'Terraform v1.11.4'
run init -backend=false -plugin-dir="$HOME/plugins" -no-color -input=false
run validate -json`
	start := time.Now()
	out, code, err := installer.execInContainerAsUser(ctx, created.ID, []string{"/bin/sh", "-ec", script}, "1001:1001", nil)
	if err != nil || code != 0 || !strings.Contains(out, "\"valid\": true") ||
		!strings.Contains(out, "Terraform has been successfully initialized") {
		t.Fatalf("offline Terraform smoke failed: exit=%d, error=%v, output=%s", code, err, out)
	}
	t.Logf("BENCH terraform_version=1.11.4 uid=1001 verified_binary=true offline_init_validate=true ms=%d", time.Since(start).Milliseconds())
}
