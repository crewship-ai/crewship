package devcontainer

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const (
	dependencyParent = "ghcr.io/example/features/parent:1"
	dependencyChild  = "ghcr.io/example/features/dependency:1"
	dependencyDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

func seedVerifiedDependency(t *testing.T, d *FeatureDownloader, ref, digest, metadata string) {
	t.Helper()
	covSeedFeature(t, d.cacheDir, ref, metadata)
	if err := writeFeatureDigest(d.cachePathFor(ref), digest); err != nil {
		t.Fatal(err)
	}
}

func TestFeatureHardDependencyResolutionAndCache(t *testing.T) {
	d := NewFeatureDownloader(t.TempDir(), testLogger())
	seedVerifiedDependency(t, d, dependencyParent, dependencyDigest,
		`{"id":"parent","dependsOn":{"ghcr.io/example/features/dependency:1":{"version":"1.11.4"}}}`)
	// The conflicting soft hint must not move this dependency behind its parent.
	seedVerifiedDependency(t, d, dependencyChild, dependencyDigest,
		`{"id":"dependency","installsAfter":["ghcr.io/example/features/parent"]}`)
	cfg := &Config{Image: "ubuntu:22.04", Features: map[string]map[string]any{dependencyParent: {}}}
	fingerprint := dockerfileGenFingerprint(cfg.Image, cfg)
	legacy := configHash(cfg.Image, cfg, "", fingerprint)
	mock := &mockCommitClient{existingImages: []string{cacheImageTag(legacy)}}
	p := NewProvisioner(mock, nil, d, testLogger())
	features, opts, err := p.resolveFeatures(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(features) != 2 || features[0].Ref != dependencyChild || features[1].Ref != dependencyParent ||
		opts[dependencyChild]["version"] != "1.11.4" || len(cfg.Features) != 1 {
		t.Fatalf("unexpected dependency order or options: %v / %v", featureIDs(features), opts)
	}
	salt, err := featureDependencyHashSalt(features, opts)
	if err != nil || salt == "" {
		t.Fatalf("dependency graph was omitted from the image key: %v", err)
	}
	newKey := configHash(cfg.Image, cfg, "", fingerprint+salt)
	if newKey == legacy {
		t.Fatal("old parent-only image and dependency graph have the same cache key")
	}
	refusal := errors.New("only the old image exists")
	p.SetBuildPreflight(func(_ context.Context) error { return refusal })
	if _, err := p.Provision(t.Context(), cfg.Image, cfg, ""); !errors.Is(err, refusal) {
		t.Fatalf("pre-dependency cache image was incorrectly reused: %v", err)
	}
	mock.existingImages = []string{cacheImageTag(newKey)}
	p.invalidateImageListCache()
	result, err := p.Provision(t.Context(), cfg.Image, cfg, "")
	if err != nil || result.ConfigHash != newKey || len(result.Features) != 2 ||
		result.Features[0].Ref != dependencyChild || result.Features[0].Digest != dependencyDigest {
		t.Fatalf("dependency cache hit lost graph or proof: %#v %v", result, err)
	}
	prior := salt
	opts[dependencyChild] = map[string]any{"version": "1.11.5"}
	salt, err = featureDependencyHashSalt(features, opts)
	if err != nil || salt == prior {
		t.Fatalf("changed dependency options retained a cache key: %v", err)
	}
	prior = salt
	features[0].Digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	salt, err = featureDependencyHashSalt(features, opts)
	if err != nil || salt == prior {
		t.Fatalf("changed dependency digest retained a cache key: %v", err)
	}
}

func TestFeatureHardDependencyRejectsUnprovenOrConflictingChoices(t *testing.T) {
	for _, tc := range []struct {
		name, parentMetadata, childRef, childMetadata, childDigest, want string
		explicit                                                         map[string]any
	}{
		{name: "hard cycle", parentMetadata: `{"id":"parent","dependsOn":{"ghcr.io/example/features/dependency:1":{}}}`,
			childRef: dependencyChild, childMetadata: `{"id":"dependency","dependsOn":{"ghcr.io/example/features/parent:1":{}}}`,
			childDigest: dependencyDigest, want: "dependency cycle"},
		{name: "another collection", parentMetadata: `{"id":"parent","dependsOn":{"ghcr.io/other/features/dependency:1":{}}}`,
			want: "outside its OCI collection"},
		{name: "legacy cache missing proof", parentMetadata: `{"id":"parent","dependsOn":{"ghcr.io/example/features/dependency:1":{}}}`,
			childRef: dependencyChild, childMetadata: `{"id":"dependency"}`, want: "no verified OCI manifest digest"},
		{name: "wrong pinned digest", parentMetadata: `{"id":"parent","dependsOn":{"ghcr.io/example/features/dependency@sha256:2222222222222222222222222222222222222222222222222222222222222222":{}}}`,
			childRef:      "ghcr.io/example/features/dependency@sha256:2222222222222222222222222222222222222222222222222222222222222222",
			childMetadata: `{"id":"dependency"}`, childDigest: dependencyDigest, want: "does not match its pin"},
		{name: "conflicting options", parentMetadata: `{"id":"parent","dependsOn":{"ghcr.io/example/features/dependency:1":{"version":"1"}}}`,
			childRef: dependencyChild, childMetadata: `{"id":"dependency"}`, childDigest: dependencyDigest,
			explicit: map[string]any{"version": "2"}, want: "conflicting options"},
		{name: "conflicting references", parentMetadata: `{"id":"parent","dependsOn":{"ghcr.io/example/features/dependency:1":{}}}`,
			childRef: "ghcr.io/example/features/dependency:2", childMetadata: `{"id":"dependency"}`, childDigest: dependencyDigest,
			explicit: map[string]any{}, want: "but the graph selects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewFeatureDownloader(t.TempDir(), testLogger())
			seedVerifiedDependency(t, d, dependencyParent, dependencyDigest, tc.parentMetadata)
			cfg := &Config{Features: map[string]map[string]any{dependencyParent: {}}}
			if tc.childRef != "" {
				seedVerifiedDependency(t, d, tc.childRef, tc.childDigest, tc.childMetadata)
			}
			if tc.explicit != nil {
				cfg.Features[tc.childRef] = tc.explicit
			}
			p := NewProvisioner(nil, nil, d, testLogger())
			if _, _, err := p.resolveFeatures(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("dependency error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestFeatureHardDependencyAllowsExplicitDifferentCollection(t *testing.T) {
	d := NewFeatureDownloader(t.TempDir(), testLogger())
	const explicit = "registry.example/another/features/dependency:1"
	seedVerifiedDependency(t, d, dependencyParent, dependencyDigest,
		`{"id":"parent","dependsOn":{"registry.example/another/features/dependency:1":{}}}`)
	seedVerifiedDependency(t, d, explicit, dependencyDigest, `{"id":"dependency"}`)
	cfg := &Config{Features: map[string]map[string]any{dependencyParent: {}, explicit: {}}}
	p := NewProvisioner(nil, nil, d, testLogger())
	features, _, err := p.resolveFeatures(t.Context(), cfg)
	if err != nil || len(features) != 2 || features[0].Ref != explicit {
		t.Fatalf("explicit OCI dependency was not respected: %v %v", features, err)
	}
}

func TestFeatureHardDependencyIsInstalledBeforeRoot(t *testing.T) {
	d := NewFeatureDownloader(t.TempDir(), testLogger())
	seedVerifiedDependency(t, d, dependencyParent, dependencyDigest,
		`{"id":"parent","dependsOn":{"ghcr.io/example/features/dependency:1":{"version":"1.11.4"}}}`)
	seedVerifiedDependency(t, d, dependencyChild, dependencyDigest, `{"id":"dependency"}`)
	mock := &mockCommitClient{}
	exec := newCovExecClient(nil)
	p := NewProvisioner(mock, NewInstaller(exec, testLogger()), d, testLogger())
	p.SetImageBuilder(nil)
	cfg := &Config{Image: "ubuntu:22.04", Features: map[string]map[string]any{dependencyParent: {}}}
	var installs []string
	var plan []string
	_, err := p.Provision(t.Context(), cfg.Image, cfg, "",
		WithProvisionSink(func(ev ProvisionEvent) {
			if ev.Step == ProvStepFeatureInstall && ev.Status == ProvStatusCompleted {
				installs = append(installs, ev.Feature)
			}
		}),
		WithPlan(func(steps []string) { plan = steps }),
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(installs, ",") != "dependency,parent" || len(mock.committedIDs) != 1 {
		t.Fatalf("dependency installation/publication order: %v, commits: %d", installs, len(mock.committedIDs))
	}
	if len(plan) != 4 || plan[1] != featureStepLabel("dependency") || plan[2] != featureStepLabel("parent") {
		t.Fatalf("plan omitted the dependency or had the wrong order: %v", plan)
	}
	for _, request := range exec.execs {
		if strings.Contains(strings.Join(request.Cmd, " "), "/dependency/install.sh") {
			for _, value := range request.Env {
				if value == "VERSION=1.11.4" && request.User == "0:0" {
					return
				}
			}
			t.Fatalf("dependency exec did not receive its configured version and expected user: %+v", request)
		}
	}
	t.Fatal("no execution of the dependency installer was observed")
}

func TestFeatureHardDependencyChecksCollectionIndependentOfRootOrder(t *testing.T) {
	d := NewFeatureDownloader(t.TempDir(), testLogger())
	const otherRoot = "ghcr.io/other/features/parent:1"
	const otherChild = "ghcr.io/other/features/dependency:1"
	const metadata = `{"id":"parent","dependsOn":{"ghcr.io/other/features/dependency:1":{}}}`
	seedVerifiedDependency(t, d, dependencyParent, dependencyDigest, metadata)
	seedVerifiedDependency(t, d, otherRoot, dependencyDigest, strings.Replace(metadata, "parent", "other", 1))
	seedVerifiedDependency(t, d, otherChild, dependencyDigest, `{"id":"dependency"}`)
	p := NewProvisioner(nil, nil, d, testLogger())
	for _, order := range [][]string{{dependencyParent, otherRoot}, {otherRoot, dependencyParent}} {
		var roots []*ResolvedFeature
		options := map[string]map[string]any{}
		for _, ref := range order {
			feature, err := d.Download(t.Context(), ref, nil)
			if err != nil {
				t.Fatal(err)
			}
			roots = append(roots, feature)
		}
		if _, err := p.resolveFeatureDependencies(t.Context(), roots, options); err == nil || !strings.Contains(err.Error(), "outside its OCI collection") {
			t.Fatalf("order %v: cross-collection implicit dependency error = %v", order, err)
		}
	}
}

func TestFeatureHardDependencyRequiresProofForUnrelatedRootInSameBuild(t *testing.T) {
	d := NewFeatureDownloader(t.TempDir(), testLogger())
	const unrelated = "ghcr.io/other/features/unrelated:1"
	seedVerifiedDependency(t, d, dependencyParent, dependencyDigest,
		`{"id":"parent","dependsOn":{"ghcr.io/example/features/dependency:1":{}}}`)
	seedVerifiedDependency(t, d, dependencyChild, dependencyDigest, `{"id":"dependency"}`)
	covSeedFeature(t, d.cacheDir, unrelated, `{"id":"unrelated"}`)
	p := NewProvisioner(nil, nil, d, testLogger())
	cfg := &Config{Features: map[string]map[string]any{dependencyParent: {}, unrelated: {}}}
	if _, _, err := p.resolveFeatures(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "no verified OCI manifest digest") {
		t.Fatalf("unrelated root without manifest proof: %v", err)
	}
}
