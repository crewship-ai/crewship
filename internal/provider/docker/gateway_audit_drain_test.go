package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/mcpauditspool"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// D8: the MCP gateway audit spool lives on the crew container's tmpfs and the
// sidecar gets no SIGTERM on a container stop, so crewshipd reads the spool
// out of the running container before it stops or removes it.

const drainSpool = `{"rec":{"event_id":"e1","phase":"intent","workspace_id":"ws","agent_id":"a","mcp_server_id":"s","tool_name":"t"}}
{"ack":"e1/intent"}
{"rec":{"event_id":"e1","phase":"result","workspace_id":"ws","agent_id":"a","mcp_server_id":"s","tool_name":"t","status":"success"}}
`

type drainDaemon struct {
	t        *testing.T
	state    string // running | exited | paused
	exitCode int    // of the spool read
	stdout   string

	mu      sync.Mutex
	calls   []string
	execReq container.ExecCreateRequest
}

func (d *drainDaemon) handler(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	record := func(c string) {
		d.mu.Lock()
		d.calls = append(d.calls, c)
		d.mu.Unlock()
	}
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/rt/json"):
		record("inspect")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": "rt", "Name": "/crewship-team-gw-crew-1",
			"State": map[string]any{"Running": d.state == "running" || d.state == "paused", "Paused": d.state == "paused", "Status": d.state},
			"Config": map[string]any{"Labels": map[string]string{
				resourcelifecycle.InstanceLabel: "installation", crewCrewIDLabel: "crew-1", crewKindLabel: crewRuntimeKind,
			}},
			"Mounts": []any{},
		})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/rt/exec"):
		record("exec")
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		_ = json.Unmarshal(body, &d.execReq)
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Id":"x1"}`))
	case strings.HasSuffix(path, "/exec/x1/start"):
		frames := covStdcopyFrame(1, d.stdout)
		if d.exitCode != 0 {
			frames = covStdcopyFrame(2, "refused")
		}
		covHijackUpgrade(d.t, w, r, frames)
	case strings.HasSuffix(path, "/exec/x1/json"):
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Running": false, "ExitCode": d.exitCode, "ContainerID": "rt"})
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/rt/stop"):
		record("stop")
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasSuffix(path, "/containers/rt"):
		record("remove")
		w.WriteHeader(http.StatusNoContent)
	default:
		d.t.Errorf("unexpected request %s %s", r.Method, path)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}
}

func (d *drainDaemon) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.calls)
}

type drainSink struct {
	mu     sync.Mutex
	err    error
	crews  []string
	spools []string
	// order records the daemon calls already made when the sink ran.
	order []string
	d     *drainDaemon
}

func (s *drainSink) fn(_ context.Context, crewID string, spool []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.crews = append(s.crews, crewID)
	s.spools = append(s.spools, string(spool))
	s.order = s.d.seen()
	return s.err
}

func newDrainRig(t *testing.T, state string) (*Provider, *drainDaemon, *drainSink) {
	t.Helper()
	d := &drainDaemon{t: t, state: state, stdout: drainSpool}
	p := newCovProviderTCP(t, Config{InstanceID: "installation"}, d.handler)
	s := &drainSink{d: d}
	p.SetGatewayAuditSink(s.fn, "/tmp/test-sidecar-state")
	return p, d, s
}

// Records pending in the spool reach the sink, read as the sidecar UID, before
// the container is stopped; then the stop happens.
func TestStopCrewRuntime_DrainsGatewayAuditSpoolBeforeStop(t *testing.T) {
	p, d, s := newDrainRig(t, "running")
	if err := p.StopCrewRuntime(t.Context(), "rt"); err != nil {
		t.Fatalf("StopCrewRuntime: %v", err)
	}
	if len(s.spools) != 1 || s.spools[0] != drainSpool || s.crews[0] != "crew-1" {
		t.Fatalf("sink got crews=%v spools=%q, want the spool of crew-1 once", s.crews, s.spools)
	}
	if slices.Contains(s.order, "stop") {
		t.Fatalf("spool drained after the stop (daemon calls before drain: %v)", s.order)
	}
	if got := d.seen(); !slices.Equal(got, []string{"inspect", "exec", "stop"}) {
		t.Fatalf("daemon calls = %v, want inspect, exec, stop", got)
	}
	if d.execReq.User != sidecarExecUser {
		t.Fatalf("spool read as %q, want the sidecar UID %q (the agent UID cannot read it)", d.execReq.User, sidecarExecUser)
	}
	if !slices.Contains(d.execReq.Cmd, mcpauditspool.FileName("crew-1")) {
		t.Fatalf("spool read cmd %q does not name the crew's spool", d.execReq.Cmd)
	}
	script := strings.Join(d.execReq.Cmd, " ")
	if !strings.Contains(script, `[ -O "$f" ]`) || !strings.Contains(script, `[ ! -L "$f" ]`) {
		t.Fatalf("spool read does not verify the file is the sidecar's own: %q", script)
	}
	// Review finding 1: as the sidecar UID, nothing may resolve through the
	// container PATH, whose first entries the agent can write.
	// Nor may it inherit the container environment (HOME, loader variables):
	// the read runs under env -i (dockerutil.ConfineExec).
	if !slices.Equal(d.execReq.Cmd[:2], []string{"/usr/bin/env", "-i"}) || !slices.Contains(d.execReq.Cmd, "/bin/sh") ||
		!slices.Contains(d.execReq.Cmd, "PATH="+dockerutil.PrivilegedExecPath) || !strings.Contains(script, "exec /bin/cat -- ") {
		t.Fatalf("spool read resolves a program through PATH or keeps the container env: %q", d.execReq.Cmd)
	}
	if !slices.Equal(d.execReq.Env, dockerutil.PrivilegedExecWrapperEnv()) {
		t.Fatalf("spool read Env = %q, want the confined wrapper env", d.execReq.Env)
	}
}

// RemoveCrewRuntime (image refresh, admin reap) drains a running runtime too.
func TestRemoveCrewRuntime_DrainsGatewayAuditSpoolBeforeRemove(t *testing.T) {
	p, d, s := newDrainRig(t, "running")
	if err := p.RemoveCrewRuntime(t.Context(), "rt"); err != nil {
		t.Fatalf("RemoveCrewRuntime: %v", err)
	}
	if len(s.spools) != 1 || slices.Contains(s.order, "remove") {
		t.Fatalf("spool not drained before removal: sink calls %d, daemon calls before drain %v", len(s.spools), s.order)
	}
	if got := d.seen(); !slices.Equal(got, []string{"inspect", "exec", "remove"}) {
		t.Fatalf("daemon calls = %v", got)
	}
}

// When the drained records cannot be stored, a voluntary stop is refused: the
// runtime keeps running with its spool and the sidecar keeps delivering.
func TestStopCrewRuntime_RefusedWhileDrainedRecordsCannotBeStored(t *testing.T) {
	p, d, s := newDrainRig(t, "running")
	s.err = errors.New("database is locked")
	err := p.StopCrewRuntime(t.Context(), "rt")
	if !errors.Is(err, ErrGatewayAuditUndrained) {
		t.Fatalf("StopCrewRuntime err = %v, want ErrGatewayAuditUndrained", err)
	}
	if slices.Contains(d.seen(), "stop") {
		t.Fatal("runtime stopped although its audit records could not be stored")
	}
	if p.GatewayAuditDrainFailures() != 1 {
		t.Fatalf("drain failures = %d, want 1", p.GatewayAuditDrainFailures())
	}
	if err := p.RemoveCrewRuntime(t.Context(), "rt"); !errors.Is(err, ErrGatewayAuditUndrained) || slices.Contains(d.seen(), "remove") {
		t.Fatalf("RemoveCrewRuntime err = %v calls %v, want refusal without removal", err, d.seen())
	}
}

// Forced paths (crash-loop recovery, unfenced crew) still drain but never
// block: the stop proceeds and the failure is counted.
func TestForcedStop_DrainFailureDoesNotBlock(t *testing.T) {
	p, d, s := newDrainRig(t, "running")
	s.err = errors.New("database is locked")
	p.stopCrewContainer(t.Context(), covTeam(), "rt", errors.New("fence missing"))
	if len(s.spools) != 1 || !slices.Contains(d.seen(), "stop") {
		t.Fatalf("fence stop: sink calls %d, daemon calls %v, want drain then stop", len(s.spools), d.seen())
	}
	if p.GatewayAuditDrainFailures() != 1 {
		t.Fatalf("drain failures = %d, want 1", p.GatewayAuditDrainFailures())
	}
}

// A spool that cannot be read (here: not the sidecar's own file) is counted
// and logged, and the stop proceeds.
func TestStopCrewRuntime_UnreadableSpoolIsCountedAndStopProceeds(t *testing.T) {
	p, d, s := newDrainRig(t, "running")
	d.exitCode = 3
	if err := p.StopCrewRuntime(t.Context(), "rt"); err != nil {
		t.Fatalf("StopCrewRuntime: %v", err)
	}
	if len(s.spools) != 0 {
		t.Fatalf("sink called with an unverified spool: %q", s.spools)
	}
	if !slices.Contains(d.seen(), "stop") || p.GatewayAuditDrainFailures() != 1 {
		t.Fatalf("calls %v failures %d, want stop and one counted failure", d.seen(), p.GatewayAuditDrainFailures())
	}
}

// Review 2 finding 6: a spool past the drain limit still holds records. A
// voluntary stop is refused (the sidecar keeps delivering and compacting), a
// forced stop proceeds and counts it.
func TestStopCrewRuntime_OversizedSpoolRefusesVoluntaryStop(t *testing.T) {
	big := strings.Repeat(`{"rec":{"event_id":"e","phase":"intent"}}`+"\n", mcpauditspool.MaxSpoolBytes/40+1)
	p, d, s := newDrainRig(t, "running")
	d.stdout = big
	if err := p.StopCrewRuntime(t.Context(), "rt"); !errors.Is(err, ErrGatewayAuditUndrained) {
		t.Fatalf("StopCrewRuntime err = %v, want ErrGatewayAuditUndrained", err)
	}
	if slices.Contains(d.seen(), "stop") || len(s.spools) != 0 || p.GatewayAuditDrainFailures() != 1 {
		t.Fatalf("calls %v sink %d failures %d, want no stop, no partial store, one failure", d.seen(), len(s.spools), p.GatewayAuditDrainFailures())
	}

	p, d, _ = newDrainRig(t, "running")
	d.stdout = big
	p.stopCrewContainer(t.Context(), covTeam(), "rt", errors.New("fence missing"))
	if !slices.Contains(d.seen(), "stop") || p.GatewayAuditDrainFailures() != 1 {
		t.Fatalf("forced stop: calls %v failures %d, want stop and one counted failure", d.seen(), p.GatewayAuditDrainFailures())
	}
}

// An exited runtime has lost its tmpfs already: no exec, no sink call; a
// paused one cannot exec and is counted.
func TestStopCrewRuntime_NoDrainOnStoppedOrPausedRuntime(t *testing.T) {
	for _, state := range []string{"exited", "paused"} {
		t.Run(state, func(t *testing.T) {
			p, d, s := newDrainRig(t, state)
			if err := p.StopCrewRuntime(t.Context(), "rt"); err != nil {
				t.Fatalf("StopCrewRuntime: %v", err)
			}
			if slices.Contains(d.seen(), "exec") || len(s.spools) != 0 {
				t.Fatalf("calls %v sink %d, want no read", d.seen(), len(s.spools))
			}
			if want := int64(map[string]int{"exited": 0, "paused": 1}[state]); p.GatewayAuditDrainFailures() != want {
				t.Fatalf("drain failures = %d, want %d", p.GatewayAuditDrainFailures(), want)
			}
		})
	}
}

// Without a sink (tests, providers that never run the gateway) the stop path
// is unchanged: no inspect, no exec.
func TestStopCrewRuntime_NoSinkNoDrain(t *testing.T) {
	d := &drainDaemon{t: t, state: "running", stdout: drainSpool}
	p := newCovProviderTCP(t, Config{InstanceID: "installation"}, d.handler)
	if err := p.StopCrewRuntime(t.Context(), "rt"); err != nil {
		t.Fatal(err)
	}
	if got := d.seen(); !slices.Equal(got, []string{"stop"}) {
		t.Fatalf("calls = %v, want only stop", got)
	}
}
