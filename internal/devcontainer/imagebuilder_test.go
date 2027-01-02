package devcontainer

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeBuilder is an ImageBuilder test double: it records build invocations and
// never touches Docker.
type fakeBuilder struct {
	available bool
	builds    []string // tags built
	buildErr  error
}

func (f *fakeBuilder) Available() bool { return f.available }

func (f *fakeBuilder) Build(_ context.Context, _, tag string, onLog func(string)) error {
	f.builds = append(f.builds, tag)
	if onLog != nil {
		onLog("#1 [internal] load build definition")
	}
	return f.buildErr
}

func TestStageBuildContext_WritesDockerfileAndFeatures(t *testing.T) {
	t.Parallel()

	featDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(featDir, "install.sh"), []byte("#!/bin/sh\necho hi"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(featDir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(featDir, "scripts", "helper.sh"), []byte("echo nested"), 0o644); err != nil {
		t.Fatal(err)
	}

	features := []*ResolvedFeature{
		{Ref: "ghcr.io/devcontainers/features/common-utils:2", Dir: featDir, Metadata: FeatureMetadata{ID: "common-utils"}},
	}
	ctxDir, dockerfile, tag, err := stageBuildContext("ubuntu:22.04", features, nil, nil)
	if err != nil {
		t.Fatalf("stageBuildContext: %v", err)
	}
	defer os.RemoveAll(ctxDir)

	// Dockerfile written to context root.
	if got, err := os.ReadFile(filepath.Join(ctxDir, "Dockerfile")); err != nil || string(got) != dockerfile {
		t.Fatalf("Dockerfile not written correctly: err=%v", err)
	}
	// Feature files staged (including nested dirs).
	if _, err := os.Stat(filepath.Join(ctxDir, "features", "common-utils", "install.sh")); err != nil {
		t.Errorf("install.sh not staged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ctxDir, "features", "common-utils", "scripts", "helper.sh")); err != nil {
		t.Errorf("nested file not staged: %v", err)
	}
	// Tag is deterministic and namespaced.
	if !strings.HasPrefix(tag, "crewship-feat:") {
		t.Errorf("unexpected tag %q", tag)
	}
	ctxDir2, _, tag2, err := stageBuildContext("ubuntu:22.04", features, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(ctxDir2)
	if tag != tag2 {
		t.Errorf("tag not deterministic: %q vs %q", tag, tag2)
	}
}

// TestStageBuildContext_TagReflectsFeatureContent guards the cache key against
// silently reusing a stale image when a feature republishes new files under the
// same ref/options — i.e. when the generated Dockerfile is byte-identical but
// the feature's own files changed.
func TestStageBuildContext_TagReflectsFeatureContent(t *testing.T) {
	t.Parallel()

	mkFeature := func(body string) []*ResolvedFeature {
		d := t.TempDir()
		if err := os.WriteFile(filepath.Join(d, "install.sh"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return []*ResolvedFeature{
			{Ref: "ghcr.io/devcontainers/features/common-utils:2", Dir: d, Metadata: FeatureMetadata{ID: "common-utils"}},
		}
	}

	ctx1, df1, tag1, err := stageBuildContext("ubuntu:22.04", mkFeature("#!/bin/sh\necho v1"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(ctx1)
	ctx2, df2, tag2, err := stageBuildContext("ubuntu:22.04", mkFeature("#!/bin/sh\necho v2"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(ctx2)

	// Precondition: same base image, ref, and options → identical Dockerfile,
	// so the only thing that differs is the feature's file content.
	if df1 != df2 {
		t.Fatalf("precondition failed: Dockerfiles differ (%q vs %q)", df1, df2)
	}
	// The tag MUST change when feature content changes, or the exact-tag fast
	// path would silently reuse a stale image.
	if tag1 == tag2 {
		t.Errorf("tag must change when feature content changes; both = %q", tag1)
	}
}

func TestProvision_UsesBuildKitWhenAvailable(t *testing.T) {
	cacheDir := t.TempDir()
	ref := "ghcr.io/devcontainers/features/common-utils:2"
	covSeedFeature(t, cacheDir, ref, `{"id":"common-utils","version":"2"}`)

	exec := newCovExecClient(nil)
	mock := &mockCommitClient{}
	p := newCovProvisioner(mock, exec, cacheDir)
	fb := &fakeBuilder{available: true}
	p.SetImageBuilder(fb)

	cfg := &Config{Image: "ubuntu:22.04", Features: map[string]map[string]any{ref: nil}}
	res, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}

	// BuildKit built exactly one feature image.
	if len(fb.builds) != 1 || !strings.HasPrefix(fb.builds[0], "crewship-feat:") {
		t.Fatalf("expected one feature-image build, got %v", fb.builds)
	}
	// Temp container created FROM the feature image, not the raw base.
	if len(mock.createdContainers) != 1 {
		t.Fatalf("expected 1 temp container, got %d", len(mock.createdContainers))
	}
	if got := mock.createdContainers[0].config.Image; got != fb.builds[0] {
		t.Errorf("temp container base = %q, want feature image %q", got, fb.builds[0])
	}
	// Features were baked by BuildKit → no install.sh ran in the container.
	for i := range exec.execs {
		if strings.Contains(exec.execCmd(i), "install.sh") {
			t.Errorf("install.sh should not run in-container on BuildKit path: %q", exec.execCmd(i))
		}
	}
	// Still produces the final cached image.
	if res.CachedImage == "" || len(mock.commitRefs) != 1 {
		t.Errorf("expected a committed cached image, got %q / %v", res.CachedImage, mock.commitRefs)
	}
}

func TestProvision_FallsBackWhenBuildKitUnavailable(t *testing.T) {
	cacheDir := t.TempDir()
	ref := "ghcr.io/devcontainers/features/common-utils:2"
	covSeedFeature(t, cacheDir, ref, `{"id":"common-utils","version":"2"}`)

	exec := newCovExecClient(nil)
	mock := &mockCommitClient{}
	p := newCovProvisioner(mock, exec, cacheDir)
	p.SetImageBuilder(&fakeBuilder{available: false})

	cfg := &Config{Image: "ubuntu:22.04", Features: map[string]map[string]any{ref: nil}}
	if _, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, ""); err != nil {
		t.Fatalf("Provision: %v", err)
	}

	// Temp container created from the raw base image.
	if got := mock.createdContainers[0].config.Image; got != "ubuntu:22.04" {
		t.Errorf("temp container base = %q, want raw base", got)
	}
	// Features installed in-container → install.sh ran.
	ranInstall := false
	for i := range exec.execs {
		if strings.Contains(exec.execCmd(i), "install.sh") {
			ranInstall = true
		}
	}
	if !ranInstall {
		t.Error("expected install.sh to run in-container on fallback path")
	}
}

func TestProvision_BuildKitBuildErrorSurfaces(t *testing.T) {
	cacheDir := t.TempDir()
	ref := "ghcr.io/devcontainers/features/common-utils:2"
	covSeedFeature(t, cacheDir, ref, `{"id":"common-utils","version":"2"}`)

	p := newCovProvisioner(&mockCommitClient{}, newCovExecClient(nil), cacheDir)
	p.SetImageBuilder(&fakeBuilder{available: true, buildErr: context.DeadlineExceeded})

	cfg := &Config{Image: "ubuntu:22.04", Features: map[string]map[string]any{ref: nil}}
	if _, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, ""); err == nil {
		t.Fatal("expected build error to surface, got nil")
	}
}

func TestDockerBuildArgs_ZstdExportKeepsTheTag(t *testing.T) {
	t.Parallel()
	got := strings.Join(dockerBuildArgs("/ctx", "crewship-feat:abc", false, true), " ")
	want := "build --output type=image,name=crewship-feat:abc,compression=zstd --file /ctx/Dockerfile /ctx"
	if got != want {
		t.Fatalf("zstd args = %q, want %q", got, want)
	}
	got = strings.Join(dockerBuildArgs("/ctx", "crewship-feat:abc", true, false), " ")
	want = "build --tag crewship-feat:abc --file /ctx/Dockerfile --no-cache /ctx"
	if got != want {
		t.Fatalf("plain args = %q, want %q", got, want)
	}
}

func TestContainerdImageStore(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{
		`[["driver-type","io.containerd.snapshotter.v1"]]` + "\n":                                                                                     true,
		`[["Backing Filesystem","extfs"],["Supports d_type","true"],["Using metacopy","false"],["Native Overlay Diff","true"],["userxattr","false"]]`: false,
		`null`:              false,
		``:                  false,
		`garbage`:           false,
		`[["driver-type"]]`: false,
	} {
		if got := containerdImageStore(in); got != want {
			t.Errorf("containerdImageStore(%q) = %v, want %v", in, got, want)
		}
	}
}

// A daemon on the containerd image store gets the zstd export; the probe runs
// once per builder.
func TestDockerBuilder_ZstdExportOnTheContainerdStore(t *testing.T) {
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	infos := filepath.Join(dir, "infos")
	bin := filepath.Join(dir, "docker")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = info ]; then echo x >> " + infos + "; echo '[[\"driver-type\",\"io.containerd.snapshotter.v1\"]]'; exit 0; fi\n" +
		"echo \"$@\" > " + argv + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	b := &DockerBuildKitBuilder{bin: bin, logger: testLogger()}
	for i := 0; i < 2; i++ {
		if err := b.Build(context.Background(), dir, "crewship-feat:z", nil); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(argv)
	if err != nil || !strings.Contains(string(raw), "--output type=image,name=crewship-feat:z,compression=zstd") {
		t.Fatalf("build argv = %q (%v)", raw, err)
	}
	if n, _ := os.ReadFile(infos); strings.Count(string(n), "x") != 1 {
		t.Fatalf("image store probed %d times, want once", strings.Count(string(n), "x"))
	}
}

type uncachedFeatureBuilder struct {
	fakeBuilder
	uncached []string
}

func (f *uncachedFeatureBuilder) BuildWithoutCache(_ context.Context, _, tag string, _ func(string)) error {
	f.uncached = append(f.uncached, tag)
	return nil
}

func TestExplicitFeatureRebuildWithoutCatalogCLIBypassesLayerCache(t *testing.T) {
	featureDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(featureDir, "install.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	features := []*ResolvedFeature{
		{Ref: "example.com/features/custom-tools:1", Dir: featureDir, Metadata: FeatureMetadata{ID: "custom-tools"}},
	}
	p := NewProvisioner(&mockCommitClient{}, nil, nil, testLogger())
	b := &uncachedFeatureBuilder{fakeBuilder: fakeBuilder{available: true}}
	p.SetImageBuilder(b)
	tag, err := p.buildFeatureImage(context.Background(), nil, offlineBaseImage, features, nil, nil, func(string) {}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.builds) != 0 || len(b.uncached) != 1 || b.uncached[0] != tag {
		t.Fatalf("cached builds %v, uncached builds %v, tag %q", b.builds, b.uncached, tag)
	}
}

// A download that breaks off mid-build is retried; a failure the build
// itself causes is not.
func TestDockerBuilder_RetriesNetworkFailures(t *testing.T) {
	old := buildRetryBackoff
	buildRetryBackoff = time.Millisecond
	t.Cleanup(func() { buildRetryBackoff = old })
	for _, tc := range []struct {
		name, failure string
		failFirst     int
		wantRuns      int
		wantErr       bool
	}{
		{"broken HTTP/2 stream", "curl: (92) HTTP/2 stream 1 was not closed cleanly: INTERNAL_ERROR (err 2)", 1, 2, false},
		{"gives up after the bound", "curl: (56) Recv failure: Connection reset by peer", 9, buildNetworkAttempts, true},
		{"not a network failure", "E: The repository 'https://dl.yarnpkg.com/debian stable InRelease' is not signed.", 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runs := filepath.Join(dir, "runs")
			bin := filepath.Join(dir, "docker")
			script := "#!/bin/sh\n" +
				"if [ \"$1\" = info ]; then echo '[]'; exit 0; fi\n" +
				"echo x >> " + runs + "\n" +
				"n=$(wc -l < " + runs + ")\n" +
				"if [ \"$n\" -le " + strconv.Itoa(tc.failFirst) + " ]; then echo '" + tc.failure + "'; exit 1; fi\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			b := &DockerBuildKitBuilder{bin: bin, logger: testLogger()}
			err := b.Build(context.Background(), dir, "crewship-feat:r", nil)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			raw, _ := os.ReadFile(runs)
			if got := strings.Count(string(raw), "x"); got != tc.wantRuns {
				t.Fatalf("builds = %d, want %d", got, tc.wantRuns)
			}
		})
	}
}
