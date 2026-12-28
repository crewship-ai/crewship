package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/ws"
)

// failingHostProvider fails, or is stopped, before the protected helper runs.
type failingHostProvider struct {
	*runAgentHostProvider
	prepare func() error
}

func (p *failingHostProvider) PrepareHostCapture(ctx context.Context, cfg provider.ExecConfig, dir string, args []string) (string, json.RawMessage, error) {
	if err := p.prepare(); err != nil {
		return "", nil, err
	}
	return p.runAgentHostProvider.PrepareHostCapture(ctx, cfg, dir, args)
}

func TestProtectedRunStoppedBeforeItsHelperNeverStarted(t *testing.T) {
	requireProtectedHostTestUID(t)
	for _, tc := range []struct {
		name string
		stop bool
	}{{"the preparation fails", false}, {"its chat is stopped meanwhile", true}} {
		t.Run(tc.name, func(t *testing.T) {
			state := openRunState(t, filepath.Join(t.TempDir(), "state.db"))
			chat, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			p := &failingHostProvider{runAgentHostProvider: &runAgentHostProvider{covContainer: covNewRunContainer(covRunOpts{})}}
			p.prepare = func() error {
				if tc.stop {
					return stop.Request()
				}
				return errors.New("no socket")
			}
			o := New(p, state, covQuietLogger())
			o.ipcToken = "fixture-key"
			o.SetHostOutputRoot(runAgentHostOutputRoot(t))
			req := covRunReq()
			err := o.RunAgent(chat, req, func(AgentEvent) {})
			if !NothingStarted(err) || errors.Is(err, ErrHostCaptureUnconfirmed) || errors.Is(err, ErrExecutionStopConfirmed) != tc.stop {
				t.Fatalf("the run ended with %v", err)
			}
			if _, held := o.detachedHoldRunID(req.AgentID); held {
				t.Fatal("the agent is held for a process that never was")
			}
			want := map[bool]string{false: "error", true: "cancelled"}[tc.stop]
			if run := storedRun(t, state, req.RunID); run.Status != want {
				t.Fatalf("status %s, want %s", run.Status, want)
			}
		})
	}
}

// namingStop stops the chat while the name of the helper's process is stored.
type namingStop struct {
	*bbolt.Provider
	stop func()
	done bool
}

func (s *namingStop) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	var run RunState
	if raw, err := s.Provider.Get(context.Background(), bucket, key); err == nil && !s.done && json.Unmarshal(raw, &run) == nil &&
		run.ExecID == "" && run.Output != nil && len(run.Output.Authority) > 0 {
		s.done = true
		s.stop()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Provider.Update(ctx, bucket, key, fn)
}

// The chat is stopped right after the helper was started. Without the name of its
// process nobody could stop it any more.
func TestProtectedRunStoppedWhileItsHelperStartsKeepsItsName(t *testing.T) {
	requireProtectedHostTestUID(t)
	inner := openRunState(t, filepath.Join(t.TempDir(), "state.db"))
	state := &namingStop{Provider: inner}
	stopPath := filepath.Join(t.TempDir(), "stop")
	p := &runAgentHostProvider{covContainer: covNewRunContainer(covRunOpts{}), stopPath: stopPath, providerStopReceipt: true}
	o := New(p, state, covQuietLogger())
	o.ipcToken = "fixture-key"
	o.SetHostOutputRoot(runAgentHostOutputRoot(t))
	chat, stop := ws.NewRunStop(t.Context())
	defer stop.End()
	state.stop = func() {
		if err := stop.Request(); err != nil {
			t.Error(err)
		}
	}
	req := covRunReq()
	named := ""
	req.OnExecStarted = func(id string) { named = id }
	err := o.RunAgent(chat, req, func(AgentEvent) {})
	if !state.done {
		t.Fatal("the chat was never stopped")
	}
	if run := storedRun(t, inner, req.RunID); run.ExecID != "host-heavy-exec" || named != "host-heavy-exec" {
		t.Fatalf("the process is out of reach: exec %q, told %q, %v", run.ExecID, named, err)
	}
	if !errors.Is(err, ErrExecutionStopConfirmed) {
		t.Fatalf("the stop did not end it: %v", err)
	}
}
