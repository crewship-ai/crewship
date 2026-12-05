//go:build linux && feature_transport_probe

package devcontainer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

const probeFeatureDir = "/tmp/devcontainer-features"

func TestRootlessFeatureTransportParity(t *testing.T) {
	socketPath := os.Getenv("FEATURE_PROBE_SOCKET")
	base := os.Getenv("FEATURE_PROBE_BASE_ID")
	if !filepath.IsAbs(socketPath) || filepath.Base(socketPath) != "transport-probe.sock" || !dockerutil.IsLocalImageID(base) {
		t.Fatal("requires the disposable probe socket and fixture base identity")
	}
	socket, err := os.Stat(socketPath)
	if err != nil || socket.Mode()&os.ModeSocket == 0 || os.Geteuid() == 0 {
		t.Fatal("expected an existing private rootless test socket")
	}
	api, err := client.New(client.WithHost("unix://" + socketPath))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = api.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	podman, err := dockerutil.DetectPodman(ctx, api)
	if err != nil || !podman {
		t.Fatalf("expected isolated Podman, got %t, %v", podman, err)
	}
	installer := NewInstaller(api, testLogger())
	type transfer func(context.Context, string, []byte) error
	archiveTransfer := func(ctx context.Context, id string, input []byte) error {
		_, err := api.CopyToContainer(ctx, id, client.CopyToContainerOptions{
			DestinationPath: probeFeatureDir, Content: bytes.NewReader(input),
		})
		return err
	}
	execTransfer := func(ctx context.Context, id string, input []byte) error {
		return probeExtractFeature(ctx, api, id, input)
	}
	cases := []struct {
		name     string
		transfer transfer
	}{{"archive", archiveTransfer}, {"exec", execTransfer}}
	features := make(map[string][]byte)
	for _, name := range []string{"first", "second"} {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "nested"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "nested", "data"), []byte("fixture payload "+name+"\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("#!/bin/sh\ntest -r nested/data\n"), 0o750); err != nil {
			t.Fatal(err)
		}
		blob, err := createTarFromDir(dir, name)
		if err != nil {
			t.Fatal(err)
		}
		features[name] = blob.Bytes()
	}
	var baseline string
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := startFeatureProbeScratch(t, ctx, api, base)
			for phase := 0; phase < 3; phase++ {
				var observations strings.Builder
				for _, name := range []string{"first", "second"} {
					started := time.Now()
					if err := tc.transfer(ctx, id, features[name]); err != nil {
						t.Fatal(err)
					}
					t.Logf("transfer=%s sample=%d feature=%s elapsed=%s archive_sha256=%x", tc.name, phase+1, name, time.Since(started), sha256.Sum256(features[name]))
					out, code, err := installer.execInContainerInDir(ctx, id, probeFeatureDir+"/"+name, []string{
						"sh", "-ec", `sh ./install.sh
if [ "$1" = first ]; then printf 'installed\n' > /tmp/previous-feature; else grep -Fx installed /tmp/previous-feature; fi
stat -c '%u:%g %a %s' install.sh nested nested/data
sha256sum install.sh nested/data`, "probe", name,
					}, nil)
					if err != nil || code != 0 {
						t.Fatalf("feature install exit=%d, error=%v, output=%s", code, err, out)
					}
					observations.WriteString(out)
					_, code, err = installer.execInContainer(ctx, id, []string{"rm", "-r", probeFeatureDir + "/" + name}, nil)
					if err != nil || code != 0 {
						t.Fatalf("isolated fixture file cleanup exit=%d, error=%v", code, err)
					}
				}
				if baseline == "" {
					baseline = observations.String()
				}
				if observations.String() != baseline {
					t.Fatalf("runtime file content, modes, numeric ownership, or ordering differ: want %q got %q", baseline, observations.String())
				}
			}
			t.Logf("verified ordered fixture observation %q", baseline)
			if err := tc.transfer(ctx, id, []byte("invalid fixture archive")); err == nil {
				t.Fatal("malformed benign fixture archive was reported as success")
			}
			stopped, stop := context.WithCancel(ctx)
			stop()
			if err := tc.transfer(stopped, id, features["first"]); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled call returned %v", err)
			}
		})
	}
}

func startFeatureProbeScratch(t *testing.T, ctx context.Context, api *client.Client, base string) string {
	t.Helper()
	created, err := dockerutil.CreateContainer(ctx, api, client.ContainerCreateOptions{
		Config:     &container.Config{Image: base, User: "0:0", Entrypoint: []string{"sleep"}, Cmd: []string{"infinity"}},
		HostConfig: &container.HostConfig{NetworkMode: "none"},
		Name:       tempContainerName(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupProvisioningContainer(api, created.ID, 10*time.Second)
		cleanup, finish := context.WithTimeout(context.Background(), 5*time.Second)
		defer finish()
		if _, err := api.ContainerInspect(cleanup, created.ID, client.ContainerInspectOptions{}); !isImageNotFound(err) {
			t.Errorf("owned scratch removal not verified: %v", err)
		}
	})
	if _, err := api.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	installer := NewInstaller(api, testLogger())
	if _, code, err := installer.execInContainer(ctx, created.ID, []string{"mkdir", "-p", probeFeatureDir}, nil); err != nil || code != 0 {
		t.Fatalf("fixture stage exit=%d, error=%v", code, err)
	}
	return created.ID
}

func probeExtractFeature(ctx context.Context, api *client.Client, id string, input []byte) error {
	created, err := api.ExecCreate(ctx, id, client.ExecCreateOptions{
		Cmd:  []string{"tar", "-xp", "--numeric-owner", "--no-overwrite-dir", "-f", "-", "-C", probeFeatureDir},
		User: "0:0", AttachStdin: true, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return err
	}
	attached, err := api.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return err
	}
	defer attached.Close()
	stopClose := context.AfterFunc(ctx, attached.Close)
	defer stopClose()
	written := make(chan error, 1)
	go func() {
		_, err := io.Copy(attached.Conn, bytes.NewReader(input))
		written <- errors.Join(err, attached.CloseWrite())
	}()
	out := &provisionExecOutput{exact: true}
	mediaType, _ := attached.MediaType()
	readErr := copyProvisionExecStream(out, attached.Reader, mediaType == "application/vnd.docker.multiplexed-stream")
	attached.Close()
	writeErr := <-written
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := errors.Join(readErr, writeErr); err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		state, err := api.ExecInspect(wait, created.ID, client.ExecInspectOptions{})
		if err != nil {
			return err
		}
		if !state.Running {
			if state.ExitCode != 0 {
				return fmt.Errorf("fixture tar exit %d: %s", state.ExitCode, out.String())
			}
			return nil
		}
		select {
		case <-wait.Done():
			return wait.Err()
		case <-poll.C:
		}
	}
}
