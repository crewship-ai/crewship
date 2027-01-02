package orchestrator

import (
	"context"
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// Docker and newer crun start the agent in a session of its own, and nothing
// may come between them and its command. Only where the probe found otherwise
// does the sidecar start it, with the same arguments and environment.
func TestCapturedAgentStartsThroughTheSidecarOnlyWhereItLacksASession(t *testing.T) {
	command, env := []string{"claude", "--print", "two words"}, []string{"TOKEN=value"}
	for _, tc := range []struct {
		name    string
		capture provider.HostCapture
		want    []string
	}{
		{"leads its session", provider.HostCapture{Qualified: true}, command},
		{"no session of its own", provider.HostCapture{Qualified: true, StartSession: true},
			[]string{"/usr/local/bin/crewship-sidecar", "--start-in-session-v1", "claude", "--print", "two words"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &Orchestrator{container: &hostSessionProvider{capture: tc.capture}}
			req := AgentRunRequest{RunID: "run-1", ContainerID: "c1", CLIAdapter: "CLAUDE_CODE", HostOutputDir: "/trusted/output"}
			if err := o.qualifyHostOutput(t.Context(), &req); err != nil || req.HostOutputDir == "" {
				t.Fatalf("capture refused: %v", err)
			}
			cfg, err := o.buildExecCommand(t.Context(), req, slices.Clone(command), env, "/workspace")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.Cmd, tc.want) || !slices.Equal(cfg.Env, env) || cfg.User != "1001:1001" || cfg.WorkingDir != "/workspace" {
				t.Fatalf("got %+v, want %q", cfg, tc.want)
			}
		})
	}
}

type hostSessionProvider struct {
	provider.ContainerProvider
	capture provider.HostCapture
}

func (p *hostSessionProvider) QualifyHostCapture(context.Context, string) (provider.HostCapture, error) {
	return p.capture, nil
}
