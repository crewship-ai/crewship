package orchestrator

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/crewship-ai/crewship/internal/provider"
)

// An agent whose output was lost works on until it ends or reaches its own
// limit. It was stopped after half an hour, however long its limit was, and at
// once when the runtime had lost the record of its exec as well.
func TestRunWithoutItsOutputGoesOnUntilItsOwnLimit(t *testing.T) {
	const limit = 2 * time.Hour
	lost := fmt.Errorf("exec inspect: %w", cerrdefs.ErrNotFound)
	for _, tc := range []struct {
		name       string
		ends       time.Duration // when the process ends by itself
		recordLost bool
		unanswered bool // for a while nobody can say whether the process lives
		status     string
		took       time.Duration
		check      func(error) bool
	}{
		{name: "it ends by itself", ends: 45 * time.Minute, status: "completed", took: 45 * time.Minute,
			check: func(err error) bool { return err == nil }},
		{name: "it reaches its limit", ends: 24 * time.Hour, status: "error", took: limit, check: isAgentLimit},
		{name: "its record is lost and it ends by itself", ends: 45 * time.Minute, recordLost: true, status: "error", took: 45 * time.Minute,
			check: func(err error) bool { return errors.Is(err, cerrdefs.ErrNotFound) }}, // the exit code went with the record
		{name: "its record is lost and it is out of reach for a while", ends: 45 * time.Minute, recordLost: true, unanswered: true, status: "error", took: 45 * time.Minute,
			check: func(err error) bool { return errors.Is(err, cerrdefs.ErrNotFound) }},
		{name: "its record is lost and it reaches its limit", ends: 24 * time.Hour, recordLost: true, status: "error", took: limit, check: isAgentLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var stopped atomic.Bool
				var stops atomic.Int32
				alive := func() bool { return !stopped.Load() && time.Since(start) < tc.ends }
				c := covNewRunContainer(covRunOpts{stream: "{}\n"})
				others := c.inspect
				c.inspect = func(id string) (bool, int, error) {
					switch {
					case id == "probe":
						return false, 0, nil
					case id != "agent-exec":
						return others(id)
					case tc.recordLost:
						return false, 0, lost
					case stopped.Load():
						return false, 143, nil
					}
					return alive(), 0, nil
				}
				route := c.route
				c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
					script := covScript(cfg)
					stop := isStopProbe(script)
					if !stop && !strings.Contains(script, "NOTMUX") {
						return route(cfg)
					}
					if since := time.Since(start); tc.unanswered && since > 10*time.Minute && since < 20*time.Minute {
						return nil, errors.New("the container runtime does not answer")
					}
					if stop {
						stops.Add(1)
						stopped.Store(true)
						return covResult("probe", "SENT\nABSENT"), nil
					}
					if alive() {
						return covResult("probe", "PRESENT"), nil
					}
					return covResult("probe", "ABSENT"), nil
				}
				var logs bytes.Buffer
				state := newMemState()
				o := New(c, state, slog.New(slog.NewTextHandler(&logs, nil)))
				req := covRunReq()
				req.TimeoutSecs = int(limit / time.Second)
				err := o.RunAgent(t.Context(), req, nil)
				if took := time.Since(start); took < tc.took || took > tc.took+time.Minute || !tc.check(err) {
					t.Fatalf("after %s: %v\n%s", took, err, logs.String())
				}
				if want := tc.took == limit; stops.Load() > 0 != want {
					t.Fatalf("stopped %d times, want a stop: %v", stops.Load(), want)
				}
				if got := covRunStatus(t, state, req.RunID); got != tc.status {
					t.Fatalf("run status %s, want %s", got, tc.status)
				}
				if said := logs.String(); strings.Contains(said, "monitoring budget") || strings.Count(said, "record is lost") != map[bool]int{true: 1}[tc.recordLost] {
					t.Fatalf("log: %s", said)
				}
				if _, held := o.detachedHoldRunID(req.AgentID); held {
					t.Fatal("the agent is still reserved")
				}
			})
		})
	}
}

func isAgentLimit(err error) bool {
	var limit *RunOutputError
	return errors.As(err, &limit) && limit.Reason == RunOutputDeadline && limit.DeadlineSource == RunDeadlineAgent && !limit.FinishedAt.IsZero()
}
