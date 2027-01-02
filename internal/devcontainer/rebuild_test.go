package devcontainer

import (
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestProvision_ExplicitRebuildBypassesExistingImage(t *testing.T) {
	cfg := &Config{Image: offlineBaseImage, ContainerEnv: map[string]string{"FOO": "bar"}}
	hash := configHash(offlineBaseImage, cfg, "", dockerfileGenFingerprint(offlineBaseImage, cfg))
	tag := cacheImageTag(hash)
	mock := &mockCommitClient{existingImages: []string{offlineBaseImage, tag}}
	p := NewProvisioner(mock, NewInstaller(&mockDockerClient{exitCode: 0}, testLogger()), nil, testLogger())
	res, err := p.Provision(context.Background(), offlineBaseImage, cfg, "", WithForceRebuild(true))
	if err != nil {
		t.Fatal(err)
	}
	if len(mock.committedIDs) != 1 || res.CachedImage != fixtureImageID || mock.commitRefs[0] != tag {
		t.Fatalf("rebuild must commit a new image: commits=%v result=%+v", mock.committedIDs, res)
	}
}

func TestBuildersExplicitRebuildDisablesLayerCache(t *testing.T) {
	for _, kind := range []string{"docker", "apple"} {
		t.Run(kind, func(t *testing.T) {
			bin, record := recordingAppleCLI(t, 0)
			var b ImageBuilder
			if kind == "docker" {
				b = &DockerBuildKitBuilder{bin: bin, logger: slog.Default()}
			} else {
				b = &AppleContainerBuilder{bin: bin, logger: slog.Default()}
			}
			for _, force := range []bool{false, true} {
				if err := buildProvisionImage(context.Background(), b, t.TempDir(), "crewship-cache:rebuild-test", nil, force); err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(appleArgv(t, record), "--no-cache"); got != force {
					t.Fatalf("force=%v, no-cache=%v", force, got)
				}
			}
		})
	}
}

func TestExplicitRebuildRejectsUnsupportedBuilder(t *testing.T) {
	b := &recordingBuilder{available: true}
	err := buildProvisionImage(context.Background(), b, t.TempDir(), "crewship-cache:test", nil, true)
	if err == nil || b.calls != 0 {
		t.Fatalf("unsupported fresh build must fail before invoking cached builder: err=%v calls=%d", err, b.calls)
	}
}

// An explicit rebuild refreshes the agent CLI, not everything: the build runs
// with the layer cache, and only the layer of the feature that installs the
// agent CLI (and those after it) sees a new ARG value. common-utils before it
// stays cached. The image keeps its tag.
func TestProvision_ExplicitRebuildRefreshesOnlyTheAgentCLILayer(t *testing.T) {
	cacheDir := t.TempDir()
	utils := "ghcr.io/devcontainers/features/common-utils:2"
	cli := "ghcr.io/devcontainers-extra/features/claude-code:2"
	covSeedFeature(t, cacheDir, utils, `{"id":"common-utils","version":"2"}`)
	covSeedFeature(t, cacheDir, cli, `{"id":"claude-code","version":"2"}`)
	mock := &mockCommitClient{}
	p := newCovProvisioner(mock, newCovExecClient(nil), cacheDir)
	b := &freshRecordingBuilder{probingBuilder: probingBuilder{recordingBuilder: recordingBuilder{available: true}}}
	p.SetImageBuilder(b)
	cfg := &Config{Image: offlineBaseImage, Features: map[string]map[string]any{utils: nil, cli: nil}}
	if _, err := p.Provision(context.Background(), offlineBaseImage, cfg, ""); err != nil {
		t.Fatal(err)
	}
	firstTag, first := b.tag, b.dockerfile
	if strings.Contains(first, agentCLIRebuildArg) {
		t.Fatalf("an ordinary build must not carry the rebuild ARG:\n%s", first)
	}
	mock.existingImages = []string{offlineBaseImage, b.tag}
	p.invalidateImageListCache()
	if _, err := p.Provision(context.Background(), offlineBaseImage, cfg, "", WithForceRebuild(true)); err != nil {
		t.Fatal(err)
	}
	if b.calls != 2 || b.noCache {
		t.Fatalf("explicit rebuild must build once more with the layer cache: calls=%d noCache=%v", b.calls, b.noCache)
	}
	if b.tag != firstTag {
		t.Fatalf("explicit rebuild changed the feature image tag: %q -> %q", firstTag, b.tag)
	}
	arg := strings.Index(b.dockerfile, "ARG "+agentCLIRebuildArg+"=")
	utilsLayer := strings.Index(b.dockerfile, "# feature: common-utils")
	cliLayer := strings.Index(b.dockerfile, "# feature: claude-code")
	if arg < 0 || utilsLayer < 0 || cliLayer < 0 || !(utilsLayer < arg && arg < cliLayer) {
		t.Fatalf("the rebuild ARG must sit between common-utils and the agent CLI feature:\n%s", b.dockerfile)
	}
	// Two rebuilds must not share a value, or the second would be cached.
	previous := b.dockerfile
	p.invalidateImageListCache()
	if _, err := p.Provision(context.Background(), offlineBaseImage, cfg, "", WithForceRebuild(true)); err != nil {
		t.Fatal(err)
	}
	if b.dockerfile == previous {
		t.Fatal("two explicit rebuilds produced the same Dockerfile; the second would reuse the first's layer")
	}
}
