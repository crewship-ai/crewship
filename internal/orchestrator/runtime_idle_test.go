package orchestrator

import (
	"context"
	"errors"
	"github.com/crewship-ai/crewship/internal/provider"
	"io"
	"strings"
	"testing"
	"time"
)

const idleCensus = "30\n1001 1 0 docker-init\n1001 7 1 sleep\n1001 30 0 sh\n1002 12 0 crewship-sideca\n"

type idleProbeContainer struct {
	provider.ContainerProvider
	output  string
	running bool
	code    int
	err     error
}

func (c idleProbeContainer) Exec(context.Context, provider.ExecConfig) (*provider.ExecResult, error) {
	return &provider.ExecResult{ExecID: "probe", Reader: io.NopCloser(strings.NewReader(c.output))}, nil
}
func (c idleProbeContainer) ExecInspect(context.Context, string) (bool, int, error) {
	return c.running, c.code, c.err
}
func TestVerifyRuntimeIdlePreservesUnresolvedWork(t *testing.T) {
	for _, tc := range []struct {
		name, record, extra                string
		held, local, exposed, probeRunning bool
		code                               int
		wantErr                            bool
	}{
		{name: "idle"},
		{name: "sidecar_supervisor", extra: "1002 36 1 sh\n1002 37 36 sleep\n"},
		{name: "terminal", record: `{"status":"completed","container_id":"runtime"}`},
		{name: "failed_cli", record: `{"status":"error","container_id":"runtime"}`},
		{name: "other_runtime", record: `{"status":"running","container_id":"other"}`},
		{name: "recovered", record: `{"status":"running","container_id":"runtime"}`, wantErr: true},
		{name: "unknown", record: `{"status":"unknown","container_id":"runtime"}`, wantErr: true},
		{name: "unknown_location", record: `{"status":"running"}`, wantErr: true},
		{name: "unknown_location_same_crew", record: `{"status":"running","crew_id":"crew"}`, wantErr: true},
		// Another crew's run never executes in this crew's runtime, even when
		// its own container was never recorded.
		{name: "unknown_location_other_crew", record: `{"status":"running","crew_id":"other"}`},
		{name: "corrupt", record: `{`, wantErr: true},
		{name: "held", held: true, wantErr: true},
		{name: "local", local: true, wantErr: true},
		{name: "exposed", exposed: true, wantErr: true},
		{name: "detached", extra: "1001 40 1 tmux: server\n", wantErr: true},
		{name: "background", extra: "1001 40 1 python\n", wantErr: true},
		{name: "root_background", extra: "0 40 1 bash\n", wantErr: true},
		{name: "unfinished_probe", probeRunning: true, wantErr: true},
		{name: "failed_probe", code: 127, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newMemState()
			if tc.record != "" {
				_ = state.Set(t.Context(), "agent_runs", "run", []byte(tc.record))
			}
			o := New(idleProbeContainer{output: idleCensus + tc.extra + "crewship-idle-census-end\n", running: tc.probeRunning, code: tc.code}, state, quietLifecycleLogger())
			if tc.held {
				o.crews["crew"] = &crewState{containerID: "runtime", holds: 1}
			}
			if tc.local {
				o.agentRuns.Store("run", &agentRunControl{location: RunLocation{ContainerID: "runtime"}})
			}
			o.SetContainerBusyProbe(func(context.Context, string, string) bool { return tc.exposed })
			if err := o.VerifyRuntimeIdle(t.Context(), "crew", "runtime"); (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

// censusContainer answers one process census after another.
type censusContainer struct {
	provider.ContainerProvider
	answers []idleProbeContainer
	taken   int
	after   func()
}

func (c *censusContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.taken++
	return c.answers[c.taken-1].Exec(ctx, cfg)
}
func (c *censusContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if c.after != nil {
		c.after()
	}
	return c.answers[c.taken-1].ExecInspect(ctx, id)
}

// A process that ended while it was read says nothing about the runtime: the
// census is taken again at once, and never counts as idle on its own.
func TestVerifyRuntimeIdleRepeatsAnInconclusiveCensus(t *testing.T) {
	idle := idleProbeContainer{output: idleCensus + "crewship-idle-census-end\n"}
	vanished := idleProbeContainer{output: idleCensus, code: 1}
	busy := idleProbeContainer{output: idleCensus + "1001 40 1 python\ncrewship-idle-census-end\n"}
	for _, tc := range []struct {
		name    string
		answers []idleProbeContainer
		taken   int
		want    error
	}{
		{"idle at once", []idleProbeContainer{idle}, 1, nil},
		{"second is complete", []idleProbeContainer{vanished, idle}, 2, nil},
		{"third is complete", []idleProbeContainer{vanished, vanished, idle}, 3, nil},
		{"never complete", []idleProbeContainer{vanished, vanished, vanished, idle}, 3, provider.ErrRuntimeObservation},
		{"busy is an answer", []idleProbeContainer{busy, idle}, 1, provider.ErrRuntimeOccupied},
		{"busy the second time", []idleProbeContainer{vanished, busy, idle}, 2, provider.ErrRuntimeOccupied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &censusContainer{answers: tc.answers}
			err := New(c, newMemState(), quietLifecycleLogger()).VerifyRuntimeIdle(t.Context(), "crew", "runtime")
			if !errors.Is(err, tc.want) || (err == nil) != (tc.want == nil) || c.taken != tc.taken {
				t.Fatalf("err=%v after %d censuses, want %v after %d", err, c.taken, tc.want, tc.taken)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	c := &censusContainer{answers: []idleProbeContainer{vanished, idle}, after: cancel}
	if err := New(c, newMemState(), quietLifecycleLogger()).VerifyRuntimeIdle(ctx, "crew", "runtime"); err == nil || c.taken != 1 {
		t.Fatalf("err=%v after %d censuses of a cancelled check", err, c.taken)
	}
}

func TestVerifyRuntimeIdleUnknownStateFailsClosed(t *testing.T) {
	o := New(idleProbeContainer{output: idleCensus + "crewship-idle-census-end\n"}, stopReviewState{list: func(context.Context) (map[string][]byte, error) { return nil, errors.New("offline") }}, quietLifecycleLogger())
	if err := o.VerifyRuntimeIdle(t.Context(), "crew", "runtime"); err == nil {
		t.Fatal("state failure permitted replacement")
	}
}
func TestVerifyCrewPruneIdleProtectsUnfinishedStateWithoutRuntime(t *testing.T) {
	for _, tc := range []struct {
		name, record string
		want         error
	}{
		{name: "terminal", record: `{"status":"completed","crew_id":"crew"}`},
		{name: "unrelated", record: `{"status":"running","crew_id":"other"}`},
		{name: "no container yet", record: `{"status":"running","crew_id":"crew"}`, want: provider.ErrRuntimeOccupied},
		{name: "old container gone", record: `{"status":"running","crew_id":"crew","container_id":"past"}`, want: provider.ErrRuntimeOccupied},
		{name: "unknown owner", record: `{"status":"running","container_id":"past"}`, want: provider.ErrRuntimeObservation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newMemState()
			if err := state.Set(t.Context(), "agent_runs", "run", []byte(tc.record)); err != nil {
				t.Fatal(err)
			}
			o := New(idleProbeContainer{}, state, quietLifecycleLogger())
			if err := o.VerifyCrewPruneIdle(t.Context(), []string{"crew", "second"}); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestIdleProcessTreeRejectsIncompleteAndUnknownBaselines(t *testing.T) {
	if err := idleProcessTree(idleCensus); err == nil {
		t.Fatal("truncated census accepted without completion marker")
	}
	for _, data := range []string{"", "30\n", "30\n1001 30 0 sh\n", strings.Replace(idleCensus, "1001 30 0 sh\n", "", 1), strings.Replace(idleCensus, "1 0 docker-init", "1 0 custom-init", 1), idleCensus + "1001 7 1 sleep\n"} {
		if err := idleProcessTree(data + "crewship-idle-census-end\n"); err == nil {
			t.Fatalf("accepted incomplete census %q", data)
		}
	}
}

type idleStopContainer struct {
	provider.ContainerProvider
	calls   int
	stopped bool
	err     error
}

func (c *idleStopContainer) StopUnusedCrewRuntime(context.Context, string, string) (bool, error) {
	c.calls++
	return c.stopped, c.err
}
func TestTTLUsesManagedAdmissionAndRetainsDeferredCandidate(t *testing.T) {
	for _, stop := range []bool{false, true} {
		c := &idleStopContainer{stopped: stop}
		o := New(c, newMemState(), quietLifecycleLogger())
		o.crews["crew"] = &crewState{containerID: "runtime", ttl: time.Hour, lastActivity: time.Now().Add(-2 * time.Hour)}
		o.checkTTLs(t.Context())
		if c.calls != 1 {
			t.Fatal("managed stop was bypassed")
		}
		_, known := o.CrewActivity("crew")
		if known == stop {
			t.Fatalf("candidate known=%v stopped=%v", known, stop)
		}
	}
}

func TestPodmanInitCensus(t *testing.T) {
	baseline := strings.Replace(idleCensus, "docker-init", "podman-init", 1)
	for _, tc := range []struct {
		extra string
		busy  bool
	}{{"", false}, {"1001 40 1 podman-init\n", true}} {
		if err := idleProcessTree(baseline + tc.extra + "crewship-idle-census-end\n"); (err != nil) != tc.busy {
			t.Errorf("extra %q: %v", tc.extra, err)
		}
	}
}
