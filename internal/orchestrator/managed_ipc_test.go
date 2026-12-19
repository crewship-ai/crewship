package orchestrator

import (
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
