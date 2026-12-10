package devcontainer

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

type featureExecInput struct {
	net.Conn
	input  bytes.Buffer
	closed bool
}

func (c *featureExecInput) Write(p []byte) (int, error) { return c.input.Write(p) }
func (c *featureExecInput) CloseWrite() error {
	c.closed = true
	return nil
}

type featureCopyEngine struct {
	mockDockerClient
	engine      string
	rootless    bool
	tarMissing  bool
	tarExitCode int
	extract     *featureExecInput
}

func (f *featureCopyEngine) ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error) {
	return client.ServerVersionResult{Components: []system.ComponentVersion{{Name: f.engine}}}, nil
}

func (f *featureCopyEngine) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	info := client.SystemInfoResult{}
	if f.rootless {
		info.Info.SecurityOptions = []string{"name=rootless"}
	}
	return info, nil
}

func (f *featureCopyEngine) ExecAttach(ctx context.Context, id string, opts client.ExecAttachOptions) (client.ExecAttachResult, error) {
	last := f.execCreated[len(f.execCreated)-1]
	if last.AttachStdin {
		f.extract = &featureExecInput{Conn: newMockConn("")}
		return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(f.extract, "application/vnd.docker.raw-stream")}, nil
	}
	return f.mockDockerClient.ExecAttach(ctx, id, opts)
}

func (f *featureCopyEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	last := f.execCreated[len(f.execCreated)-1]
	switch {
	case last.AttachStdin:
		return client.ExecInspectResult{ExitCode: f.tarExitCode}, nil
	case f.tarMissing && last.Cmd[0] == "sh":
		return client.ExecInspectResult{ExitCode: 127}, nil
	default:
		return client.ExecInspectResult{}, nil
	}
}

func TestInstallFeatureRootlessPodmanStreamsOneArchive(t *testing.T) {
	dir := t.TempDir()
	const script = "#!/bin/bash\ntrue\n"
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &featureCopyEngine{engine: "Podman Engine", rootless: true}
	err := NewInstaller(f, testLogger()).InstallFeature(t.Context(), "scratch-id",
		&ResolvedFeature{Dir: dir, Metadata: FeatureMetadata{ID: "test-feature"}}, nil)
	if err != nil || len(f.copiedTars) != 0 || f.extract == nil || !f.extract.closed {
		t.Fatalf("feature stream: err=%v archive calls=%d stdin=%+v", err, len(f.copiedTars), f.extract)
	}
	if len(f.execCreated) != 5 || !slices.Equal(f.execCreated[2].Cmd, []string{"tar", "-xpkf", "-", "-C", "/tmp/devcontainer-features"}) ||
		f.execCreated[2].User != "0:0" || f.execCreated[3].WorkingDir != "/tmp/devcontainer-features/test-feature" {
		t.Fatalf("feature staging and install order: %+v", f.execCreated)
	}
	tr := tar.NewReader(&f.extract.input)
	if h, err := tr.Next(); err != nil || h.Name != "test-feature/" {
		t.Fatalf("archive root: %+v, %v", h, err)
	}
	if h, err := tr.Next(); err != nil || h.Name != "test-feature/install.sh" || h.Mode != 0o755 {
		t.Fatalf("archive script: %+v, %v", h, err)
	}
	if data, err := io.ReadAll(tr); err != nil || string(data) != script {
		t.Fatalf("archive content: %q, %v", data, err)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("extra archive entry: %v", err)
	}
}

func TestFeatureCopyKeepsDaemonPathWhenExecIsNotApplicable(t *testing.T) {
	for _, tt := range []struct {
		name string
		f    *featureCopyEngine
	}{
		{"Docker", &featureCopyEngine{engine: "Engine", rootless: true}},
		{"rootful Podman", &featureCopyEngine{engine: "Podman Engine"}},
		{"rootless image without tar", &featureCopyEngine{engine: "Podman Engine", rootless: true, tarMissing: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := NewInstaller(tt.f, testLogger()).copyFeature(t.Context(), "scratch-id", "/tmp/features", strings.NewReader("archive"))
			if err != nil || tt.f.extract != nil || len(tt.f.copiedTars) != 1 || string(tt.f.copiedTars[0].data) != "archive" {
				t.Fatalf("daemon copy: %v, %+v", err, tt.f.copiedTars)
			}
		})
	}
}

func TestFeatureCopyRejectsFailedRootlessExtractionWithoutDaemonRetry(t *testing.T) {
	f := &featureCopyEngine{engine: "Podman Engine", rootless: true, tarExitCode: 2}
	err := NewInstaller(f, testLogger()).copyFeature(t.Context(), "scratch-id", "/tmp/features", strings.NewReader("archive"))
	if err == nil || !strings.Contains(err.Error(), "exit code 2") || len(f.copiedTars) != 0 {
		t.Fatalf("extraction failure = %v, archive calls = %d", err, len(f.copiedTars))
	}
}

// retryCopyEngine keeps track of the staged files as a container would: tar -k
// fails while they exist, and the first install.sh breaks off on a download.
type retryCopyEngine struct {
	featureCopyEngine
	staged   bool
	installs int
	exitCode int
	onBash   func()
}

func (f *retryCopyEngine) ExecCreate(ctx context.Context, id string, opts client.ExecCreateOptions) (client.ExecCreateResult, error) {
	if err := ctx.Err(); err != nil {
		return client.ExecCreateResult{}, err
	}
	return f.featureCopyEngine.ExecCreate(ctx, id, opts)
}

func (f *retryCopyEngine) ExecAttach(ctx context.Context, id string, opts client.ExecAttachOptions) (client.ExecAttachResult, error) {
	last := f.execCreated[len(f.execCreated)-1]
	f.exitCode = 0
	switch last.Cmd[0] {
	case "tar":
		if f.staged {
			f.exitCode = 2
		}
		f.staged = true
	case "rm":
		f.staged = false
	case "bash":
		f.installs++
		if f.onBash != nil {
			f.onBash()
		}
		if f.installs == 1 {
			f.exitCode = 56
			conn := newMockConn("curl: (56) Recv failure: Connection reset by peer\n")
			return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(conn, "application/vnd.docker.raw-stream")}, nil
		}
	}
	return f.featureCopyEngine.ExecAttach(ctx, id, opts)
}

func (f *retryCopyEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{ExitCode: f.exitCode}, nil
}

func TestFeatureRetryAfterNetworkFailureReplacesStagedFiles(t *testing.T) {
	old := buildRetryBackoff
	buildRetryBackoff = 0
	t.Cleanup(func() { buildRetryBackoff = old })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &retryCopyEngine{featureCopyEngine: featureCopyEngine{engine: "Podman Engine", rootless: true}}
	p := &Provisioner{installer: NewInstaller(f, testLogger()), logger: testLogger()}
	err := p.installFeatureRetryingNetwork(t.Context(), "scratch-id",
		&ResolvedFeature{Dir: dir, Metadata: FeatureMetadata{ID: "test-feature"}}, nil)
	if err != nil || f.installs != 2 {
		t.Fatalf("retry after a broken download: err=%v installs=%d", err, f.installs)
	}
}

func TestInstallFeatureCancelledStillRemovesStagedFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("true\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := &retryCopyEngine{featureCopyEngine: featureCopyEngine{engine: "Podman Engine", rootless: true}, onBash: cancel}
	err := NewInstaller(f, testLogger()).InstallFeature(ctx, "scratch-id",
		&ResolvedFeature{Dir: dir, Metadata: FeatureMetadata{ID: "test-feature"}}, nil)
	if err == nil || f.staged {
		t.Fatalf("cancelled install: err=%v, files left behind=%v", err, f.staged)
	}
}
