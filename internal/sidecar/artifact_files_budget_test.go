package sidecar

import (
	"testing"
	"time"
)

// The longer wait is chosen from the packet's first bytes, so a change to how
// the packet is written must not quietly take it away.
func TestArtifactFilesAddGetsTheLongerHostBudget(t *testing.T) {
	const path = "/api/v1/internal/pages/artifact-tool"
	for name, c := range map[string]struct {
		raw  string
		want time.Duration
	}{
		"artifact_files_add":  {`{"slug":"trip","base_version":1,"add":[{"path":"a.jpg","source":"/crew/shared/a.jpg"}]}`, 120 * time.Second},
		"artifact_files_list": {`{"slug":"trip"}`, memoryHostIPCTimeout},
	} {
		packet, handled, err := artifactProjectMCPPacket(name, []byte(c.raw))
		if !handled || err != nil {
			t.Fatalf("%s: handled=%v %v", name, handled, err)
		}
		if got := hostRequestBudget(path, packet); got != c.want {
			t.Errorf("%s waits %s, want %s: %s", name, got, c.want, packet)
		}
	}
}
