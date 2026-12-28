package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
)

// slowEndContainer is a runtime that takes its time to end the agent.
type slowEndContainer struct {
	*lateContainer
	release    chan struct{}
	unreadable atomic.Bool
}

func (c *slowEndContainer) EndExec(context.Context, string, string) error {
	c.calls.Add(1)
	<-c.release
	c.gone.Store(true)
	return nil
}

func (c *slowEndContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if s := covScript(cfg); c.unreadable.Load() && c.gone.Load() && !isStopProbe(s) && strings.Contains(s, "crewship_tree()") {
		return covResult("look", "DIRECT\nUNKNOWN"), nil
	}
	return c.lateContainer.Exec(ctx, cfg)
}

func startRefusedRun(t *testing.T, c provider.ContainerProvider, state *memState, runID string) (*Orchestrator, AgentRunRequest, chan error) {
	t.Helper()
	o := New(c, state, covQuietLogger())
	o.detachedPollInterval = 10 * time.Millisecond
	req := covRunReq()
	req.RunID, req.CLIAdapter = runID, "CLAUDE_CODE"
	started, ended := make(chan struct{}), make(chan error, 1)
	req.OnExecStarted = func(string) { close(started) }
	go func() { ended <- o.RunAgent(context.Background(), req, nil) }()
	<-started
	return o, req, ended
}

// The page's own time is up while the runtime is still ending the agent: nobody
// can say then that the agent goes on working.
func TestAgentStopIsUnconfirmedWhileTheRuntimeEndsTheAgent(t *testing.T) {
	c := &slowEndContainer{lateContainer: &lateContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})}, release: make(chan struct{})}
	state := newMemState()
	o, req, ended := startRefusedRun(t, c, state, "page-slow")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := o.StopAgentOutcome(ctx, req.AgentID)
	if c.calls.Load() != 1 {
		t.Fatalf("the runtime was asked %d times", c.calls.Load())
	}
	if !errors.Is(err, ErrStopNotConfirmed) || errors.Is(err, ErrStopRefused) {
		t.Fatalf("answered %v", err)
	}
	// A restart now has to know that a person asked and the runtime was told.
	if r := covRunState(t, state, req.RunID).StopRequest; r == nil || r.Origin != "agent_stop" || !r.Ending || r.State != "" {
		t.Fatalf("recorded %+v", r)
	}
	close(c.release)
	<-ended
	if got := covRunStatus(t, state, req.RunID); got != "cancelled" {
		t.Fatalf("recorded %s", got)
	}
}

// The runtime ended the agent, the look after it could not be read in time. The
// page and the record of the run have to say the same.
func TestLateProofOfARuntimeEndIsRecordedAsStopped(t *testing.T) {
	c := &slowEndContainer{lateContainer: &lateContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})}, release: make(chan struct{})}
	c.unreadable.Store(true)
	close(c.release)
	state := newMemState()
	o, req, ended := startRefusedRun(t, c, state, "late-proof")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if out, err := o.StopAgentOutcome(ctx, req.AgentID); err != nil || out != AgentStopStopped {
		t.Fatalf("the page says %q, %v", out, err)
	}
	<-ended
	c.unreadable.Store(false)
	for deadline := time.Now().Add(3 * time.Second); covRunStatus(t, state, req.RunID) == "running" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if got := covRunStatus(t, state, req.RunID); got != "cancelled" {
		t.Fatalf("the page says stopped, the record %s", got)
	}
}

// Deleting an agent whose container refuses signals ends it all the same.
func TestDeletedAgentIsEndedThroughTheRuntime(t *testing.T) {
	c := &lateContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})}
	c.works.Store(true)
	state := newMemState()
	o, req, ended := startRefusedRun(t, c, state, "deleted-refused")
	lookup := func(context.Context, string) (bool, string, error) { return true, req.AgentSlug, nil }
	if res := o.StopDeletedAgentRuns(t.Context(), req.AgentID, lookup); res.Pending != 1 || res.Stopped != 0 {
		t.Fatalf("first pass %+v", res)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		c.gone.Store(true)
		t.Fatalf("the deleted agent works on; the runtime was asked %d times", c.calls.Load())
	}
	if n, got := c.calls.Load(), covRunStatus(t, state, req.RunID); n != 1 || got != "cancelled" {
		t.Fatalf("asked %d times, recorded %s", n, got)
	}
	if res := o.StopDeletedAgentRuns(t.Context(), req.AgentID, lookup); res.Pending != 0 || len(res.Errors) != 0 {
		t.Fatalf("second pass %+v", res)
	}
}

// Deleted or not, an agent no signal had reached finished its own work.
func TestDeletedAgentThatHadEndedIsNotRecordedAsStopped(t *testing.T) {
	for answer, want := range map[string][2]string{"DIRECT\nABSENT": {"error", DetachedConfirmedGoneOrigin}, "DIRECT\nSENT\nABSENT": {"cancelled", "agent_stop"}} {
		state := newMemState()
		o := New(&mockContainer{execFn: func(provider.ExecConfig) (*provider.ExecResult, error) { return covResult("stop", answer), nil }}, state, covQuietLogger())
		raw, _ := json.Marshal(RunState{ID: "deleted-ended", AgentID: "a1", AgentSlug: "eva", ContainerID: "c", Status: "running"})
		if err := state.Set(t.Context(), "agent_runs", "deleted-ended", raw); err != nil {
			t.Fatal(err)
		}
		res := o.StopDeletedAgentRuns(t.Context(), "a1", func(context.Context, string) (bool, string, error) { return true, "eva", nil })
		run := covRunState(t, state, "deleted-ended")
		if res.Stopped != 1 || run.Status != want[0] || run.StopOrigin != want[1] || !run.StopJournalPending {
			t.Errorf("%q: %+v, recorded %s by %q", answer, res, run.Status, run.StopOrigin)
		}
	}
}

// An uncertain answer takes nothing back, and what it saw is not lost.
func TestUncertainStopAnswerKeepsWhatItSaw(t *testing.T) {
	o := New(&mockContainer{}, newMemState(), covQuietLogger())
	o.rememberRunTree("since", "TREE @12345\nTREE 10:100\nDIRECT\nUNKNOWN")
	o.rememberRunTree("since", "TREE 12:120\nDIRECT\nUNKNOWN")
	if got := strings.Join(o.knownRunTree("since"), " "); got != "@12345 10:100 12:120" {
		t.Fatalf("remembered %q", got)
	}
}

// A process may put a line feed into its name. It is read all the same, and a
// table that still makes no sense never reads as an end.
func TestRunTreeReadsNamesWithLineFeeds(t *testing.T) {
	base := sessionLine("1", "init", "S", "0", "1", "1", "1") + sessionLine("50", "sh", "S", "0", "50", "50", "900")
	for name, tc := range map[string]struct{ line, want string }{
		"plain":              {sessionLine("20", "ab", "S", "1", "10", "10", "200"), "20:200:group"},
		"line feed":          {sessionLine("20", "a\nb", "S", "1", "10", "10", "200"), "20:200:group"},
		"looks like another": {sessionLine("20", "a\n30 (x) S 1", "S", "1", "10", "10", "200"), "20:200:group"},
		"cut off":            {"20 (ab) S 1 10\n", "UNREADABLE"},
		"no process":         {"garbage\n", "UNREADABLE"},
	} {
		for _, table := range []string{base + tc.line, tc.line + base} {
			cmd := exec.Command("awk", "-v", "self=50", "-v", "root=10", "-v", "stamp=100", "-v", "want=20:200", "-v", "since=", runTreeAwk)
			cmd.Stdin = strings.NewReader(table)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), tc.want) {
				t.Errorf("%s: %q %v, want %s", name, out, err, tc.want)
			}
		}
	}
}

// The trace of a person's stop is there before the first signal.
func TestStopRequestIsRecordedBeforeTheFirstSignal(t *testing.T) {
	c := &lateContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})}
	state := newMemState()
	var atSignal atomic.Pointer[RunState]
	probe := &observedStops{lateContainer: c, seen: func() {
		run := covRunState(t, state, "recorded-first")
		atSignal.CompareAndSwap(nil, &run)
	}}
	o, req, ended := startRefusedRun(t, probe, state, "recorded-first")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := o.StopAgentOutcome(ctx, req.AgentID)
	if !errors.Is(err, ErrStopRefused) {
		t.Fatal(err)
	}
	<-ended
	if run := atSignal.Load(); run == nil || !run.StopUnderWay() {
		t.Fatalf("at the first signal the record says %+v", run)
	}
	// It failed, and a restart has to know that too.
	run := covRunState(t, state, req.RunID)
	if run.StopRequest == nil || run.StopRequest.State == "" || RecoveredEnd(run).StopOrigin != DetachedConfirmedGoneOrigin {
		t.Fatalf("recorded %+v", run.StopRequest)
	}
	c.gone.Store(true)
}

type observedStops struct {
	*lateContainer
	seen func()
}

func (c *observedStops) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if isStopProbe(covScript(cfg)) {
		c.seen()
	}
	return c.lateContainer.Exec(ctx, cfg)
}

func covRunState(t *testing.T, state *memState, runID string) (run RunState) {
	t.Helper()
	raw, err := state.Get(context.Background(), "agent_runs", runID)
	if err != nil || json.Unmarshal(raw, &run) != nil {
		t.Fatalf("read %s: %s %v", runID, raw, err)
	}
	return run
}

// The agent has ended, a routine it had started has not, and the page's time is
// nearly up: the agent is stopped, and the routine is told.
func TestAgentStopDoesNotFailOverARoutine(t *testing.T) {
	c := &slowEndContainer{lateContainer: &lateContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n"})}, release: make(chan struct{})}
	o, req, ended := startRefusedRun(t, c, newMemState(), "page-routine")
	time.AfterFunc(time.Second, func() { close(c.release) })
	finished := o.FollowStop(req.RunID)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	out, err := o.StopAgentOutcome(ctx, req.AgentID)
	if out != AgentStopCommandMayFinish || err != nil || ctx.Err() != nil {
		t.Fatalf("answered %q, %v", out, err)
	}
	finished(false)
	<-ended
}

// A run may outlive the time its entry is kept for. Its routines still count.
func TestOldRunKeepsItsRoutines(t *testing.T) {
	o := New(&mockContainer{}, newMemState(), covQuietLogger())
	asked := o.RunStopRequested("old")
	finished := o.FollowStop("old")
	o.stopRequests.mu.Lock()
	o.stopRequests.runs["old"].since = time.Now().Add(-stopRequestKept - time.Second)
	o.stopRequests.mu.Unlock()
	o.RunStopRequested("another")
	o.stopRequests.request("old")
	select {
	case <-asked:
	default:
		t.Fatal("the routine is not told")
	}
	finished(true)
	if !o.StopLeftCommands("old") {
		t.Fatal("reported as fully stopped")
	}
}

// Only a reader that says so hands over to the evidence after it. A guard that
// was killed proves nothing, and that evidence knows nothing of a direct run.
func TestKilledGuardProvesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := exec.Command("sh", "-c", "echo 10 100 > "+dir+"/pid").Run(); err != nil {
		t.Fatal(err)
	}
	probe := runPaneStopProbe(dir+"/pid", "/home/run", noStopSignal, nil)
	for code, wantNext := range map[string]bool{"$crewship_end": true, "0": false, "137": false, "143": false} {
		script := strings.Replace(probe, " return $crewship_end\n", " return "+code+"\n", 1)
		if code != "$crewship_end" && script == probe {
			t.Fatal("the guard's answer is not where this test looks")
		}
		gone := "kill() { echo 'No such process' >&2; return 1; }\ncat() { echo '1 (init) S 0 1 1" + strings.Repeat(" 0", 15) + " 10 0 0'; echo \"$$ (sh) S 0 $$ $$" + strings.Repeat(" 0", 15) + " 500 0 0\"; }\n"
		out, err := exec.Command("sh", "-c", gone+script+"echo NEXT").CombinedOutput()
		if err != nil || strings.Contains(string(out), "NEXT") != wantNext {
			t.Errorf("guard %s: %q %v", code, out, err)
		}
	}
}
