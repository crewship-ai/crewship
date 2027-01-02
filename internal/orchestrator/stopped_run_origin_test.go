package orchestrator

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

type stoppedRunKey struct{}

type stoppedRunJournal struct{ seen map[string]bool }

func (j *stoppedRunJournal) Emit(ctx context.Context, e JournalEntry) (string, error) {
	_, bounded := ctx.Deadline()
	j.seen[e.Type] = ctx.Err() == nil && bounded && ctx.Value(stoppedRunKey{}) == "origin"
	return "id", nil
}

// What a stopped run said is still recorded, with what its context says about
// the run and within a limit of its own.
func TestStoppedRunRecordsItsReplyWithTheRunContext(t *testing.T) {
	ctx, stop := context.WithCancelCause(context.WithValue(t.Context(), stoppedRunKey{}, "origin"))
	defer stop(nil)
	c := &stopWhileInspectingContainer{
		covContainer: covNewRunContainer(covRunOpts{stream: `{"type":"stream_event","event":{"type":"delta","delta":{"type":"text_delta","text":"partial reply"}}}` + "\n", tmuxStopOut: "ABSENT"}),
		stop:         stop,
	}
	j := &stoppedRunJournal{seen: map[string]bool{}}
	o := New(c, newMemState(), covQuietLogger())
	o.SetJournal(j)
	req := covRunReq()
	// The stop arrives with the reply, before the run is over.
	_ = o.RunAgent(ctx, req, func(AgentEvent) { stop(nil) })
	if kept, recorded := j.seen["chat.agent_response"]; !recorded || !kept {
		t.Errorf("reply: recorded %v, with the run's context and a limit %v", recorded, kept)
	}

	j.seen = map[string]bool{}
	_, _ = o.streamOutput(ctx, &provider.ExecResult{Reader: io.NopCloser(strings.NewReader("partial\n"))}, AgentRunRequest{AgentID: "a", ChatID: "c", CLIAdapter: "PLAIN"}, nil, nil)
	if kept, recorded := j.seen["exec.output_chunk"]; !recorded || !kept {
		t.Errorf("output: recorded %v, with the run's context and a limit %v", recorded, kept)
	}
}
