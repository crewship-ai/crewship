//go:build terraform_hosted_probe && linux

package devcontainer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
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
	hostedGitHubFeature    = "ghcr.io/devcontainers/features/github-cli:1"
	hostedGitHubDigest     = "sha256:bd7ab48a832228f633239277552c30b353867fef2e5b037e064b4e64f0b843f2"
	hostedTerraformFeature = "ghcr.io/devcontainers/features/terraform@sha256:bc1c2b37b85835269260a71914cfc70a6ca2e3d6f601f9a1769386f6f4e63390"
)

func TestHostedTerraformProvisionBenchmark(t *testing.T) {
	baseRef := os.Getenv("TERRAFORM_PROBE_BASE")
	if baseRef == "" {
		baseRef = hostedTerraformBase
	}
	if !strings.Contains(baseRef, "@sha256:") {
		t.Fatal("require a pinned immutable base")
	}
	graph := os.Getenv("TERRAFORM_PROBE_GRAPH")
	if graph != "explicit" && graph != "implicit" {
		t.Fatal("select explicit comparable graph or implicit qualification")
	}
	phase := os.Getenv("TERRAFORM_PROBE_PHASE")
	if phase != "cold" && phase != "additive" {
		t.Fatal("select cold or additive phase")
	}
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
	if _, err := api.ImageInspect(ctx, baseRef); err != nil {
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

	build := func(cfg *Config, phase string, warm, force bool) *ProvisionResult {
		t.Helper()
		out.Reset()
		var events []ProvisionEvent
		started := time.Now()
		result, err := p.Provision(ctx, baseRef, cfg, "", WithForceRebuild(force), WithProvisionSink(func(ev ProvisionEvent) {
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
		t.Logf("BENCH runtime=%s graph=%s base=%s phase=%s ms=%d cache_hit=%t intermediate_cache_hit=%t image=%s",
			mode, graph, baseRef, phase, elapsed.Milliseconds(), warm, featureLayerHit, result.CachedImage)
		featureSteps := make(map[string]string)
		var cachedSteps []string
		for _, line := range strings.Split(out.String(), "\n") {
			var entry struct {
				Message string `json:"msg"`
				Line    string `json:"line"`
			}
			if json.Unmarshal([]byte(line), &entry) != nil {
				continue
			}
			if entry.Message == "provisioning timings" {
				t.Log(line)
			}
			if entry.Message != "docker build" {
				continue
			}
			id, step, ok := strings.Cut(entry.Line, " ")
			if !ok || !strings.HasPrefix(id, "#") {
				continue
			}
			if strings.Contains(step, "] COPY features/") || strings.Contains(step, "] RUN cd /tmp/devcontainer-features/") {
				featureSteps[id] = step
			}
			if fields := strings.Fields(step); len(fields) > 0 && fields[0] == "CACHED" {
				if description := featureSteps[id]; description != "" {
					cachedSteps = append(cachedSteps, description)
				}
			}
		}
		t.Logf("BENCH buildkit_feature_steps=%d cached=%d", len(featureSteps), len(cachedSteps))
		for _, description := range cachedSteps {
			t.Logf("BENCH reused_layer=%s", description)
		}
		if force && (featureLayerHit || len(cachedSteps) != 0) {
			t.Fatal("a forced-cold sample reused a feature image or feature build step")
		}
		if force && mode == "docker" && len(featureSteps) == 0 {
			t.Fatal("Docker forced-cold run produced no auditable feature-step telemetry")
		}
		if cfg.Features[hostedTerraformFeature] != nil {
			want := map[string]string{
				"common-utils": strings.Split(hostedCommonUtils, "@")[1],
				"terraform":    strings.Split(hostedTerraformFeature, "@")[1],
				"github-cli":   hostedGitHubDigest,
			}
			got := make(map[string]string, len(result.Features))
			for _, feature := range result.Features {
				got[feature.ID] = feature.Digest
			}
			if !maps.Equal(got, want) {
				t.Fatalf("complete graph differs from verified manifests: wanted=%v got=%v", want, got)
			}
			t.Logf("BENCH resolved=%v", result.Features)
		}
		return result
	}
	a := &Config{Image: baseRef, Features: map[string]map[string]any{
		hostedCommonUtils: {"username": "agent", "userUid": "1001", "userGid": "1001", "installZsh": false, "upgradePackages": false},
	}, PostCreateCommand: "printf 'complete-graph-fixture' > /home/agent/.terraform-benchmark"}
	b := *a
	b.Features = maps.Clone(a.Features)
	b.Features[hostedTerraformFeature] = map[string]any{"version": "1.11.4", "tflint": "none", "terragrunt": "none"}
	if graph == "explicit" {
		b.Features[hostedGitHubFeature] = map[string]any{"version": "latest"}
	}
	var loaded *ProvisionResult
	if phase == "additive" {
		loaded = build(a, "base", false, true)
	}
	full := build(&b, phase, false, phase == "cold")
	if loaded != nil && full.CachedImage == loaded.CachedImage {
		t.Fatal("Terraform and GitHub CLI addition did not create an immutable artifact")
	}
	smokeHostedTerraform(t, api, installer, ctx, full.CachedImage)
	for sample := 1; sample <= 3; sample++ {
		warm := build(&b, fmt.Sprintf("warm_%d", sample), true, false)
		if warm.CachedImage != full.CachedImage {
			t.Fatal("warm build did not reuse the exact verified artifact")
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
/usr/bin/env PATH=/usr/local/bin:/usr/bin:/bin gh --version
run --version | grep -Fx 'Terraform v1.11.4'
run init -backend=false -plugin-dir="$HOME/plugins" -no-color -input=false
run validate -json`
	start := time.Now()
	out, code, err := installer.execInContainerAsUser(ctx, created.ID, []string{"/bin/sh", "-ec", script}, "1001:1001", nil)
	if err != nil || code != 0 || !strings.Contains(out, "\"valid\": true") ||
		!strings.Contains(out, "Terraform has been successfully initialized") {
		t.Fatalf("offline Terraform smoke failed: exit=%d, error=%v, output=%s", code, err, out)
	}
	ghVersion := ""
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "gh version ") {
			ghVersion = strings.Fields(line)[2]
		}
	}
	expectedGH := os.Getenv("TERRAFORM_PROBE_EXPECT_GH_VERSION")
	if expectedGH == "" || ghVersion != expectedGH {
		t.Fatalf("GitHub CLI installed by the verified feature ran as UID 1001 with version %q, want %q", ghVersion, expectedGH)
	}
	t.Logf("BENCH github_cli_version=%s", ghVersion)
	t.Logf("BENCH terraform_version=1.11.4 uid=1001 verified_binary=true offline_init_validate=true ms=%d", time.Since(start).Milliseconds())
}
