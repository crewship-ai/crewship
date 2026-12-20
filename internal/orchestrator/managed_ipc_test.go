package orchestrator

import (
	"github.com/crewship-ai/crewship/internal/provider"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/managedipc"
)

func TestManagedIPCReuse(t *testing.T) {
	o := &Orchestrator{}
	if !o.matchesIPC(&sidecarHealth{}) {
		t.Fatal("legacy sidecar rejected")
	}
	o.SetManagedIPC([]byte("installation"), "fixture")
	for _, health := range []*sidecarHealth{nil, {}, {IPCFingerprint: "unavailable"}, {IPCFingerprint: managedipc.Fingerprint([]byte("foreign"))}} {
		if o.matchesIPC(health) {
			t.Fatal("unverified sidecar reused")
		}
	}
	if !o.matchesIPC(&sidecarHealth{IPCFingerprint: managedipc.Fingerprint([]byte("installation"))}) {
		t.Fatal("same installation rejected")
	}
}

func TestManagedIPCUnavailableDoesNotStartDuplicate(t *testing.T) {
	c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if !strings.Contains(strings.Join(cfg.Cmd, " "), "--health-json") {
			t.Fatalf("unexpected start or stop %v", cfg.Cmd)
		}
		return covResult("health", `{"status":"ok","network_mode":"free","ipc_fingerprint":"unavailable"}`), nil
	}}
	o := New(c, newMemState(), covQuietLogger())
	o.SetManagedIPC([]byte("installation"), "fixture")
	o.SetSidecarEnabled(true)
	if err := o.EnsureCrewSidecar(t.Context(), CrewSidecarSpec{ContainerID: "crew", CrewID: "crew", WorkspaceID: "ws"}); err == nil {
		t.Fatal("unverified sidecar reused")
	}
	req := sidecarFlagRequest()
	req.SkipSidecar = true
	if _, err := o.ensureSidecar(t.Context(), &req, nil, req.RunID); err == nil {
		t.Fatal("unverified peer accepted")
	}
}
