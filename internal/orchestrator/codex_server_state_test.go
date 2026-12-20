package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// Inject the failure at the durable boundary, after admission has resolved
// the real run identity. Failing audit or policy instead misses this path.
type refusingCodexState struct {
	*lockedMemState
	err      error
	attempts int
}

func (s *refusingCodexState) Set(ctx context.Context, bucket, key string, value []byte) error {
	if bucket == "agent_runs" {
		var run RunState
		if err := json.Unmarshal(value, &run); err != nil {
			return err
		}
		if run.ManagedLaunch != nil && run.ManagedLaunch.OuterSandbox && key == "outer-state-failure" {
			s.attempts++
			return s.err
		}
	}
	return s.lockedMemState.Set(ctx, bucket, key, value)
}

func TestCodexServerRefusesLaunchWithoutDurableIdentity(t *testing.T) {
	state := &refusingCodexState{lockedMemState: newLockedMemState(), err: errors.New("fixture write refused")}
	c := &codexOuterContainer{}
	o := New(c, state, slog.New(slog.NewTextHandler(io.Discard, nil)))
	o.SetAuditLog(&codexOuterAudit{})
	o.SetCodexSandboxPolicyResolver(func(context.Context, string, string) (CodexSandboxPolicy, error) {
		return CodexSandboxPolicy{Enabled: true, Launch: launchDescriptor()}, nil
	})
	use := provider.NewRuntimeUse("outer-crew", "c1", func() {})
	defer use.Release()
	req := AgentRunRequest{
		RuntimeUse: use, WorkspaceID: "ws", CrewID: "outer-crew", ContainerID: "c1",
		AgentID: "agent", AgentSlug: "fixture", RunID: "outer-state-failure",
		CLIAdapter: "CODEX_CLI", ToolProfile: "CODING", UserMessage: "offline", TimeoutSecs: 2,
	}
	err := o.RunAgent(context.Background(), req, nil)
	if !errors.Is(err, state.err) || state.attempts != 1 || c.outerChecks == 0 || len(c.commands) != 0 {
		t.Fatalf("error %v, writes %d, attestations %d, commands %d", err, state.attempts, c.outerChecks, len(c.commands))
	}
}
