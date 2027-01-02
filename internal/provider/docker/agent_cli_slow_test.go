package docker

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// slowRuntime serves the fake daemon on a real podman.sock and holds chosen
// requests past the caller's limit before answering them, as a stalled Podman
// does.
type slowRuntime struct {
	stallCreates atomic.Int32 // how many exec creates to hold
	stallAll     atomic.Bool
	refuse       atomic.Bool
	creates      atomic.Int32
	starts       atomic.Int32
	inspects     atomic.Int32
}

func newSlowRuntime(t *testing.T, limit time.Duration) (*Provider, *sidecarFakeDaemon, *slowRuntime) {
	t.Helper()
	p, daemon, _ := newSidecarRefreshFixture(t, "", "running")
	fixture := stageRuntimeArtifacts(agentCLIProviderFixture(t), quietLogger())
	p.cfg.agentCLIArtifact = fixture.agentCLIArtifact
	p.cfg.ExpectedAgentCLICommit = strings.Repeat("b", 40)
	p.cfg.RequiredAgentCLICommands = []string{"version"}
	p.agentCLILimit = limit
	daemon.containers[refreshOldID].labels["crewship.agent-cli-sha256"] = fixture.agentCLIArtifact.SHA256
	daemon.sdk = &agentSDKFake{t: t, artifact: fixture.agentCLIArtifact, commit: p.cfg.ExpectedAgentCLICommit}

	// Not t.TempDir: a unix socket path has about 100 characters.
	dir, err := os.MkdirTemp("/tmp", "slow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "podman.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	s := &slowRuntime{}
	serve := daemon.handler()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hold := s.stallAll.Load()
		switch path := r.URL.Path; {
		case strings.HasSuffix(path, "/exec"):
			s.creates.Add(1)
			hold = hold || s.stallCreates.Add(-1) >= 0
		case strings.HasSuffix(path, "/start") && strings.Contains(path, "/exec/"):
			s.starts.Add(1)
		case strings.Contains(path, "/containers/") && strings.HasSuffix(path, "/json"):
			s.inspects.Add(1)
		}
		if s.refuse.Load() && strings.HasSuffix(r.URL.Path, "/exec") {
			http.Error(w, `{"message":"refused"}`, http.StatusInternalServerError)
			return
		}
		if hold {
			// The server sees that the caller left only once the body is read.
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			w.WriteHeader(http.StatusCreated)
			return
		}
		serve(w, r)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	cli, err := client.New(client.WithHost("unix://"+socket), client.WithAPIVersion("1.43"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	p.client = cli
	return p, daemon, s
}

func TestAgentCLIProbeIsRepeatedOnceWhenTheRuntimeStalls(t *testing.T) {
	p, daemon, s := newSlowRuntime(t, 3*time.Second)
	s.stallCreates.Store(1)
	if err := p.qualifyAgentCLI(t.Context(), refreshOldID); err != nil {
		t.Fatalf("one stall failed the start: %v", err)
	}
	if s.creates.Load() != 2 || s.starts.Load() != 1 {
		t.Fatalf("creates %d, starts %d; want 2 and 1", s.creates.Load(), s.starts.Load())
	}
	if daemon.count("stop ") != 0 || daemon.count("remove ") != 0 {
		t.Fatal("a slow answer touched the crew's container")
	}
}

func TestAgentCLIProbeGivesUpAfterTheSecondStall(t *testing.T) {
	p, _, s := newSlowRuntime(t, time.Second)
	s.stallCreates.Store(10)
	err := p.qualifyAgentCLI(t.Context(), refreshOldID)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "native agent CLI probe could not start") || !strings.Contains(err.Error(), "podman.sock") {
		t.Fatalf("error = %v", err)
	}
	if s.creates.Load() != 2 || s.starts.Load() != 0 {
		t.Fatalf("creates %d, starts %d; want 2 and 0", s.creates.Load(), s.starts.Load())
	}
}

// Only a runtime that answered and then stalled gets the second check.
func TestAgentCLIProbeIsNotRepeatedOtherwise(t *testing.T) {
	t.Run("nothing answers", func(t *testing.T) {
		p, _, s := newSlowRuntime(t, time.Second)
		s.stallAll.Store(true)
		if err := p.qualifyAgentCLI(t.Context(), refreshOldID); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v", err)
		}
		if s.inspects.Load() != 1 || s.creates.Load() != 0 {
			t.Fatalf("inspects %d, creates %d; want 1 and 0", s.inspects.Load(), s.creates.Load())
		}
	})
	t.Run("the probe is refused", func(t *testing.T) {
		p, _, s := newSlowRuntime(t, 10*time.Second)
		s.refuse.Store(true)
		if err := p.qualifyAgentCLI(t.Context(), refreshOldID); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v", err)
		}
		if s.creates.Load() != 1 {
			t.Fatalf("creates %d, want 1", s.creates.Load())
		}
	})
	t.Run("the start itself ran out of time", func(t *testing.T) {
		p, _, s := newSlowRuntime(t, 10*time.Second)
		s.stallCreates.Store(10)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := p.qualifyAgentCLI(ctx, refreshOldID); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v", err)
		}
		if s.creates.Load() != 1 {
			t.Fatalf("creates %d, want 1", s.creates.Load())
		}
	})
}
