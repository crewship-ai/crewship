package orchestrator

import (
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// A crew too busy to be replaced keeps the binary its container was created
// with. Starting its sidecar again has to say so too.
func TestSettleSidecarReportsAnOldBinaryItStarted(t *testing.T) {
	for _, tc := range []struct{ name, runs, wants, report string }{
		{"old", "old-hash", "new-hash", "old-hash"},
		{"current", "new-hash", "new-hash", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := false
			c := &covContainer{expectedHash: tc.wants}
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if !strings.Contains(strings.Join(cfg.Cmd, " "), "127.0.0.1:9119/health") {
					started = started || cfg.Stdin != nil
					return nil, nil
				}
				if !started {
					return covResult("health", ""), nil
				}
				return covResult("health", `{"status":"ok","network_mode":"free","sidecar_hash":"`+tc.runs+`"}`), nil
			}
			o := &Orchestrator{container: c, logger: covQuietLogger(), sidecarEnabled: true}
			reported := ""
			ok, err := o.settleSidecar(t.Context(), sidecarSettleSpec{containerID: "ctr", desiredMode: "free",
				networkPolicy: &SidecarNetworkPolicy{Mode: "free"}, onStale: func(hash string) { reported = hash }})
			if err != nil || !ok {
				t.Fatalf("started=%v err=%v", ok, err)
			}
			if reported != tc.report {
				t.Errorf("reported %q, want %q", reported, tc.report)
			}
		})
	}
}

// A routine's script has no agent and no run of its own. One that outlived the
// server still keeps its container.
func TestAScriptWithoutAnAgentKeepsItsContainer(t *testing.T) {
	idle := "50\n1001 50 1 sh\n0 1 0 tini\n1001 7 1 sleep\n1002 20 1 crewship-sideca\n"
	const end = "crewship-idle-census-end\n"
	if err := idleProcessTree(idle + end); err != nil {
		t.Fatalf("idle container: %v", err)
	}
	for _, script := range []string{"1001 60 1 setsid\n", "1001 61 1 node\n", "1001 62 1 sh\n"} {
		if err := idleProcessTree(idle + script + end); !errors.Is(err, provider.ErrRuntimeOccupied) {
			t.Errorf("%q: %v", script, err)
		}
	}
}
