package devcontainer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

type buildKitTestDaemon struct {
	mockCommitClient
	engine       string
	probeErr     error
	versionCalls int
	host         string
}

func (d *buildKitTestDaemon) DaemonHost() string {
	if d.host != "" {
		return d.host
	}
	return "unix:///same-daemon.sock"
}

func (d *buildKitTestDaemon) ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error) {
	d.versionCalls++
	return client.ServerVersionResult{Components: []system.ComponentVersion{{Name: d.engine}}}, d.probeErr
}

// TestProvisionBuildKitUsesCommitDaemonEngine pins where feature installs go.
// The Docker CLI builder is chosen only on a local Docker socket whose CLI has
// Buildx; everything else installs in the temporary container and commits,
// without the CLI ever being asked to build (#5420).
func TestProvisionBuildKitUsesCommitDaemonEngine(t *testing.T) {
	const ref = "ghcr.io/devcontainers/features/common-utils:2"
	const shimMessage = "builder reached on the configured daemon"
	for _, tc := range []struct {
		name, engine, host, env string
		probeErr                error
		noBuildx                bool
		wantVersionCalls        int
		wantBuildKit            bool
	}{
		{name: "Podman falls back", engine: "Podman Engine", wantVersionCalls: 1},
		{name: "Docker keeps BuildKit", engine: "Engine", wantVersionCalls: 1, wantBuildKit: true},
		{name: "unavailable probe falls back", probeErr: errors.New("version request failed"), wantVersionCalls: 1},
		{name: "Compose socket proxy falls back", engine: "Engine", host: "tcp://docker-socket-proxy:2375"},
		{name: "proxy alias falls back", engine: "Engine", host: "tcp://dockerproxy:2375"},
		{name: "remote TLS daemon falls back", engine: "Engine", host: "tcp://10.0.0.5:2376"},
		{name: "ssh daemon falls back", engine: "Engine", host: "ssh://builder@10.0.0.5"},
		{name: "CLI without Buildx falls back", engine: "Engine", noBuildx: true, wantVersionCalls: 1},
		{name: "operator forces the container installer", engine: "Engine", env: "container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(featureBuilderEnv, tc.env)
			cacheDir := t.TempDir()
			covSeedFeature(t, cacheDir, ref, `{"id":"common-utils","version":"2"}`)
			dir := t.TempDir()
			bin := filepath.Join(dir, "docker")
			built := filepath.Join(dir, "built")
			buildx := "  exit 0\n"
			if tc.noBuildx {
				buildx = "  echo 'docker: unknown command: docker buildx'; exit 1\n"
			}
			script := "#!/bin/sh\n" +
				"if [ \"$1\" = buildx ]; then\n" + buildx + "fi\n" +
				"if [ \"$1\" = build ]; then touch " + built + "; fi\n" +
				"if [ \"$1\" = build ] && [ \"$DOCKER_HOST\" = unix:///same-daemon.sock ]; then\n" +
				"  echo '" + shimMessage + "'\n" +
				"fi\nexit 1\n"
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			daemon := &buildKitTestDaemon{engine: tc.engine, probeErr: tc.probeErr, host: tc.host}
			p := newCovProvisioner(daemon, newCovExecClient(nil), cacheDir)
			p.SetImageBuilder(&DockerBuildKitBuilder{bin: bin, host: daemon.DaemonHost(), logger: testLogger()})
			cfg := &Config{Image: "ubuntu:22.04", Features: map[string]map[string]any{ref: nil}}
			sink, events := collectEvents()
			_, err := p.Provision(t.Context(), cfg.Image, cfg, "", WithProvisionSink(sink))
			if daemon.versionCalls != tc.wantVersionCalls {
				t.Fatalf("commit daemon got %d version requests, want %d", daemon.versionCalls, tc.wantVersionCalls)
			}
			if tc.wantBuildKit {
				// The shim prints only for the right daemon; without output
				// the error would say so.
				// A real build failure is returned, not swallowed by a
				// fallback to the container installer.
				if err == nil || !strings.Contains(err.Error(), "image_build, exit code 1: the cause is not shown") {
					t.Fatalf("same-daemon BuildKit CLI was not invoked: %v", err)
				}
				if hasStep(*events, ProvStepFeatureInstall, ProvStatusCompleted) || len(daemon.committedIDs) != 0 {
					t.Fatalf("a failed build fell through to the container installer: events=%v", steps(*events))
				}
				return
			}
			if _, statErr := os.Stat(built); !os.IsNotExist(statErr) {
				t.Fatalf("docker build was invoked on a route that must not build (stat: %v)", statErr)
			}
			if err != nil || hasStep(*events, ProvStepImageBuildStart, ProvStatusStarted) ||
				!hasStep(*events, ProvStepFeatureInstall, ProvStatusCompleted) || len(daemon.committedIDs) != 1 {
				t.Fatalf("feature installation did not complete through the commit path: %v, events=%v", err, steps(*events))
			}
		})
	}
}
