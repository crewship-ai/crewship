package devcontainer

import (
	"context"
	"fmt"
	"io"
	"iter"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/client"
)

// mockCommitClient implements CommitClient for testing.
type mockCommitClient struct {
	// Existing images (by RepoTag).
	existingImages []string
	// Optional RepoDigests per ref, keyed by the inspected reference.
	inspectDigests map[string][]string

	// Recorded calls.
	createdContainers []mockCreateCall
	startedIDs        []string
	stoppedIDs        []string
	stopTimeouts      []*int
	removedIDs        []string
	committedIDs      []string
	commitRefs        []string
	commitChanges     [][]string

	// Configurable errors.
	createErr  error
	startErr   error
	commitErr  error
	listErr    error
	inspectErr error // overrides ImageInspect's answer for every ref when set

	// Call counters.
	imageListCalls int
	inspectCalls   int
}

type mockCreateCall struct {
	config  *container.Config
	hostCfg *container.HostConfig
	name    string
}

func (m *mockCommitClient) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	m.createdContainers = append(m.createdContainers, mockCreateCall{
		config:  options.Config,
		hostCfg: options.HostConfig,
		name:    options.Name,
	})
	if m.createErr != nil {
		return client.ContainerCreateResult{}, m.createErr
	}
	return client.ContainerCreateResult{ID: "temp-container-id"}, nil
}

func (m *mockCommitClient) ContainerStart(_ context.Context, containerID string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	m.startedIDs = append(m.startedIDs, containerID)
	return client.ContainerStartResult{}, m.startErr
}

func (m *mockCommitClient) ContainerStop(_ context.Context, containerID string, options client.ContainerStopOptions) (client.ContainerStopResult, error) {
	m.stoppedIDs = append(m.stoppedIDs, containerID)
	m.stopTimeouts = append(m.stopTimeouts, options.Timeout)
	return client.ContainerStopResult{}, nil
}

func (m *mockCommitClient) ContainerRemove(_ context.Context, containerID string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	m.removedIDs = append(m.removedIDs, containerID)
	return client.ContainerRemoveResult{}, nil
}

func (m *mockCommitClient) ContainerCommit(_ context.Context, containerID string, options client.ContainerCommitOptions) (client.ContainerCommitResult, error) {
	m.committedIDs = append(m.committedIDs, containerID)
	m.commitRefs = append(m.commitRefs, options.Reference)
	m.commitChanges = append(m.commitChanges, options.Changes)
	if m.commitErr != nil {
		return client.ContainerCommitResult{}, m.commitErr
	}
	return client.ContainerCommitResult{ID: fixtureImageID}, nil
}

func (m *mockCommitClient) ImageList(_ context.Context, _ client.ImageListOptions) (client.ImageListResult, error) {
	m.imageListCalls++
	if m.listErr != nil {
		return client.ImageListResult{}, m.listErr
	}
	var summaries []image.Summary
	for _, tag := range m.existingImages {
		summaries = append(summaries, image.Summary{
			RepoTags: []string{tag},
		})
	}
	return client.ImageListResult{Items: summaries}, nil
}

func (m *mockCommitClient) ImagePull(_ context.Context, _ string, _ client.ImagePullOptions) (client.ImagePullResponse, error) {
	return nopImagePullResponse{io.NopCloser(strings.NewReader(""))}, nil
}

func (m *mockCommitClient) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	m.inspectCalls++
	if ref == fixtureImageID && len(m.committedIDs) > 0 {
		return client.ImageInspectResult{InspectResponse: image.InspectResponse{ID: fixtureImageID}}, nil
	}
	if m.inspectErr != nil {
		return client.ImageInspectResult{}, m.inspectErr
	}
	for _, tag := range m.existingImages {
		if tag == ref {
			return client.ImageInspectResult{InspectResponse: image.InspectResponse{ID: fixtureImageID, RepoDigests: m.inspectDigests[ref]}}, nil
		}
	}
	// The real client maps the daemon's 404 to a containerd NotFound, and
	// that is the shape the stale-list confirmation keys on.
	return client.ImageInspectResult{}, fmt.Errorf("%w: No such image: %s", cerrdefs.ErrNotFound, ref)
}

// nopImagePullResponse satisfies client.ImagePullResponse (io.ReadCloser plus
// the JSONMessages/Wait convenience methods) for tests that don't exercise
// the pull-progress stream.
type nopImagePullResponse struct {
	io.ReadCloser
}

func (nopImagePullResponse) JSONMessages(context.Context) iter.Seq2[jsonstream.Message, error] {
	return func(func(jsonstream.Message, error) bool) {}
}

func (nopImagePullResponse) Wait(context.Context) error { return nil }

func TestIsCached_Hit(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04"}
	hash := configHash("ubuntu:22.04", cfg, "", "")
	tag := cacheImageTag(hash)

	mock := &mockCommitClient{existingImages: []string{tag}}
	p := NewProvisioner(mock, nil, nil, testLogger())

	cached, err := p.IsCached(context.Background(), hash)
	if err != nil {
		t.Fatal(err)
	}
	if !cached {
		t.Error("IsCached() = false, want true")
	}
}

func TestIsCached_Miss(t *testing.T) {
	mock := &mockCommitClient{existingImages: []string{"crewship-cache:other123"}}
	p := NewProvisioner(mock, nil, nil, testLogger())

	cached, err := p.IsCached(context.Background(), "deadbeef1234567890")
	if err != nil {
		t.Fatal(err)
	}
	if cached {
		t.Error("IsCached() = true, want false")
	}
}

func TestConfigHash_Deterministic(t *testing.T) {
	cfg := &Config{
		Image: "ubuntu:22.04",
		Features: map[string]map[string]any{
			"ghcr.io/devcontainers/features/python:1": {"version": "3.11"},
		},
	}

	h1 := configHash("ubuntu:22.04", cfg, "node 20", "")
	h2 := configHash("ubuntu:22.04", cfg, "node 20", "")

	if h1 != h2 {
		t.Errorf("config hash not deterministic: %s != %s", h1, h2)
	}
}

func TestConfigHash_DifferentInputs(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04"}

	h1 := configHash("ubuntu:22.04", cfg, "", "")
	h2 := configHash("ubuntu:24.04", cfg, "", "")
	h3 := configHash("ubuntu:22.04", cfg, "node 20", "")

	if h1 == h2 {
		t.Error("different base images should produce different hashes")
	}
	if h1 == h3 {
		t.Error("different mise configs should produce different hashes")
	}
}

// TestConfigHash_IncorporatesDockerfile is the Fix-2 regression: a change to the
// generated Dockerfile (i.e. a Dockerfile-generation CODE change) must produce a
// different config hash even when base image / cfg / mise are identical —
// otherwise a stale crewship-cache:<hash> image is reused forever after a
// generator change.
func TestConfigHash_IncorporatesDockerfile(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04"}

	base := configHash("ubuntu:22.04", cfg, "", "FROM ubuntu:22.04\n")
	changed := configHash("ubuntu:22.04", cfg, "", "FROM ubuntu:22.04\nENV NEW=line\n")
	same := configHash("ubuntu:22.04", cfg, "", "FROM ubuntu:22.04\n")

	if base == changed {
		t.Error("different generated Dockerfile must produce a different config hash")
	}
	if base != same {
		t.Error("identical generated Dockerfile must produce the same config hash")
	}
}

// TestDockerfileGenFingerprint_SensitiveToGenLogic proves the production
// fingerprint reflects the real GenerateDockerfile output: two configs whose
// root containerEnv differs render different skeletons, so the fingerprint (and
// thus the cache key) diverges. Also guards determinism.
func TestDockerfileGenFingerprint_SensitiveToGenLogic(t *testing.T) {
	a := dockerfileGenFingerprint("ubuntu:22.04", &Config{Image: "ubuntu:22.04"})
	b := dockerfileGenFingerprint("ubuntu:22.04", &Config{
		Image:        "ubuntu:22.04",
		ContainerEnv: map[string]string{"PATH": "/usr/local/py-utils/bin:$PATH"},
	})
	aAgain := dockerfileGenFingerprint("ubuntu:22.04", &Config{Image: "ubuntu:22.04"})

	if a == "" {
		t.Fatal("fingerprint must be non-empty for a valid base image")
	}
	if a != aAgain {
		t.Error("fingerprint must be deterministic for identical input")
	}
	if a == b {
		t.Error("fingerprint must change when generated Dockerfile changes (root containerEnv)")
	}
}

func TestProvision_CacheHit(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04"}
	hash := configHash("ubuntu:22.04", cfg, "", dockerfileGenFingerprint("ubuntu:22.04", cfg))
	tag := cacheImageTag(hash)

	mock := &mockCommitClient{existingImages: []string{tag}}
	p := NewProvisioner(mock, nil, nil, testLogger())

	result, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err != nil {
		t.Fatal(err)
	}

	if result.CachedImage != fixtureImageID {
		t.Errorf("CachedImage = %q, want %q", result.CachedImage, tag)
	}
	if result.ConfigHash != hash {
		t.Errorf("ConfigHash = %q, want %q", result.ConfigHash, hash)
	}

	// Should not create any containers.
	if len(mock.createdContainers) != 0 {
		t.Errorf("expected no container creation on cache hit, got %d", len(mock.createdContainers))
	}
}

// A reused image still answers with the runtime contract: the agent tool env
// and the verified adapter CLIs. An empty result here was stored as NULL and
// the crew lost its env — and its "verified for claude" mark — on every
// cache hit.
func TestProvision_CacheHitReturnsRequirements(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04", ContainerEnv: map[string]string{"TZ": "UTC"}}
	hash := configHash("ubuntu:22.04", cfg, "", dockerfileGenFingerprint("ubuntu:22.04", cfg)+requiredBinariesHashSalt([]string{"claude"}))
	tag := cacheImageTag(hash)
	mock := &mockCommitClient{existingImages: []string{tag}}
	p := NewProvisioner(mock, nil, nil, testLogger())

	result, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "", WithRequiredBinaries([]string{"claude"}))
	if err != nil {
		t.Fatal(err)
	}
	if result.CachedImage != fixtureImageID {
		t.Fatalf("expected the cache hit, got %q", result.CachedImage)
	}
	req := result.Requirements
	if req.ContainerEnv["TZ"] != "UTC" {
		t.Errorf("operator env dropped: %v", req.ContainerEnv)
	}
	if !strings.HasPrefix(req.ContainerEnv["PATH"], "/opt/crewship/bin:/opt/mise/data/shims:/home/agent/.local/bin:") {
		t.Errorf("tool PATH missing: %q", req.ContainerEnv["PATH"])
	}
	if req.ContainerEnv["MISE_DATA_DIR"] != "/opt/mise/data" {
		t.Errorf("mise runtime env missing: %v", req.ContainerEnv)
	}
	if len(req.AdapterBinaries) != 1 || req.AdapterBinaries[0] != "claude" {
		t.Errorf("verified binaries missing: %v", req.AdapterBinaries)
	}
}

func TestProvision_EmptyConfig(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04"}

	commitMock := &mockCommitClient{}
	p := NewProvisioner(commitMock, nil, nil, testLogger())

	result, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err != nil {
		t.Fatal(err)
	}

	if result.CachedImage != "" {
		t.Errorf("expected empty CachedImage for no-op config, got %q", result.CachedImage)
	}
	if result.ConfigHash == "" {
		t.Error("expected non-empty ConfigHash")
	}

	// Should NOT create any containers when config has no customizations.
	if len(commitMock.createdContainers) != 0 {
		t.Errorf("expected no container creation for empty config, got %d", len(commitMock.createdContainers))
	}
}

func TestProvision_NoFeatures(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04", ContainerEnv: map[string]string{"FOO": "bar"}}

	// Mock docker client that also satisfies DockerClient for the installer.
	dockerMock := &mockDockerClient{exitCode: 0}
	commitMock := &mockCommitClient{}
	inst := NewInstaller(dockerMock, testLogger())

	p := NewProvisioner(commitMock, inst, nil, testLogger())

	result, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err != nil {
		t.Fatal(err)
	}

	if result.CachedImage == "" {
		t.Error("CachedImage is empty")
	}

	// Should create, start, commit, then cleanup.
	if len(commitMock.createdContainers) != 1 {
		t.Fatalf("expected 1 container creation, got %d", len(commitMock.createdContainers))
	}
	if len(commitMock.startedIDs) != 1 {
		t.Errorf("expected 1 container start, got %d", len(commitMock.startedIDs))
	}
	if len(commitMock.committedIDs) != 1 {
		t.Errorf("expected 1 container commit, got %d", len(commitMock.committedIDs))
	}

	// Verify container config.
	createCall := commitMock.createdContainers[0]
	if createCall.config.Image != "ubuntu:22.04" {
		t.Errorf("container image = %q, want ubuntu:22.04", createCall.config.Image)
	}
	if createCall.config.User != "0:0" {
		t.Errorf("container user = %q, want 0:0", createCall.config.User)
	}

	// Cleanup should have been called.
	if len(commitMock.stoppedIDs) == 0 {
		t.Error("expected container stop on cleanup")
	}
	// Without an explicit zero timeout the runtime waits its default 10 s
	// for `sleep infinity`, which never reacts to SIGTERM.
	for i, timeout := range commitMock.stopTimeouts {
		if timeout == nil || *timeout != 0 {
			t.Errorf("stop %d of the scratch container has a grace period (%v); it must be an immediate kill", i, timeout)
		}
	}
	if len(commitMock.removedIDs) == 0 {
		t.Error("expected container remove on cleanup")
	}
}

func TestProvision_CreateContainerError(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04", ContainerEnv: map[string]string{"FOO": "bar"}}

	commitMock := &mockCommitClient{
		createErr: fmt.Errorf("no such image"),
	}
	p := NewProvisioner(commitMock, nil, nil, testLogger())

	_, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "creating temp container") {
		t.Errorf("error = %q, want it to contain 'creating temp container'", err)
	}
}

func TestProvision_StartContainerError(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04", ContainerEnv: map[string]string{"FOO": "bar"}}

	commitMock := &mockCommitClient{
		startErr: fmt.Errorf("OCI runtime error"),
	}
	p := NewProvisioner(commitMock, nil, nil, testLogger())

	_, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "starting temp container") {
		t.Errorf("error = %q, want it to contain 'starting temp container'", err)
	}

	// Should still cleanup.
	if len(commitMock.removedIDs) == 0 {
		t.Error("expected container cleanup after start failure")
	}
}

func TestProvision_CommitError(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04", ContainerEnv: map[string]string{"FOO": "bar"}}

	dockerMock := &mockDockerClient{exitCode: 0}
	commitMock := &mockCommitClient{
		commitErr: fmt.Errorf("no space left on device"),
	}
	inst := NewInstaller(dockerMock, testLogger())

	p := NewProvisioner(commitMock, inst, nil, testLogger())

	_, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "committing container") {
		t.Errorf("error = %q, want it to contain 'committing container'", err)
	}

	// Should still cleanup.
	if len(commitMock.removedIDs) == 0 {
		t.Error("expected container cleanup after commit failure")
	}
}

func TestProvision_ImageListError(t *testing.T) {
	cfg := &Config{Image: "ubuntu:22.04"}

	commitMock := &mockCommitClient{
		listErr: fmt.Errorf("daemon not responding"),
	}
	p := NewProvisioner(commitMock, nil, nil, testLogger())

	_, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "listing images") {
		t.Errorf("error = %q, want it to contain 'listing images'", err)
	}
}

func TestCacheImageTag(t *testing.T) {
	tag := cacheImageTag("a1b2c3d4e5f6g7h8i9j0")
	if tag != "crewship-cache:a1b2c3d4e5f6" {
		t.Errorf("cacheImageTag() = %q, want crewship-cache:a1b2c3d4e5f6", tag)
	}
}

func TestCacheImageTag_ShortHash(t *testing.T) {
	tag := cacheImageTag("abc")
	if tag != "crewship-cache:abc" {
		t.Errorf("cacheImageTag() = %q, want crewship-cache:abc", tag)
	}
}

func TestProvision_PostCreateCommand(t *testing.T) {
	cfg := &Config{
		Image:             "ubuntu:22.04",
		PostCreateCommand: "echo setup complete",
	}

	dockerMock := &mockDockerClient{exitCode: 0}
	commitMock := &mockCommitClient{}
	inst := NewInstaller(dockerMock, testLogger())
	p := NewProvisioner(commitMock, inst, nil, testLogger())

	result, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.CachedImage == "" {
		t.Error("CachedImage is empty")
	}

	// The installer's execInContainer should have been called for
	// postCreateCommand and cleanupCaches.
	if len(dockerMock.execCreated) < 1 {
		t.Errorf("expected at least 1 exec call for postCreateCommand, got %d", len(dockerMock.execCreated))
	}
}

func TestProvision_ContainerEnv(t *testing.T) {
	cfg := &Config{
		Image: "ubuntu:22.04",
		ContainerEnv: map[string]string{
			"GO_ENV": "production",
			"PORT":   "8080",
		},
	}

	dockerMock := &mockDockerClient{exitCode: 0}
	commitMock := &mockCommitClient{}
	inst := NewInstaller(dockerMock, testLogger())
	p := NewProvisioner(commitMock, inst, nil, testLogger())

	_, err := p.Provision(context.Background(), "ubuntu:22.04", cfg, "")
	if err != nil {
		t.Fatal(err)
	}

	// Should have exec calls for containerEnv write and cleanup.
	if len(dockerMock.execCreated) < 2 {
		t.Errorf("expected at least 2 exec calls (containerEnv + cleanup), got %d", len(dockerMock.execCreated))
	}
}

// TestImageListCache_Memoizes verifies that two consecutive imageExists calls
// on the same Provisioner hit Docker only once (cache is shared + fresh).
func TestImageListCache_Memoizes(t *testing.T) {
	mock := &mockCommitClient{existingImages: []string{"crewship-cache:abc"}}
	p := NewProvisioner(mock, nil, nil, testLogger())

	if _, err := p.IsCached(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.IsCached(context.Background(), "def"); err != nil {
		t.Fatal(err)
	}
	if mock.imageListCalls != 1 {
		t.Errorf("expected 1 ImageList call (cache hit), got %d", mock.imageListCalls)
	}
}

// TestImageListCache_InvalidatedBySweeper verifies that invalidateImageListCache
// forces the next listImages call to hit Docker.
func TestImageListCache_InvalidatedBySweeper(t *testing.T) {
	mock := &mockCommitClient{existingImages: []string{"crewship-cache:abc"}}
	p := NewProvisioner(mock, nil, nil, testLogger())

	if _, err := p.IsCached(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	p.invalidateImageListCache()
	if _, err := p.IsCached(context.Background(), "abc"); err != nil {
		t.Fatal(err)
	}
	if mock.imageListCalls != 2 {
		t.Errorf("expected 2 ImageList calls (post-invalidate), got %d", mock.imageListCalls)
	}
}

// TestCreateTempContainer_HasLabel verifies the temp container carries the
// label the orphan-temp GC sweeper filters on.
func TestCreateTempContainer_HasLabel(t *testing.T) {
	mock := &mockCommitClient{
		existingImages: []string{"ubuntu:22.04"},
		inspectDigests: map[string][]string{"ubuntu:22.04": {"ubuntu@sha256:deadbeef"}},
	}
	p := NewProvisioner(mock, nil, nil, testLogger())

	if _, err := p.createTempContainer(context.Background(), "ubuntu:22.04"); err != nil {
		t.Fatalf("createTempContainer: %v", err)
	}
	if len(mock.createdContainers) != 1 {
		t.Fatalf("expected 1 ContainerCreate call, got %d", len(mock.createdContainers))
	}
	labels := mock.createdContainers[0].config.Labels
	if got := labels[TempContainerLabelKey]; got != TempContainerLabelValue {
		t.Errorf("temp container missing GC label: got %q, want %q", got, TempContainerLabelValue)
	}
}
