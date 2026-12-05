package devcontainer

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/client"
)

type podmanBuildProbe struct {
	CommitClient
	host       string
	reply      string
	id         string
	labels     map[string]string
	buildOpts  client.ImageBuildOptions
	dockerfile string
}

func (p *podmanBuildProbe) DaemonHost() string { return p.host }

func (p *podmanBuildProbe) ImageBuild(_ context.Context, context io.Reader, opts client.ImageBuildOptions) (client.ImageBuildResult, error) {
	p.buildOpts = opts
	archive := tar.NewReader(context)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return client.ImageBuildResult{}, err
		}
		if header.Name == "Dockerfile" {
			raw, err := io.ReadAll(archive)
			if err != nil {
				return client.ImageBuildResult{}, err
			}
			p.dockerfile = string(raw)
		}
	}
	return client.ImageBuildResult{Body: io.NopCloser(strings.NewReader(p.reply))}, nil
}

func (p *podmanBuildProbe) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	var result client.ImageInspectResult
	result.ID = p.id
	result.Config = &dockerspec.DockerOCIImageConfig{}
	result.Config.Labels = p.labels
	return result, nil
}

func TestPodmanFeatureBuildUsesReturnedImmutableID(t *testing.T) {
	const dockerfile = "FROM scratch\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		t.Fatal(err)
	}
	owner, key := strings.Repeat("a", 64), strings.Repeat("b", 64)
	id := "sha256:" + strings.Repeat("c", 64)
	api := &podmanBuildProbe{
		host:   "unix:///run/user/1001/podman/podman.sock",
		id:     id,
		labels: imageBuildLabels(owner, ImageKindFeature, key),
		reply:  "{\"stream\":\"RUN feature\\n\"}\n{\"aux\":{\"ID\":\"" + id + "\"}}\n",
	}
	builder := newPodmanFeatureBuilder(api, t.TempDir())
	if builder == nil {
		t.Fatal("builder unavailable for configured local UNIX endpoint")
	}
	tag := featureImageTag(owner, key)
	var log []string
	gotID, err := builder.build(t.Context(), dir, tag, key, func(line string) { log = append(log, line) }, true)
	if err != nil || gotID != id {
		t.Fatalf("build = %q, %v", gotID, err)
	}
	if len(log) != 1 || log[0] != "RUN feature" || api.dockerfile != dockerfile {
		t.Fatalf("unexpected stream or context: %q, %q", log, api.dockerfile)
	}
	if opts := api.buildOpts; !opts.NoCache || !opts.Remove || !opts.ForceRemove || len(opts.Tags) != 1 || opts.Tags[0] != tag {
		t.Fatalf("unexpected forced build request: %+v", opts)
	}
	if hosts := api.buildOpts.ExtraHosts; len(hosts) != 1 || hosts[0] != `["host.docker.internal:host-gateway"]` {
		t.Fatalf("expected a single JSON-encoded Podman extra-host list, got %q", hosts)
	}
	api.id = "sha256:" + strings.Repeat("d", 64)
	if _, err := builder.build(t.Context(), dir, tag, key, nil, false); err == nil {
		t.Fatal("accepted a tag referring to a different build artifact")
	}
	api.id = id
	api.labels = imageBuildLabels(owner, ImageKindFeature, key[:12]+strings.Repeat("c", 52))
	if _, err := builder.build(t.Context(), dir, tag, key, nil, false); err == nil {
		t.Fatal("accepted a different staged-input key sharing the tag prefix")
	}
	api.host = "tcp://127.0.0.1:8000"
	if newPodmanFeatureBuilder(api, t.TempDir()) != nil {
		t.Fatal("enabled experimental feature builder on a TCP daemon")
	}
}

func TestPodmanBuildStreamNeedsSuccessAuxiliaryImageID(t *testing.T) {
	for _, line := range []string{
		`{"stream":"Successfully built cccccccccccc"}`,
		`{"errorDetail":{"message":"feature failed"}}`,
		`{"aux":{"ID":"short-id"}}`,
	} {
		if _, err := readPodmanBuildID(strings.NewReader(line), nil); err == nil {
			t.Errorf("accepted stream %s without a successful immutable image result", line)
		}
	}
}

func TestPodmanBuildStreamScrubsDebugOutput(t *testing.T) {
	const dummy = "fixture-proxy-token"
	var got []string
	stream := strings.NewReader(`{"stream":"INFO API_KEY=fixture-proxy-token\n"}` + "\n" +
		`{"aux":{"ID":"sha256:` + strings.Repeat("a", 64) + `"}}`)
	if _, err := readPodmanBuildID(stream, func(line string) { got = append(got, line) }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || strings.Contains(got[0], dummy) || !strings.Contains(got[0], "INFO") {
		t.Fatalf("unexpected or unredacted debug line: %v", got)
	}
}

func TestPodmanBuildContextLimit(t *testing.T) {
	var data strings.Builder
	bounded := &boundedBuildContext{w: &data, left: 3}
	if n, err := bounded.Write([]byte("abc")); err != nil || n != 3 {
		t.Fatalf("first write: %d, %v", n, err)
	}
	if n, err := bounded.Write([]byte("def")); err == nil || n != 0 || data.String() != "abc" {
		t.Fatalf("overflow write: %d, %v, %q", n, err, data.String())
	}
}

func TestPodmanFeatureBuildDoesNotAliasFeatureDirectories(t *testing.T) {
	builder := newPodmanFeatureBuilder(&podmanBuildProbe{host: "unix:///run/podman/podman.sock"}, t.TempDir())
	features := []*ResolvedFeature{
		{Ref: "example.com/a/shared", Metadata: FeatureMetadata{ID: "shared"}},
		{Ref: "example.com/b/shared", Metadata: FeatureMetadata{ID: "shared"}},
	}
	if builder.supportsBuild(t.Context(), features, nil) {
		t.Fatal("duplicate feature IDs would overwrite a staged feature")
	}
}

func TestPodmanFeatureBuildLeavesCallerOptionsOutOfImageHistory(t *testing.T) {
	builder := newPodmanFeatureBuilder(&podmanBuildProbe{host: "unix:///run/podman/podman.sock"}, t.TempDir())
	feature := &ResolvedFeature{Ref: "example.com/features/configuration", Metadata: FeatureMetadata{ID: "configuration"}}
	features := []*ResolvedFeature{feature}
	if builder.supportsBuild(t.Context(), features, map[string]map[string]any{feature.Ref: {"option": "first line\nsecond line"}}) {
		t.Fatal("a caller-supplied option must stay on the exec path")
	}
	feature.Metadata.Options = map[string]any{"option": map[string]any{"default": "first line\nsecond line"}}
	if builder.supportsBuild(t.Context(), features, nil) {
		t.Fatal("a multiline default must stay on the exec path")
	}
}

func TestPodmanFeatureBuildAcceptsCrewshipCommonUtilsDefaults(t *testing.T) {
	var config Config
	config.EnsureAgentUser()
	options := config.Features[commonUtilsFeatureRef]
	if !featureOptionsSafeForImageHistory(ResolvedFeature{Ref: commonUtilsFeatureRef}, options) {
		t.Fatal("canonical agent account and options were rejected")
	}
	if featureOptionsSafeForImageHistory(ResolvedFeature{Ref: "example.com/other/common-utils:2"}, options) {
		t.Fatal("accepted options for an unrelated feature")
	}
	options["username"] = "custom-account"
	if featureOptionsSafeForImageHistory(ResolvedFeature{Ref: commonUtilsFeatureRef}, options) {
		t.Fatal("accepted a noncanonical account whose value would reach image history")
	}
}

func TestPodmanFeatureBuildAcceptsOnlyReviewedCatalogOptions(t *testing.T) {
	tests := []struct {
		feature ResolvedFeature
		options map[string]any
	}{
		{
			feature: ResolvedFeature{
				Ref:      "ghcr.io/devcontainers/features/terraform@sha256:bc1c2b37b85835269260a71914cfc70a6ca2e3d6f601f9a1769386f6f4e63390",
				Digest:   "sha256:bc1c2b37b85835269260a71914cfc70a6ca2e3d6f601f9a1769386f6f4e63390",
				Metadata: FeatureMetadata{ID: "terraform"},
			},
			options: map[string]any{"version": "1.11.4", "tflint": "none", "terragrunt": "none"},
		},
		{
			feature: ResolvedFeature{
				Ref:      "ghcr.io/devcontainers/features/github-cli:1",
				Digest:   "sha256:bd7ab48a832228f633239277552c30b353867fef2e5b037e064b4e64f0b843f2",
				Metadata: FeatureMetadata{ID: "github-cli"},
			},
			options: map[string]any{"version": "latest"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.feature.Metadata.ID, func(t *testing.T) {
			if !featureOptionsSafeForImageHistory(tc.feature, tc.options) {
				t.Fatal("reviewed manifest and exact options were rejected")
			}
			for _, value := range []any{"private-value", []string{"private-value"}} {
				options := maps.Clone(tc.options)
				options["version"] = value
				if featureOptionsSafeForImageHistory(tc.feature, options) {
					t.Fatal("caller-controlled version would reach image history")
				}
			}
			options := maps.Clone(tc.options)
			options["extra"] = "private-value"
			if featureOptionsSafeForImageHistory(tc.feature, options) {
				t.Fatal("unreviewed option would reach image history")
			}
			changed := tc.feature
			changed.Digest = ""
			if featureOptionsSafeForImageHistory(changed, tc.options) {
				t.Fatal("manifest with unknown provenance accepted")
			}
			changed.Digest = "sha256:" + strings.Repeat("a", 64)
			if featureOptionsSafeForImageHistory(changed, tc.options) {
				t.Fatal("an unreviewed digest for the same feature reference was accepted")
			}
			changed = tc.feature
			changed.Ref = "example.invalid/features/" + changed.Metadata.ID
			if featureOptionsSafeForImageHistory(changed, tc.options) {
				t.Fatal("unrelated collection accepted")
			}
		})
	}
}

func TestPodmanFeatureBuildLeasesResolvedBaseBeforeBuild(t *testing.T) {
	configs := t.TempDir()
	base := writePodmanTestBaseConfig(t, configs, `{"os":"linux","config":{}}`)
	probe := &podmanBuildProbe{host: "unix:///run/podman/podman.sock", id: base}
	builder := newPodmanFeatureBuilder(probe, configs)
	p := NewProvisioner(probe, nil, nil, nil)
	stopped := errors.New("stop before staging")
	var refs []string
	_, err := p.buildFeatureImage(t.Context(), builder, base, nil, nil, nil, func(string) {}, nil, true,
		func(_ context.Context, ids ...string) error {
			refs = append(refs, ids...)
			return stopped
		})
	if !errors.Is(err, stopped) || len(refs) != 1 || refs[0] != base || len(probe.buildOpts.Tags) != 0 {
		t.Fatalf("build result error=%v acquired=%v options=%+v", err, refs, probe.buildOpts)
	}
}

func TestPodmanFeatureDockerfileKeepsOldPrefixIsolated(t *testing.T) {
	old := &ResolvedFeature{Metadata: FeatureMetadata{ID: "old", ContainerEnv: map[string]string{"FEATURE_VAR": "deferred"}}}
	more := &ResolvedFeature{Metadata: FeatureMetadata{ID: "next"}}
	single, err := GenerateDockerfile(DockerfileBuild{
		BaseImage: "example.com/base:1", Features: []*ResolvedFeature{old}, PodmanFeatureLayer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	added, err := GenerateDockerfile(DockerfileBuild{
		BaseImage: "example.com/base:1", Features: []*ResolvedFeature{old, more}, PodmanFeatureLayer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(added, single) || !strings.Contains(added, "USER 0:0\n") ||
		strings.Contains(added, "--mount=type=cache") || strings.Contains(added, "ENV FEATURE_VAR") {
		t.Fatalf("unsafe or changed prefix after adding feature: %s", added)
	}
}

func TestPodmanFeatureBuildPinsResolvedBaseImage(t *testing.T) {
	first := "sha256:" + strings.Repeat("a", 64)
	second := "sha256:" + strings.Repeat("b", 64)
	api := &podmanBuildProbe{id: first}
	p := NewProvisioner(api, nil, nil, nil)
	localTag := FeatureImageTagPrefix + "resolved-base"

	base, err := p.podmanFeatureBase(t.Context(), localTag)
	if err != nil || base != first {
		t.Fatalf("first base = %q, %v", base, err)
	}
	dir1, _, tag1, _, err := stageFeatureBuildContext("", base, nil, nil, nil, "", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir1) })

	api.id = second
	base, err = p.podmanFeatureBase(t.Context(), localTag)
	if err != nil || base != second {
		t.Fatalf("refreshed base = %q, %v", base, err)
	}
	dir2, _, tag2, _, err := stageFeatureBuildContext("", base, nil, nil, nil, "", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir2) })
	if tag1 == tag2 {
		t.Fatal("an updated immutable base must replace the feature cache key")
	}
}

func writePodmanTestBaseConfig(t *testing.T, dir, raw string) string {
	t.Helper()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
	if err := os.WriteFile(filepath.Join(dir, digest+".json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return "sha256:" + digest
}

func TestPodmanFeatureBaseRequiresMatchingCompatibleConfig(t *testing.T) {
	dir := t.TempDir()
	b := newPodmanFeatureBuilder(&podmanBuildProbe{host: "unix:///run/podman/podman.sock"}, dir)
	for _, tc := range []struct {
		name, raw  string
		compatible bool
	}{
		{"minimal OCI", `{"os":"linux","config":{}}`, true},
		{"standard Docker", `{"os":"linux","config":{"Cmd":["bash"],"Env":["X=Y"],"Entrypoint":null}}`, true},
		{"ONBUILD", `{"os":"linux","config":{"OnBuild":["RUN true"]}}`, false},
		{"SHELL", `{"os":"linux","config":{"Shell":["/bin/bash","-c"]}}`, false},
		{"ENTRYPOINT", `{"os":"linux","config":{"Entrypoint":["/entrypoint.sh"]}}`, false},
		{"VOLUME", `{"os":"linux","config":{"Volumes":{"/cache":{}}}}`, false},
		{"escaped arguments", `{"os":"linux","config":{"ArgsEscaped":true}}`, false},
		{"wrong OS", `{"os":"windows","config":{}}`, false},
		{"missing config", `{"os":"linux"}`, false},
		{"malformed", `{"os":"linux","config":!`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := writePodmanTestBaseConfig(t, dir, tc.raw)
			if got := b.supportsBase(id); got != tc.compatible {
				t.Fatalf("compatible=%v, want %v", got, tc.compatible)
			}
		})
	}
	other := strings.Repeat("a", 64)
	if b.supportsBase("sha256:" + other) {
		t.Fatal("accepted a base with no config proof")
	}
	if err := os.WriteFile(filepath.Join(dir, other+".json"), []byte(`{"os":"linux","config":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if b.supportsBase("sha256:" + other) {
		t.Fatal("accepted compatible config bytes for a different resolved ID")
	}
	raw := `{"os":"linux","config":{}}` + strings.Repeat(" ", podmanFeatureBaseConfigLimit)
	if b.supportsBase(writePodmanTestBaseConfig(t, dir, raw)) {
		t.Fatal("accepted an oversized config proof")
	}
}

func TestPodmanFeatureBuildFallsBackBeforeStagingWithoutProof(t *testing.T) {
	base := "sha256:" + strings.Repeat("a", 64)
	probe := &podmanBuildProbe{host: "unix:///run/podman/podman.sock", id: base}
	builder := newPodmanFeatureBuilder(probe, t.TempDir())
	p := NewProvisioner(probe, nil, nil, nil)
	got, err := p.buildFeatureImage(t.Context(), builder, base, nil, nil, nil, func(string) {}, nil, true)
	if err != nil || got != "" || len(probe.buildOpts.Tags) != 0 {
		t.Fatalf("missing proof must defer to the in-container installer: image=%q err=%v build=%v", got, err, probe.buildOpts)
	}
}
