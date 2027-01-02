package orchestrator

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The recorded end is the limit the run itself got, counted from the moment its
// process is about to start; a failed write does not stop the run.
func TestRunAgentRecordsItsEndBeforeTheProcessStarts(t *testing.T) {
	for name, tc := range map[string]struct {
		seconds int
		want    time.Duration
		fail    error
	}{
		"a step's own limit": {seconds: 7200, want: 2 * time.Hour},
		"no limit":           {},
		"a failed write":     {seconds: 60, want: time.Minute, fail: errors.New("busy")},
	} {
		t.Run(name, func(t *testing.T) {
			o := New(covNewRunContainer(covRunOpts{}), newMemState(), covQuietLogger())
			req := covRunReq()
			req.TimeoutSecs = tc.seconds
			var got []RunEnd
			started := false
			req.OnExecStarted = func(string) { started = true }
			o.SetRunEndRecorder(func(_ context.Context, end RunEnd) error {
				if started {
					t.Error("recorded after the process started")
				}
				got = append(got, end)
				return tc.fail
			})
			before := time.Now()
			if err := o.RunAgent(t.Context(), req, nil); err != nil {
				t.Fatal(err)
			}
			after := time.Now()
			if !started || len(got) != 1 || got[0].RunID != req.RunID || got[0].AgentID != req.AgentID || got[0].WorkspaceID != req.WorkspaceID {
				t.Fatalf("started %v, recorded %+v", started, got)
			}
			if tc.seconds == 0 {
				if !got[0].EndsAt.Equal(NoRunEnd) {
					t.Fatalf("a run without a limit ends at %s", got[0].EndsAt)
				}
				return
			}
			if got[0].EndsAt.Before(before.Add(tc.want)) || got[0].EndsAt.After(after.Add(tc.want)) {
				t.Fatalf("ends in %s, want %s", got[0].EndsAt.Sub(before), tc.want)
			}
		})
	}
}
