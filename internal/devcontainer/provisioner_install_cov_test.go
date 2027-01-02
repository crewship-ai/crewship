package devcontainer

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/crewship-ai/crewship/internal/setupfail"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
)

// --- scripted exec docker client ---------------------------------------------

// covExecResult scripts the outcome of one ContainerExec* round trip.
type covExecResult struct {
	output     string
	exitCode   int
	createErr  error
	attachErr  error
	inspectErr error
}

// covExecClient implements DockerClient with per-call scripted results.
// respond (if set) decides the result for the n-th exec (0-based) given the
// exec options; the default is success with empty output.
type covExecClient struct {
	mu      sync.Mutex
	execs   []client.ExecCreateOptions
	copies  []string
	copyErr error
	respond func(call int, cfg client.ExecCreateOptions) covExecResult
	results map[string]covExecResult
}

func newCovExecClient(respond func(call int, cfg client.ExecCreateOptions) covExecResult) *covExecClient {
	return &covExecClient{respond: respond, results: map[string]covExecResult{}}
}

func (c *covExecClient) ExecCreate(_ context.Context, _ string, cfg client.ExecCreateOptions) (client.ExecCreateResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.execs)
	c.execs = append(c.execs, cfg)
	res := covExecResult{}
	if c.respond != nil {
		res = c.respond(n, cfg)
	}
	if res.createErr != nil {
		return client.ExecCreateResult{}, res.createErr
	}
	id := fmt.Sprintf("cov-exec-%d", n)
	c.results[id] = res
	return client.ExecCreateResult{ID: id}, nil
}

func (c *covExecClient) ExecAttach(_ context.Context, execID string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	c.mu.Lock()
	res := c.results[execID]
	c.mu.Unlock()
	if res.attachErr != nil {
		return client.ExecAttachResult{}, res.attachErr
	}
	return client.ExecAttachResult{
		HijackedResponse: client.NewHijackedResponse(newMockConn(res.output), "application/vnd.docker.raw-stream"),
	}, nil
}

func (c *covExecClient) ExecInspect(_ context.Context, execID string, _ client.ExecInspectOptions) (client.ExecInspectResult, error) {
	c.mu.Lock()
	res := c.results[execID]
	c.mu.Unlock()
	if res.inspectErr != nil {
		return client.ExecInspectResult{}, res.inspectErr
	}
	return client.ExecInspectResult{ExitCode: res.exitCode}, nil
}

func (c *covExecClient) CopyToContainer(_ context.Context, _ string, options client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	if c.copyErr != nil {
		return client.CopyToContainerResult{}, c.copyErr
	}
	_, _ = io.Copy(io.Discard, options.Content)
	c.mu.Lock()
	c.copies = append(c.copies, options.DestinationPath)
	c.mu.Unlock()
	return client.CopyToContainerResult{}, nil
}

// execCmd flattens the n-th recorded exec command for assertions.
func (c *covExecClient) execCmd(n int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n >= len(c.execs) {
		return ""
	}
	return strings.Join(c.execs[n].Cmd, " ")
}

// --- commit client with controllable pulls -----------------------------------

// covCommitClient extends the package's mockCommitClient with pull
// counting/failure, which ensureImage tests need.
type covCommitClient struct {
	*mockCommitClient
	pullErr   error
	pullBody  string
	pullCalls int
}

func (c *covCommitClient) ImagePull(_ context.Context, _ string, _ client.ImagePullOptions) (client.ImagePullResponse, error) {
	c.pullCalls++
	if c.pullErr != nil {
		return nil, c.pullErr
	}
	return nopImagePullResponse{io.NopCloser(strings.NewReader(cmp.Or(c.pullBody, `{"status":"pulled"}`)))}, nil
}

// --- harness -----------------------------------------------------------------

// newCovProvisioner wires a Provisioner with a real Installer/-Downloader over
// scripted fakes. cacheDir feeds the FeatureDownloader (pre-seed with
// covSeedFeature to avoid network).
func newCovProvisioner(commit CommitClient, exec *covExecClient, cacheDir string) *Provisioner {
	return NewProvisioner(commit, NewInstaller(exec, testLogger()),
		NewFeatureDownloader(cacheDir, testLogger()), testLogger())
}

// covSeedFeature places an extracted feature into the downloader cache so
// Download() resolves it without any network access.
func covSeedFeature(t *testing.T, cacheDir, ref, metaJSON string) {
	t.Helper()
	dir := filepath.Join(cacheDir, cacheKey(ref))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("#!/bin/sh\necho ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "devcontainer-feature.json"), []byte(metaJSON), 0o644); err != nil {
		t.Fatal(err)
	}
}

// --- aggregateFeatureRequirements ---------------------------------------------

func TestAggregateFeatureRequirements_NilEntriesInitAndPostStart(t *testing.T) {
	t.Parallel()

	p := NewProvisioner(&mockCommitClient{}, nil, nil, testLogger())
	features := []*ResolvedFeature{
		nil, // must be skipped, not panic
		{Metadata: FeatureMetadata{
			ID:               "f1",
			ContainerEnv:     map[string]string{"A": "from-f1", "B": "from-f1"},
			Init:             true,
			PostStartCommand: "f1-start",
		}},
		{Metadata: FeatureMetadata{
			ID:           "f2",
			ContainerEnv: map[string]string{"A": "from-f2"}, // first feature wins
		}},
	}
	req := p.aggregateFeatureRequirements(features, map[string]string{"B": "root"})

	if req.ContainerEnv["A"] != "from-f1" {
		t.Errorf("A = %q, want first feature to win", req.ContainerEnv["A"])
	}
	if req.ContainerEnv["B"] != "root" {
		t.Errorf("B = %q, want root-level override", req.ContainerEnv["B"])
	}
	if !req.Init {
		t.Error("Init flag not propagated")
	}
	if req.Privileged {
		t.Error("Privileged must stay false when no feature requests it")
	}
	if len(req.PostStartCommands) != 1 || req.PostStartCommands[0] != "f1-start" {
		t.Errorf("PostStartCommands = %#v", req.PostStartCommands)
	}
}

// --- ensureImage ---------------------------------------------------------------

// covUnresolvableRef cannot be parsed by go-containerregistry, so the digest
// resolver returns "" instantly without any network traffic.
const covUnresolvableRef = "not a parseable image ref"

func TestEnsureImage_LocalPresentRemoteUnknown_SkipsPull(t *testing.T) {
	t.Parallel()

	mock := &covCommitClient{mockCommitClient: &mockCommitClient{
		existingImages: []string{covUnresolvableRef},
	}}
	p := NewProvisioner(mock, nil, nil, testLogger())
	if err := p.ensureImage(context.Background(), covUnresolvableRef); err != nil {
		t.Fatalf("ensureImage: %v", err)
	}
	if mock.pullCalls != 0 {
		t.Errorf("expected no pull when local copy exists and remote digest unknown, got %d", mock.pullCalls)
	}
}

func TestEnsureImage_NotLocal_Pulls(t *testing.T) {
	t.Parallel()

	mock := &covCommitClient{mockCommitClient: &mockCommitClient{}}
	p := NewProvisioner(mock, nil, nil, testLogger())
	if err := p.ensureImage(context.Background(), covUnresolvableRef); err != nil {
		t.Fatalf("ensureImage: %v", err)
	}
	if mock.pullCalls != 1 {
		t.Errorf("expected exactly one pull, got %d", mock.pullCalls)
	}
}

func TestEnsureImage_PullFailsLocalPresent_ProceedsStale(t *testing.T) {
	t.Parallel()

	// Local copy exists but with a digest, and the remote digest is known and
	// different → stale → re-pull attempted → pull fails → proceed with local.
	host := covStartRegistry(t)
	ref, _ := covPushFeature(t, host, "base/img:1", map[string]string{
		"install.sh":                "x",
		"devcontainer-feature.json": `{"id":"x"}`,
	})

	mock := &covCommitClient{
		mockCommitClient: &mockCommitClient{
			existingImages: []string{ref},
			inspectDigests: map[string][]string{ref: {"base/img@sha256:" + strings.Repeat("0", 64)}},
		},
		pullErr: errors.New("registry quota exceeded"),
	}
	p := NewProvisioner(mock, nil, nil, testLogger())
	if err := p.ensureImage(context.Background(), ref); err != nil {
		t.Fatalf("ensureImage must proceed with stale local copy, got %v", err)
	}
	if mock.pullCalls != 1 {
		t.Errorf("expected a pull attempt, got %d", mock.pullCalls)
	}
}

// The engine accepts the pull and tells of its failure in the answer.
func TestEnsureImage_FailureWithinThePullAnswer(t *testing.T) {
	t.Parallel()
	const answer = `{"errorDetail":{"message":"toomanyrequests: pull rate limit"},"error":"toomanyrequests: pull rate limit"}`
	p := NewProvisioner(&covCommitClient{mockCommitClient: &mockCommitClient{}, pullBody: answer}, nil, nil, testLogger())
	err := p.ensureImage(t.Context(), covUnresolvableRef)
	if err == nil || setupfail.From(err).Kind != setupfail.Limited {
		t.Fatalf("no image here: %v", err)
	}

	host := covStartRegistry(t)
	ref, _ := covPushFeature(t, host, "base/img:1", map[string]string{"install.sh": "x", "devcontainer-feature.json": `{"id":"x"}`})
	var log bytes.Buffer
	p = NewProvisioner(&covCommitClient{mockCommitClient: &mockCommitClient{
		existingImages: []string{ref},
		inspectDigests: map[string][]string{ref: {"base/img@sha256:" + strings.Repeat("0", 64)}},
	}, pullBody: answer}, nil, nil, slog.New(slog.NewTextHandler(&log, nil)))
	if err := p.ensureImage(t.Context(), ref); err != nil || !strings.Contains(log.String(), "possibly stale") {
		t.Fatalf("an older image here: err %v, log %s", err, log.String())
	}
}

func TestEnsureImage_PullFailsNotLocal_Errors(t *testing.T) {
	t.Parallel()

	mock := &covCommitClient{
		mockCommitClient: &mockCommitClient{},
		pullErr:          errors.New("no such image upstream"),
	}
	p := NewProvisioner(mock, nil, nil, testLogger())
	err := p.ensureImage(context.Background(), covUnresolvableRef)
	if err == nil || !strings.Contains(err.Error(), "pull image") {
		t.Errorf("expected pull error, got %v", err)
	}
}

func TestEnsureImage_RemoteDigestMatchesLocal_NoPull(t *testing.T) {
	t.Parallel()

	host := covStartRegistry(t)
	ref, digest := covPushFeature(t, host, "base/match:1", map[string]string{
		"install.sh":                "x",
		"devcontainer-feature.json": `{"id":"x"}`,
	})

	mock := &covCommitClient{mockCommitClient: &mockCommitClient{
		existingImages: []string{ref},
		inspectDigests: map[string][]string{ref: {"base/match@" + digest}},
	}}
	p := NewProvisioner(mock, nil, nil, testLogger())
	if err := p.ensureImage(context.Background(), ref); err != nil {
		t.Fatalf("ensureImage: %v", err)
	}
	if mock.pullCalls != 0 {
		t.Errorf("local digest matches remote — no pull expected, got %d", mock.pullCalls)
	}
}

func TestCreateTempContainer_EnsureImageFailure(t *testing.T) {
	t.Parallel()

	mock := &covCommitClient{
		mockCommitClient: &mockCommitClient{},
		pullErr:          errors.New("dead registry"),
	}
	p := NewProvisioner(mock, nil, nil, testLogger())
	_, err := p.createTempContainer(context.Background(), covUnresolvableRef)
	if err == nil || !strings.Contains(err.Error(), "pull base image") {
		t.Errorf("expected pull-base-image error, got %v", err)
	}
	if len(mock.createdContainers) != 0 {
		t.Error("container must not be created when the base image is unavailable")
	}
}

// --- installFeatures -----------------------------------------------------------

// covInstallFeatures composes the split resolve+install pipeline so these
// coverage tests keep exercising the full download → sort → install flow that
// the former installFeatures method provided in one call. Download errors come
// from resolveFeatures, install errors from installResolvedFeatures — matching
// the original error semantics.
func covInstallFeatures(p *Provisioner, ctx context.Context, cid string, cfg *Config, cb func(string)) ([]*ResolvedFeature, error) {
	sorted, opts, err := p.resolveFeatures(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := p.installResolvedFeatures(ctx, cid, sorted, opts, cb, nil); err != nil {
		return nil, err
	}
	return sorted, nil
}

func TestInstallFeatures_NoFeaturesIsNoop(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(nil)
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	got, err := covInstallFeatures(p, context.Background(), "cid", &Config{Image: "x"}, nil)
	if err != nil || got != nil {
		t.Errorf("expected nil/nil for empty features, got %v, %v", got, err)
	}
	if len(exec.execs) != 0 {
		t.Errorf("no execs expected, got %d", len(exec.execs))
	}
}

func TestInstallFeatures_DependencyOrderAndCallback(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	refA := "ghcr.io/t/features/aaa:1"
	refB := "ghcr.io/t/features/bbb:1"
	// aaa declares it installs after bbb, inverting the alphabetical order.
	covSeedFeature(t, cacheDir, refA, `{"id":"aaa","version":"1","installsAfter":["bbb"]}`)
	covSeedFeature(t, cacheDir, refB, `{"id":"bbb","version":"1"}`)

	exec := newCovExecClient(nil)
	p := newCovProvisioner(&mockCommitClient{}, exec, cacheDir)

	cfg := &Config{Image: "x", Features: map[string]map[string]any{
		refA: {"version": "2"},
		refB: nil,
	}}
	var callbackOrder []string
	sorted, err := covInstallFeatures(p, context.Background(), "cid", cfg, func(id string) {
		callbackOrder = append(callbackOrder, id)
	})
	if err != nil {
		t.Fatalf("installFeatures: %v", err)
	}
	if featureIDs(sorted) != "bbb,aaa" {
		t.Errorf("install order = %s, want bbb,aaa", featureIDs(sorted))
	}
	if strings.Join(callbackOrder, ",") != "bbb,aaa" {
		t.Errorf("beforeInstall order = %v, want [bbb aaa]", callbackOrder)
	}
	// The broken-apt-source removal first, then per feature: mkdir,
	// install.sh, rm → 7 execs; 2 tar copies.
	if len(exec.execs) != 7 {
		t.Fatalf("expected 7 execs, got %d", len(exec.execs))
	}
	if !strings.Contains(exec.execCmd(0), "yarn.list") {
		t.Errorf("first exec = %q, want the broken apt source removal", exec.execCmd(0))
	}
	if len(exec.copies) != 2 {
		t.Errorf("expected 2 CopyToContainer calls, got %d", len(exec.copies))
	}
	if !strings.Contains(exec.execCmd(2), "/tmp/devcontainer-features/bbb/install.sh") {
		t.Errorf("first install exec = %q, want bbb install.sh", exec.execCmd(2))
	}
	if !strings.Contains(exec.execCmd(5), "/tmp/devcontainer-features/aaa/install.sh") {
		t.Errorf("second install exec = %q, want aaa install.sh", exec.execCmd(5))
	}
	// User options are passed as uppercased env vars to aaa's install.sh.
	foundVersion := false
	for _, e := range exec.execs[5].Env {
		if e == "VERSION=2" {
			foundVersion = true
		}
	}
	if !foundVersion {
		t.Errorf("aaa install env missing VERSION=2: %v", exec.execs[5].Env)
	}
}

func TestInstallFeatures_DownloadErrorPropagates(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	goodRef := "ghcr.io/t/features/good:1"
	covSeedFeature(t, cacheDir, goodRef, `{"id":"good","version":"1"}`)

	exec := newCovExecClient(nil)
	p := newCovProvisioner(&mockCommitClient{}, exec, cacheDir)
	cfg := &Config{Image: "x", Features: map[string]map[string]any{
		goodRef:               nil,
		"ghcr.io/t/bad ref:1": nil, // unparseable → download fails without network
	}}
	_, err := covInstallFeatures(p, context.Background(), "cid", cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "downloading feature") {
		t.Errorf("expected download error, got %v", err)
	}
}

func TestInstallFeatures_InstallErrorPropagates(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	ref := "ghcr.io/t/features/broken:1"
	covSeedFeature(t, cacheDir, ref, `{"id":"broken","version":"1"}`)

	exec := newCovExecClient(func(_ int, cfg client.ExecCreateOptions) covExecResult {
		if strings.Contains(strings.Join(cfg.Cmd, " "), "install.sh") {
			return covExecResult{output: "compile error", exitCode: 1}
		}
		return covExecResult{}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, cacheDir)
	cfg := &Config{Image: "x", Features: map[string]map[string]any{ref: nil}}
	_, err := covInstallFeatures(p, context.Background(), "cid", cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "installing feature broken") {
		t.Errorf("expected install error for broken, got %v", err)
	}
}

// --- runFeatureLifecycleCommands ------------------------------------------------

func TestRunFeatureLifecycleCommands_RunsAsAgentUser(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{output: "hook done"}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	features := []*ResolvedFeature{
		nil,                                      // skipped
		{Metadata: FeatureMetadata{ID: "quiet"}}, // no hook
		{Metadata: FeatureMetadata{ID: "hooked", PostCreateCommand: "echo hi"}}, // string form
	}
	if err := p.runFeatureLifecycleCommands(context.Background(), "cid", features, p.installer.execInContainerAsUser); err != nil {
		t.Fatalf("runFeatureLifecycleCommands: %v", err)
	}
	if len(exec.execs) != 1 {
		t.Fatalf("expected exactly 1 exec, got %d", len(exec.execs))
	}
	e := exec.execs[0]
	if e.User != "1001:1001" {
		t.Errorf("user = %q, want 1001:1001", e.User)
	}
	if e.Cmd[len(e.Cmd)-1] != "set -e\necho hi" {
		t.Errorf("cmd = %q, want strict-mode wrapped hook", e.Cmd)
	}
	env := strings.Join(e.Env, " ")
	if !strings.Contains(env, "HOME=/home/agent") || !strings.Contains(env, "USER=agent") {
		t.Errorf("env = %v, want agent HOME/USER", e.Env)
	}
}

func TestRunFeatureLifecycleCommands_Failures(t *testing.T) {
	t.Parallel()

	feature := []*ResolvedFeature{{Metadata: FeatureMetadata{ID: "f", PostCreateCommand: "boom"}}}

	// Non-zero exit.
	exec := newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{output: "stack trace", exitCode: 3}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err := p.runFeatureLifecycleCommands(context.Background(), "cid", feature, p.installer.execInContainerAsUser)
	if err == nil || !strings.Contains(err.Error(), "postCreateCommand (feature f), command 1 of 1, exit code 3") {
		t.Errorf("expected exit-3 error, got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "stack trace") {
		t.Errorf("error repeats the hook output: %v", err)
	}

	// Transport error.
	exec = newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{createErr: errors.New("daemon gone")}
	})
	p = newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err = p.runFeatureLifecycleCommands(context.Background(), "cid", feature, p.installer.execInContainerAsUser)
	if err == nil || !strings.Contains(err.Error(), "postCreateCommand (feature f), command 1 of 1") {
		t.Errorf("expected wrapped exec error, got %v", err)
	}
}

// --- installMise -----------------------------------------------------------------

func TestInstallMiseMethod_ParseAndValidateErrors(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(nil)
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())

	if err := p.installMise(context.Background(), "cid", "[tools\nnope", p.installer.execInContainerAsUser); err == nil {
		t.Error("expected parse error for malformed TOML")
	}
	if err := p.installMise(context.Background(), "cid", "[tools]\n\"bad!name\" = \"1\"", p.installer.execInContainerAsUser); err == nil {
		t.Error("expected validation error for invalid tool name")
	}
	if len(exec.execs) != 0 {
		t.Errorf("invalid configs must not exec anything, got %d execs", len(exec.execs))
	}
}

func TestInstallMiseMethod_EmptyToolsSkips(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(nil)
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	if err := p.installMise(context.Background(), "cid", "[tools]\n", p.installer.execInContainerAsUser); err != nil {
		t.Fatalf("installMise: %v", err)
	}
	if len(exec.execs) != 0 {
		t.Errorf("empty mise config must skip installation, got %d execs", len(exec.execs))
	}
}

func TestInstallMiseMethod_FullPipeline(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(nil)
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	if err := p.installMise(context.Background(), "cid", "[tools]\nnode = \"22\"", p.installer.execInContainerAsUser); err != nil {
		t.Fatalf("installMise: %v", err)
	}
	// InstallMise (2 calls — install-to-/usr/local/bin, verify) +
	// InstallMiseTools (5 calls). The separate symlink step is gone: mise is
	// installed at its final path rather than linked out of root's home. The
	// fifth tools call is verifyMiseShims — reshim's exit code does not tell
	// you whether the shims it wrote resolve.
	if len(exec.execs) != 7 {
		t.Fatalf("expected 7 execs, got %d", len(exec.execs))
	}
	if !strings.Contains(exec.execCmd(0), miseBootstrapURL) {
		t.Errorf("exec 0 = %q, want mise installer download", exec.execCmd(0))
	}
	if exec.execs[0].User != "0:0" {
		t.Errorf("mise binary install must run as root, got %q", exec.execs[0].User)
	}
	if !strings.Contains(exec.execCmd(2), `node = "22"`) {
		t.Errorf("exec 2 = %q, want config write containing the tool pin", exec.execCmd(2))
	}
	if exec.execCmd(4) != "mise install --yes" || exec.execs[4].User != "1001:1001" {
		t.Errorf("exec 4 = %q (user %q), want mise install --yes as agent", exec.execCmd(4), exec.execs[4].User)
	}
}

func TestInstallMiseMethod_BinaryInstallFailure(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(func(call int, _ client.ExecCreateOptions) covExecResult {
		if call == 0 {
			return covExecResult{output: "curl: 404", exitCode: 22}
		}
		return covExecResult{}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err := p.installMise(context.Background(), "cid", "[tools]\nnode = \"22\"", p.installer.execInContainerAsUser)
	if !errors.Is(err, ErrMiseInstallFailed) {
		t.Errorf("expected ErrMiseInstallFailed, got %v", err)
	}
}

func TestInstallMiseMethod_ToolsInstallFailure(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(func(call int, _ client.ExecCreateOptions) covExecResult {
		if call == 2 { // first InstallMiseTools call: write config
			return covExecResult{output: "disk full", exitCode: 1}
		}
		return covExecResult{}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err := p.installMise(context.Background(), "cid", "[tools]\nnode = \"22\"", p.installer.execInContainerAsUser)
	if err == nil || !strings.Contains(err.Error(), "mise_config, exit code 1") {
		t.Errorf("expected write-config error, got %v", err)
	}
}

// --- runPostCreateCommands ---------------------------------------------------------

func TestRunPostCreateCommands_Failures(t *testing.T) {
	t.Parallel()

	cfg := &Config{Image: "x", PostCreateCommand: []string{"make setup"}}

	exec := newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{output: "make: error", exitCode: 2}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err := p.runPostCreateCommands(context.Background(), "cid", cfg, p.installer.execInContainerAsUser)
	if err == nil || !strings.Contains(err.Error(), "postCreateCommand, command 1 of 1, exit code 2") || strings.Contains(err.Error(), "make") {
		t.Errorf("expected exit-code error, got %v", err)
	}

	exec = newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{createErr: errors.New("daemon gone")}
	})
	p = newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err = p.runPostCreateCommands(context.Background(), "cid", cfg, p.installer.execInContainerAsUser)
	if err == nil || !strings.Contains(err.Error(), "postCreateCommand, command 1 of 1") || strings.Contains(err.Error(), "make") {
		t.Errorf("expected wrapped exec error, got %v", err)
	}
}

func TestRunPostCreateCommands_RunsAllInOrderWithOutput(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{output: "done"}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	cfg := &Config{Image: "x", PostCreateCommand: []string{"first", "second"}}
	if err := p.runPostCreateCommands(context.Background(), "cid", cfg, p.installer.execInContainerAsUser); err != nil {
		t.Fatalf("runPostCreateCommands: %v", err)
	}
	if len(exec.execs) != 2 {
		t.Fatalf("expected 2 execs, got %d", len(exec.execs))
	}
	if !strings.HasSuffix(exec.execCmd(0), "set -e\nfirst") || !strings.HasSuffix(exec.execCmd(1), "set -e\nsecond") {
		t.Errorf("commands = %q, %q", exec.execCmd(0), exec.execCmd(1))
	}
	if exec.execs[0].User != "1001:1001" {
		t.Errorf("user = %q, want 1001:1001", exec.execs[0].User)
	}
}

// --- writeAggregatedContainerEnv -----------------------------------------------------

func TestWriteAggregatedContainerEnv(t *testing.T) {
	t.Parallel()

	// Empty env: no exec at all.
	exec := newCovExecClient(nil)
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	if err := p.writeAggregatedContainerEnv(context.Background(), "cid", nil, p.installer.execInContainerAsUser); err != nil {
		t.Fatalf("empty env: %v", err)
	}
	if len(exec.execs) != 0 {
		t.Errorf("empty env must not exec, got %d", len(exec.execs))
	}

	// Deterministic, sorted key order in the written content.
	env := map[string]string{"ZED": "26", "ALPHA": "1"}
	if err := p.writeAggregatedContainerEnv(context.Background(), "cid", env, p.installer.execInContainerAsUser); err != nil {
		t.Fatalf("writeAggregatedContainerEnv: %v", err)
	}
	cmd := exec.execCmd(0)
	if !strings.Contains(cmd, `ALPHA=1\nZED=26\n`) {
		t.Errorf("written content not sorted/terminated as expected: %q", cmd)
	}
	if !strings.Contains(cmd, ">> /etc/environment") {
		t.Errorf("must append to /etc/environment: %q", cmd)
	}
	if exec.execs[0].User != "0:0" {
		t.Errorf("env write must run as root, got %q", exec.execs[0].User)
	}
}

func TestWriteAggregatedContainerEnv_Failures(t *testing.T) {
	t.Parallel()

	env := map[string]string{"A": "1"}

	exec := newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{exitCode: 1}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err := p.writeAggregatedContainerEnv(context.Background(), "cid", env, p.installer.execInContainerAsUser)
	if err == nil || !strings.Contains(err.Error(), "exit code 1") {
		t.Errorf("expected exit-code error, got %v", err)
	}

	exec = newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{createErr: errors.New("daemon gone")}
	})
	p = newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err = p.writeAggregatedContainerEnv(context.Background(), "cid", env, p.installer.execInContainerAsUser)
	if err == nil || !strings.Contains(err.Error(), "writing containerEnv") {
		t.Errorf("expected wrapped exec error, got %v", err)
	}
}

// --- cleanupCaches ---------------------------------------------------------------------

func TestCleanupCaches(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(nil)
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	if err := p.cleanupCaches(context.Background(), "cid", p.installer.execInContainerAsUser, nil); err != nil {
		t.Fatalf("cleanupCaches: %v", err)
	}
	cmd := exec.execCmd(0)
	for _, path := range []string{"/var/cache/apt", "/home/agent/.npm", "chmod 1777 /tmp"} {
		if !strings.Contains(cmd, path) {
			t.Errorf("cleanup script missing %q:\n%s", path, cmd)
		}
	}
}

// mainCleanupScript checks the non-mise cleanup paths and symlink guard.
const mainCleanupScript = `set -u
for path in \
  /var/cache/apt \
  /var/lib/apt/lists \
  /var/tmp \
  /tmp \
  /root/.cache \
  /root/.npm \
  /root/.cargo/registry/cache \
  /root/.cargo/registry/src \
  /root/.yarn/cache \
  /home/agent/.cache/pip \
  /home/agent/.npm; do
  [ ! -L "$path" ] || continue
  rm -rf "$path"/* "$path"/.[!.]* "$path"/..?* 2>/dev/null || true
done
# Keep mountpoints /tmp and /var/tmp themselves; recreate if the rm wiped them.
mkdir -p /tmp /var/tmp
chmod 1777 /tmp /var/tmp`

// The build pins mise's cache under /opt/mise, the running container reads it
// from the agent's home on a read-only root. What the build cached there is
// never read again (#5384).
func TestCleanupScript_EmptiesMiseBuildCache(t *testing.T) {
	t.Parallel()

	var buildCache, runtimeCache string
	for _, kv := range miseBuildEnv {
		if kv[0] == "MISE_CACHE_DIR" {
			buildCache = kv[1]
		}
	}
	for _, kv := range MiseRuntimeEnv {
		if kv[0] == "MISE_CACHE_DIR" {
			runtimeCache = kv[1]
		}
	}
	if buildCache != miseBuildCacheDir || buildCache == runtimeCache {
		t.Fatalf("build cache %q must be %q and differ from the runtime cache %q", buildCache, miseBuildCacheDir, runtimeCache)
	}

	// The directory is one more entry of the loop, nothing else changes.
	want := strings.Replace(mainCleanupScript, "for path in \\\n", "for path in \\\n  /opt/mise/cache \\\n", 1)
	if got := cleanupScript(false); got != want {
		t.Errorf("cleanup script:\n%s\nwant:\n%s", got, want)
	}
	if got := cleanupScript(true); got != mainCleanupScript {
		t.Errorf("keeping the mise cache must leave the script as it was:\n%s", got)
	}
}

func TestRuntimeReadsMiseBuildCache(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"nil env", nil, false},
		{"runtime default", ensureAgentToolPath(nil), false},
		{"operator points the runtime at the build cache", map[string]string{"MISE_CACHE_DIR": "/opt/mise/cache"}, true},
		{"same directory, different spelling", map[string]string{"MISE_CACHE_DIR": " /opt/mise//cache/ "}, true},
		{"runtime descendant", map[string]string{"MISE_CACHE_DIR": "/opt/mise/cache/runtime"}, true},
		{"normalized descendant", map[string]string{"MISE_CACHE_DIR": "/opt/mise/cache/tmp/../runtime"}, true},
		{"another directory", map[string]string{"MISE_CACHE_DIR": "/opt/mise/cache2"}, false},
		{"empty value", map[string]string{"MISE_CACHE_DIR": ""}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runtimeReadsMiseBuildCache(tt.env); got != tt.want {
				t.Errorf("runtimeReadsMiseBuildCache(%v) = %t, want %t", tt.env, got, tt.want)
			}
		})
	}
}

// Both paths that produce an image hand the aggregated runtime env to the
// cleanup: the exec'd script on the commit path keeps or empties accordingly.
func TestCleanupCaches_KeepsMiseCacheTheRuntimeReads(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"default runtime", ensureAgentToolPath(nil), cleanupScript(false)},
		{"operator override", ensureAgentToolPath(map[string]string{"MISE_CACHE_DIR": "/opt/mise/cache"}), mainCleanupScript},
	} {
		t.Run(tt.name, func(t *testing.T) {
			exec := newCovExecClient(nil)
			p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
			if err := p.cleanupCaches(context.Background(), "cid", p.installer.execInContainerAsUser, tt.env); err != nil {
				t.Fatal(err)
			}
			if cmd := exec.execCmd(0); !strings.Contains(cmd, tt.want) {
				t.Errorf("exec'd script:\n%s\nwant it to contain:\n%s", cmd, tt.want)
			}
		})
	}
}

func TestCleanupCaches_Failures(t *testing.T) {
	t.Parallel()

	exec := newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{exitCode: 9}
	})
	p := newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	err := p.cleanupCaches(context.Background(), "cid", p.installer.execInContainerAsUser, nil)
	if err == nil || !strings.Contains(err.Error(), "exited with code 9") {
		t.Errorf("expected exit-code error, got %v", err)
	}

	exec = newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
		return covExecResult{createErr: errors.New("daemon gone")}
	})
	p = newCovProvisioner(&mockCommitClient{}, exec, t.TempDir())
	if err := p.cleanupCaches(context.Background(), "cid", p.installer.execInContainerAsUser, nil); err == nil {
		t.Error("expected exec error to propagate")
	}
}

func TestProvisionUnverifiedMiseBootstrapNeverCommits(t *testing.T) {
	daemon := &mockCommitClient{existingImages: []string{offlineBaseImage}}
	exec := newCovExecClient(func(_ int, opts client.ExecCreateOptions) covExecResult {
		if strings.Contains(strings.Join(opts.Cmd, " "), miseBootstrapURL) {
			return covExecResult{output: "mise bootstrap checksum mismatch", exitCode: 1}
		}
		return covExecResult{}
	})
	p := newCovProvisioner(daemon, exec, t.TempDir())
	cfg := &Config{Image: offlineBaseImage}
	result, err := p.Provision(t.Context(), cfg.Image, cfg, `{"tools":{"node":"22"}}`)
	if !errors.Is(err, ErrMiseInstallFailed) || result != nil || len(daemon.commitRefs) != 0 || len(daemon.removedIDs) != 1 {
		t.Fatalf("unverified bootstrap reached publication or leaked a build container: result=%v err=%v commits=%v removed=%v", result, err, daemon.commitRefs, daemon.removedIDs)
	}
}
