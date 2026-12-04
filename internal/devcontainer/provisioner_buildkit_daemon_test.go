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
}

func (d *buildKitTestDaemon) DaemonHost() string { return "unix:///same-daemon.sock" }

func (d *buildKitTestDaemon) ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error) {
	d.versionCalls++
	return client.ServerVersionResult{Components: []system.ComponentVersion{{Name: d.engine}}}, d.probeErr
}

func TestProvisionBuildKitUsesCommitDaemonEngine(t *testing.T) {
	const ref = "ghcr.io/devcontainers/features/common-utils:2"
	const shimMessage = "builder reached on the configured daemon"
	for _, tc := range []struct {
		name, engine string
		probeErr     error
		wantBuildKit bool
	}{
		{name: "Podman falls back", engine: "Podman Engine"},
		{name: "Docker keeps BuildKit", engine: "Engine", wantBuildKit: true},
		{name: "unavailable probe falls back", probeErr: errors.New("version request failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cacheDir := t.TempDir()
			covSeedFeature(t, cacheDir, ref, `{"id":"common-utils","version":"2"}`)
			bin := filepath.Join(t.TempDir(), "docker")
			script := "#!/bin/sh\n" +
				"if [ \"$1\" = build ] && [ \"$DOCKER_HOST\" = unix:///same-daemon.sock ]; then\n" +
				"  echo '" + shimMessage + "'\n" +
				"fi\nexit 1\n"
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			daemon := &buildKitTestDaemon{engine: tc.engine, probeErr: tc.probeErr}
			p := newCovProvisioner(daemon, newCovExecClient(nil), cacheDir)
			p.SetImageBuilder(&DockerBuildKitBuilder{bin: bin, host: daemon.DaemonHost(), logger: testLogger()})
			cfg := &Config{Image: "ubuntu:22.04", Features: map[string]map[string]any{ref: nil}}
			sink, events := collectEvents()
			_, err := p.Provision(t.Context(), cfg.Image, cfg, "", WithProvisionSink(sink))
			if daemon.versionCalls != 1 {
				t.Fatalf("commit daemon got %d version requests, want one", daemon.versionCalls)
			}
			if tc.wantBuildKit {
				if err == nil || !strings.Contains(err.Error(), shimMessage) {
					t.Fatalf("same-daemon BuildKit CLI was not invoked: %v", err)
				}
			} else if err != nil || hasStep(*events, ProvStepImageBuildStart, ProvStatusStarted) ||
				!hasStep(*events, ProvStepFeatureInstall, ProvStatusCompleted) || len(daemon.committedIDs) != 1 {
				t.Fatalf("feature installation did not complete through the commit path: %v, events=%v", err, steps(*events))
			}
		})
	}
}
