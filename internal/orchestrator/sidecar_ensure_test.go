package orchestrator

// EnsureCrewSidecar is the crew-level door onto settleSidecar — the entry point
// a routine `script` step uses, because it has a crew and no agent. These tests
// pin the three things that make it safe to have a second door at all:
//
//   - it brings a sidecar up on a container no agent run has ever warmed
//     (the bug: script steps carry SidecarProxyEnv and had nothing to talk to);
//   - it boots that sidecar with the CREW's real egress policy, never an empty
//     or defaulted one, which would trade a loud failure for an open fence;
//   - it REUSES a healthy sidecar rather than restarting it, including one an
//     agent run started with a fuller configuration — and conversely, the agent
//     path replaces the thin crew-only sidecar instead of inheriting it.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/managedipc"
	"github.com/crewship-ai/crewship/internal/provider"
)

// ensureCrewOrch builds a bare orchestrator over a scripted container whose
// /health probe answers with `health` ("" = nothing listening on 9119).
func ensureCrewOrch(health string) (*Orchestrator, *covContainer) {
	c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if strings.Contains(strings.Join(cfg.Cmd, " "), "127.0.0.1:9119/health") {
			return covResult("health", health), nil
		}
		return nil, nil
	}}
	return &Orchestrator{container: c, logger: covQuietLogger(), sidecarEnabled: true}, c
}

func sidecarWasLaunched(scripts []string) (string, bool) {
	for _, s := range scripts {
		if covSidecarInputRE.MatchString(s) {
			return s, true
		}
	}
	return "", false
}

func TestEnsureCrewSidecar(t *testing.T) {
	freeHealth := `{"status":"ok","network_mode":"free"}`
	restrictedHealth := `{"status":"ok","network_mode":"restricted","domains_hash":"` +
		DomainsHash([]string{"api.github.com"}) + `"}`

	tests := []struct {
		name string
		spec CrewSidecarSpec
		// health is the running sidecar's /health body; "" is a cold container.
		health string
		// sidecarEnabled mirrors CREWSHIP_SIDECAR_ENABLED.
		sidecarEnabled bool
		wantErr        string
		wantStart      bool
		wantMode       string
		wantDomains    []string
	}{
		{
			name:           "cold crew, free mode — starts",
			spec:           CrewSidecarSpec{CrewID: "crew_1", ContainerID: "ctr_1", NetworkMode: "free"},
			sidecarEnabled: true,
			wantStart:      true,
			wantMode:       "free",
		},
		{
			name:           "empty network mode defaults to free, exactly like the agent path",
			spec:           CrewSidecarSpec{CrewID: "crew_1", ContainerID: "ctr_1"},
			sidecarEnabled: true,
			wantStart:      true,
			wantMode:       "free",
		},
		{
			name: "cold crew, restricted mode — the crew's allowlist reaches the sidecar",
			spec: CrewSidecarSpec{
				CrewID: "crew_1", ContainerID: "ctr_1",
				NetworkMode: "restricted", AllowedDomains: []string{"api.github.com"},
			},
			sidecarEnabled: true,
			wantStart:      true,
			wantMode:       "restricted",
			wantDomains:    []string{"api.github.com"},
		},
		{
			name:           "healthy free-mode sidecar is reused",
			spec:           CrewSidecarSpec{CrewID: "crew_1", ContainerID: "ctr_1", NetworkMode: "free"},
			health:         freeHealth,
			sidecarEnabled: true,
			wantStart:      false,
		},
		{
			name: "healthy restricted sidecar on the same allowlist is reused",
			spec: CrewSidecarSpec{
				CrewID: "crew_1", ContainerID: "ctr_1",
				NetworkMode: "restricted", AllowedDomains: []string{"api.github.com"},
			},
			health:         restrictedHealth,
			sidecarEnabled: true,
			wantStart:      false,
		},
		{
			name: "a sidecar still on the old policy is replaced",
			spec: CrewSidecarSpec{
				CrewID: "crew_1", ContainerID: "ctr_1",
				NetworkMode: "restricted", AllowedDomains: []string{"api.github.com"},
			},
			health:         freeHealth,
			sidecarEnabled: true,
			wantStart:      true,
			wantMode:       "restricted",
			wantDomains:    []string{"api.github.com"},
		},
		{
			name: "an unknown network mode is refused, never silently treated as free",
			spec: CrewSidecarSpec{
				CrewID: "crew_1", ContainerID: "ctr_1", NetworkMode: "airgapped",
			},
			sidecarEnabled: true,
			wantErr:        "unknown network mode",
		},
		{
			name:           "no container id is an error, not a silent skip",
			spec:           CrewSidecarSpec{CrewID: "crew_1", NetworkMode: "free"},
			sidecarEnabled: true,
			wantErr:        "no container id",
		},
		{
			name:           "sidecar disabled instance-wide is a no-op, not a failed step",
			spec:           CrewSidecarSpec{CrewID: "crew_1", ContainerID: "ctr_1", NetworkMode: "free"},
			sidecarEnabled: false,
			wantStart:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o, c := ensureCrewOrch(tc.health)
			o.sidecarEnabled = tc.sidecarEnabled

			err := o.EnsureCrewSidecar(context.Background(), tc.spec)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("EnsureCrewSidecar error = %v, want one containing %q", err, tc.wantErr)
				}
				if _, launched := sidecarWasLaunched(c.snapshotScripts()); launched {
					t.Error("a sidecar was started despite the refusal — the fence would be unknown")
				}
				return
			}
			if err != nil {
				t.Fatalf("EnsureCrewSidecar: %v", err)
			}

			script, launched := sidecarWasLaunched(c.snapshotScripts())
			if launched != tc.wantStart {
				if tc.wantStart {
					t.Fatalf("no sidecar started; a script step's HTTP_PROXY would point at nothing")
				}
				t.Fatalf("a healthy sidecar was restarted; reuse is what checkSidecar exists for")
			}
			if !tc.wantStart {
				return
			}

			payload := covDecodeSidecarInput(t, script)
			policy, _ := payload["network_policy"].(map[string]any)
			if policy == nil {
				t.Fatal("sidecar booted with NO network policy — the crew egress fence would not exist")
			}
			if got, _ := policy["mode"].(string); got != tc.wantMode {
				t.Errorf("network policy mode = %q, want %q", got, tc.wantMode)
			}
			var gotDomains []string
			for _, d := range asAnySlice(policy["allowed_domains"]) {
				s, _ := d.(string)
				gotDomains = append(gotDomains, s)
			}
			if strings.Join(gotDomains, ",") != strings.Join(tc.wantDomains, ",") {
				t.Errorf("allowed_domains = %v, want %v", gotDomains, tc.wantDomains)
			}
			// A crew-level start has no agent, so it has no credentials to
			// resolve. It must say so on the wire rather than look like an
			// ordinary configured sidecar — see crewOnlySidecarFingerprint.
			if creds := asAnySlice(payload["credentials"]); len(creds) != 0 {
				t.Errorf("crew-level start carried %d credentials; there is no crew-wide grant to resolve", len(creds))
			}
			if fp, _ := payload["config_fingerprint"].(string); fp != crewOnlySidecarFingerprint {
				t.Errorf("config_fingerprint = %q, want %q — without the marker the first agent run "+
					"inherits a credential-less sidecar", fp, crewOnlySidecarFingerprint)
			}
		})
	}
}

func asAnySlice(v any) []any {
	out, _ := v.([]any)
	return out
}

// The other half of the crew-only marker: an AGENT run must never inherit the
// thin sidecar a script step started. The ordinary config-fingerprint
// comparison cannot decide this on an instance with no internal auth — both
// sides' HMACs are empty, which sidecarNeedsRestart reads as "no opinion" — so
// the marker is compared on its own.
func TestCrewOnlySidecarMustBeReplaced(t *testing.T) {
	tests := []struct {
		name           string
		health         *sidecarHealth
		crewOnlyCaller bool
		want           bool
	}{
		{
			name:   "agent run finds a crew-started sidecar",
			health: &sidecarHealth{ConfigFingerprint: crewOnlySidecarFingerprint},
			want:   true,
		},
		{
			name:           "script step finds the sidecar it (or a peer step) started",
			health:         &sidecarHealth{ConfigFingerprint: crewOnlySidecarFingerprint},
			crewOnlyCaller: true,
			want:           false,
		},
		{
			name:           "script replaces a legacy crew sidecar without telemetry",
			health:         &sidecarHealth{ConfigFingerprint: legacyCrewOnlySidecarFingerprint},
			crewOnlyCaller: true,
			want:           true,
		},
		{
			name:   "agent replaces a legacy crew sidecar without telemetry",
			health: &sidecarHealth{ConfigFingerprint: legacyCrewOnlySidecarFingerprint},
			want:   true,
		},
		{
			name:   "agent run finds a normally-configured sidecar",
			health: &sidecarHealth{ConfigFingerprint: "a1b2c3d4e5f6a1b2c3d4e5f6"},
			want:   false,
		},
		{
			name:   "agent run finds a pre-fingerprint sidecar",
			health: &sidecarHealth{},
			want:   false,
		},
		{
			name:           "script step finds an agent-configured sidecar and keeps it",
			health:         &sidecarHealth{ConfigFingerprint: "a1b2c3d4e5f6a1b2c3d4e5f6"},
			crewOnlyCaller: true,
			want:           false,
		},
		{name: "nothing running", health: nil, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := crewOnlySidecarMustBeReplaced(tc.health, tc.crewOnlyCaller); got != tc.want {
				t.Errorf("crewOnlySidecarMustBeReplaced = %v, want %v", got, tc.want)
			}
		})
	}
}

// End-to-end through settleSidecar, with internal auth UNCONFIGURED so both
// fingerprints are empty and only the marker separates the two callers. This is
// the case a plain fingerprint comparison silently gets wrong: the agent's model
// traffic would go out through a proxy holding none of its credentials.
func TestSettleSidecar_AgentReplacesACrewStartedSidecar(t *testing.T) {
	o, c := ensureCrewOrch(`{"status":"ok","network_mode":"free","config_fingerprint":"` +
		crewOnlySidecarFingerprint + `"}`)

	started, err := o.settleSidecar(context.Background(), sidecarSettleSpec{
		containerID:   "ctr_1",
		logID:         "agent_1",
		desiredMode:   "free",
		networkPolicy: &SidecarNetworkPolicy{Mode: "free"},
		// Internal auth unconfigured → sidecarConfigFingerprint returns "".
		configFingerprint:  "",
		restartFingerprint: "",
		creds:              []Credential{{EnvVarName: "ANTHROPIC_API_KEY", Type: "ANTHROPIC_API_KEY", PlainValue: "sk-ant-x"}},
	})
	if err != nil {
		t.Fatalf("settleSidecar: %v", err)
	}
	if !started {
		t.Fatal("the agent run reused a sidecar started with no credentials — its model calls " +
			"would go through a proxy that injects nothing")
	}
	scripts := c.snapshotScripts()
	stopped := false
	for _, s := range scripts {
		if strings.Contains(s, sidecarBinaryPath+" --stop-sidecar") {
			stopped = true
		}
	}
	if !stopped {
		t.Error("the crew-only sidecar was not killed before the replacement launched")
	}
}

// #1220's guarantee, at the crew door: concurrent script steps against one
// container must produce exactly one sidecar. Two starts means one step's proxy
// was killed out from under it mid-run.
func TestEnsureCrewSidecar_ConcurrentCallersStartOne(t *testing.T) {
	var mu sync.Mutex
	started := 0
	c := &covContainer{}
	c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		// Match the standalone health probe, not the launch script's own
		// readiness loop, which also contains this URL on stdin.
		if strings.Contains(strings.Join(cfg.Cmd, " "), "127.0.0.1:9119/health") {
			mu.Lock()
			body := ""
			if started > 0 {
				body = `{"status":"ok","network_mode":"free","config_fingerprint":"` +
					crewOnlySidecarFingerprint + `"}`
			}
			mu.Unlock()
			return covResult("health", body), nil
		}
		if strings.Contains(covStdin(cfg), "crewship-sidecar --addr") {
			mu.Lock()
			started++
			mu.Unlock()
			return covResult("sidecar-start", sidecarReadyLine+"\n"), nil
		}
		return nil, nil
	}
	o := &Orchestrator{container: c, logger: covQuietLogger(), sidecarEnabled: true}

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = o.EnsureCrewSidecar(context.Background(), CrewSidecarSpec{
				CrewID: "crew_1", ContainerID: "ctr_1", NetworkMode: "free",
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if started != 1 {
		t.Errorf("%d concurrent EnsureCrewSidecar calls started %d sidecars, want 1", len(errs), started)
	}
}

// Runtime containers drop CAP_KILL: even root cannot stop the UID-1002
// listener. A failed stop must not be mistaken for a healthy replacement.
func TestSettleSidecar_StopUsesOwnerAndFailurePreventsLaunch(t *testing.T) {
	for _, stopExit := range []int{0, 1} {
		t.Run(fmt.Sprint(stopExit), func(t *testing.T) {
			stopped := false
			c := &covContainer{}
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if strings.Contains(covScript(cfg), sidecarBinaryPath+" --stop-sidecar") {
					stopped = true
					if cfg.User != "1002:1002" || cfg.AllowPrivileged {
						t.Errorf("stop must run as sidecar owner without privilege: user=%s privileged=%v", cfg.User, cfg.AllowPrivileged)
					}
					return covResult("stop", ""), nil
				}
				if strings.Contains(strings.Join(cfg.Cmd, " "), "127.0.0.1:9119/health") {
					return covResult("health", `{"status":"ok","network_mode":"free","config_fingerprint":"old"}`), nil
				}
				return nil, nil
			}
			c.inspect = func(id string) (bool, int, error) {
				if id == "stop" {
					return false, stopExit, nil
				}
				return false, 0, nil
			}
			o := &Orchestrator{container: c, logger: covQuietLogger(), sidecarEnabled: true}
			started, err := o.settleSidecar(t.Context(), sidecarSettleSpec{
				containerID: "ctr", desiredMode: "free", restartFingerprint: "new",
			})
			if !stopped {
				t.Fatal("replacement did not stop old sidecar")
			}
			_, launched := sidecarWasLaunched(c.snapshotScripts())
			if stopExit != 0 {
				if err == nil || !strings.Contains(err.Error(), "stop stale sidecar") || started || launched {
					t.Fatalf("failed stop allowed replacement: started=%v launched=%v err=%v", started, launched, err)
				}
			} else if err != nil || !started || !launched {
				t.Fatalf("successful stop did not launch: started=%v err=%v", started, err)
			}
		})
	}
}

// The egress relay is requested only with managed IPC, the containerised
// server whose crew bridge is internal (#5420). Native and Podman hosts keep
// the sidecar's direct dial.
func TestEnsureCrewSidecarRequestsRelayOnlyWithManagedIPC(t *testing.T) {
	for _, managed := range []bool{false, true} {
		o, c := ensureCrewOrch("")
		o.SetIPCConfig("http://host.docker.internal:8080", "fixture-master")
		if managed {
			o.SetManagedIPC([]byte("installation"), "fixture-master")
		}
		// The scripted container never answers /health with the managed
		// fingerprint, so the managed launch ends unauthenticated after the
		// boot payload was written; the payload is what this pins.
		err := o.EnsureCrewSidecar(context.Background(), CrewSidecarSpec{CrewID: "crew_1", WorkspaceID: "ws_1", ContainerID: "ctr_1", NetworkMode: "free"})
		if err != nil && !(managed && strings.Contains(err.Error(), "did not authenticate managed IPC")) {
			t.Fatalf("managed=%v: %v", managed, err)
		}
		script, launched := sidecarWasLaunched(c.snapshotScripts())
		if !launched {
			t.Fatalf("managed=%v: no sidecar started", managed)
		}
		ipc, _ := covDecodeSidecarInput(t, script)["ipc"].(map[string]any)
		if ipc == nil {
			t.Fatalf("managed=%v: sidecar booted without IPC config", managed)
		}
		if got, _ := ipc["egress_relay"].(bool); got != managed {
			t.Errorf("managed=%v: egress_relay = %v", managed, got)
		}
	}
}

// #5420: on Compose the server's crew-bridge address can change when it
// restarts. A sidecar booted for the old origin is replaced, not refused, and
// the replacement must authenticate the current endpoint.
func TestSettleSidecarReplacesSidecarForAnotherManagedOrigin(t *testing.T) {
	root := []byte("installation")
	oldFP := managedipc.FingerprintFor("https://172.19.0.2:9443", root)
	newFP := managedipc.FingerprintFor("https://172.19.0.4:9443", root)
	var mu sync.Mutex
	stopped := false
	c := &covContainer{}
	c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		script := strings.Join(cfg.Cmd, " ")
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(script, sidecarBinaryPath+" --stop-sidecar") {
			stopped = true
			return nil, nil
		}
		if strings.Contains(script, "127.0.0.1:9119/health") {
			// The old sidecar cannot reach its origin any more.
			body := `{"status":"ok","network_mode":"free","ipc_fingerprint":"unavailable","ipc_boot_fingerprint":"` + oldFP + `"}`
			if stopped {
				body = `{"status":"ok","network_mode":"free","ipc_fingerprint":"` + newFP + `","ipc_boot_fingerprint":"` + newFP + `"}`
			}
			return covResult("health", body), nil
		}
		return nil, nil
	}
	o := &Orchestrator{container: c, logger: covQuietLogger(), sidecarEnabled: true}
	o.SetManagedIPCAt(root, "fixture-master", "https://172.19.0.4:9443")

	ipcCfg := &SidecarIPCConfig{BaseURL: "https://172.19.0.4:9443", WorkspaceID: "ws_1", CrewID: "crew_1"}
	started, err := o.settleSidecar(context.Background(), sidecarSettleSpec{
		containerID: "ctr_1", logID: "agent_1", desiredMode: "free",
		networkPolicy: &SidecarNetworkPolicy{Mode: "free"}, ipcCfg: ipcCfg,
	})
	if err != nil {
		t.Fatalf("settleSidecar: %v", err)
	}
	if !started || !stopped {
		t.Fatalf("started=%v stopped=%v: the sidecar for the old origin was not replaced", started, stopped)
	}
	script, launched := sidecarWasLaunched(c.snapshotScripts())
	if !launched {
		t.Fatal("no replacement sidecar launched")
	}
	ipc, _ := covDecodeSidecarInput(t, script)["ipc"].(map[string]any)
	if got, _ := ipc["base_url"].(string); got != "https://172.19.0.4:9443" {
		t.Errorf("replacement booted for %q", got)
	}
}

// A sidecar that cannot verify its own, current origin is a transient outage,
// not an address change: it is neither reused nor churned.
func TestSettleSidecarKeepsRefusingUnverifiedCurrentOrigin(t *testing.T) {
	root := []byte("installation")
	fp := managedipc.FingerprintFor("https://172.19.0.4:9443", root)
	c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if !strings.Contains(strings.Join(cfg.Cmd, " "), "127.0.0.1:9119/health") {
			t.Fatalf("unexpected start or stop %v", cfg.Cmd)
		}
		return covResult("health", `{"status":"ok","network_mode":"free","ipc_fingerprint":"unavailable","ipc_boot_fingerprint":"`+fp+`"}`), nil
	}}
	o := &Orchestrator{container: c, logger: covQuietLogger(), sidecarEnabled: true}
	o.SetManagedIPCAt(root, "fixture-master", "https://172.19.0.4:9443")
	if _, err := o.settleSidecar(context.Background(), sidecarSettleSpec{containerID: "ctr_1", logID: "agent_1", desiredMode: "free"}); err == nil {
		t.Fatal("unverified sidecar reused")
	}
}

// #5420: the egress relay checks the policy the crew's running sidecar was
// settled with, recorded whether the sidecar was started or reused.
func TestSettleSidecarRecordsEgressPolicy(t *testing.T) {
	policy := &SidecarNetworkPolicy{Mode: "restricted", AllowedDomains: []string{"llm.corp.example"}, AllowPrivateEndpoints: true}
	ipc := &SidecarIPCConfig{CrewID: "crew_1", WorkspaceID: "ws_1"}

	started, _ := ensureCrewOrch("")
	if _, err := started.settleSidecar(context.Background(), sidecarSettleSpec{containerID: "ctr_1", desiredMode: "free", networkPolicy: &SidecarNetworkPolicy{Mode: "free"}, ipcCfg: ipc}); err != nil {
		t.Fatal(err)
	}
	if got, ok := started.SidecarEgressPolicy("crew_1"); !ok || got.Mode != "free" {
		t.Fatalf("started sidecar recorded %+v, %v", got, ok)
	}

	reused, _ := ensureCrewOrch(`{"status":"ok","network_mode":"restricted","domains_hash":"` + DomainsHash(policy.AllowedDomains) + `","allow_private_endpoints":true}`)
	if _, err := reused.settleSidecar(context.Background(), sidecarSettleSpec{containerID: "ctr_1", desiredMode: "restricted", desiredDomains: policy.AllowedDomains, networkPolicy: policy, ipcCfg: ipc}); err != nil {
		t.Fatal(err)
	}
	got, ok := reused.SidecarEgressPolicy("crew_1")
	if !ok || got.Mode != "restricted" || !got.AllowPrivateEndpoints || len(got.AllowedDomains) != 1 || got.AllowedDomains[0] != "llm.corp.example" {
		t.Fatalf("reused sidecar recorded %+v, %v", got, ok)
	}
	policy.AllowedDomains[0] = "mutated.example"
	if got, _ := reused.SidecarEgressPolicy("crew_1"); got.AllowedDomains[0] != "llm.corp.example" {
		t.Fatal("recorded policy aliases the caller's slice")
	}
	if _, ok := reused.SidecarEgressPolicy("crew_other"); ok {
		t.Fatal("policy reported for a crew never settled")
	}
}

// Review of #5981: a sidecar booted without managed IPC is replaced when the
// server now runs managed IPC (a Compose crew upgraded in place), and a
// managed sidecar is replaced when the server runs without it (managed IPC
// disabled after a restart). Neither may fail every run.
func TestSettleSidecarReplacesSidecarAcrossManagedIPCModes(t *testing.T) {
	root := []byte("installation")
	origin := "https://172.19.0.4:9443"
	fp := managedipc.FingerprintFor(origin, root)
	for _, tc := range []struct {
		name        string
		managed     bool
		before      string
		after       string
		wantRestart bool
	}{
		{"upgrade to managed IPC", true, `{"status":"ok","network_mode":"free"}`,
			`{"status":"ok","network_mode":"free","ipc_fingerprint":"` + fp + `","ipc_boot_fingerprint":"` + fp + `"}`, true},
		{"managed IPC disabled", false, `{"status":"ok","network_mode":"free","ipc_fingerprint":"unavailable","ipc_boot_fingerprint":"` + fp + `"}`,
			`{"status":"ok","network_mode":"free"}`, true},
		{"managed IPC disabled, sidecar still verified", false, `{"status":"ok","network_mode":"free","ipc_fingerprint":"` + fp + `","ipc_boot_fingerprint":"` + fp + `"}`,
			`{"status":"ok","network_mode":"free"}`, true},
		{"neither managed", false, `{"status":"ok","network_mode":"free"}`, ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			stopped := false
			c := &covContainer{}
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				script := strings.Join(cfg.Cmd, " ")
				mu.Lock()
				defer mu.Unlock()
				if strings.Contains(script, sidecarBinaryPath+" --stop-sidecar") {
					stopped = true
					return nil, nil
				}
				if strings.Contains(script, "127.0.0.1:9119/health") {
					if stopped {
						return covResult("health", tc.after), nil
					}
					return covResult("health", tc.before), nil
				}
				return nil, nil
			}
			o := &Orchestrator{container: c, logger: covQuietLogger(), sidecarEnabled: true}
			base := "http://crewship:8080"
			if tc.managed {
				o.SetManagedIPCAt(root, "fixture-master", origin)
				base = origin
			}
			started, err := o.settleSidecar(context.Background(), sidecarSettleSpec{
				containerID: "ctr_1", logID: "agent_1", desiredMode: "free",
				networkPolicy: &SidecarNetworkPolicy{Mode: "free"},
				ipcCfg:        &SidecarIPCConfig{BaseURL: base, WorkspaceID: "ws_1", CrewID: "crew_1"},
			})
			if err != nil {
				t.Fatalf("settleSidecar: %v", err)
			}
			if started != tc.wantRestart || stopped != tc.wantRestart {
				t.Fatalf("started=%v stopped=%v, want replaced=%v", started, stopped, tc.wantRestart)
			}
		})
	}
}

// The server keeps every recorded policy across its own restarts through the
// observer.
func TestSidecarEgressObserverSeesRecordedPolicy(t *testing.T) {
	o, _ := ensureCrewOrch("")
	var got []string
	o.SetSidecarEgressObserver(func(crewID string, p SidecarNetworkPolicy) { got = append(got, crewID+"="+p.Mode) })
	if _, err := o.settleSidecar(context.Background(), sidecarSettleSpec{containerID: "ctr_1", desiredMode: "free", networkPolicy: &SidecarNetworkPolicy{Mode: "free"}, ipcCfg: &SidecarIPCConfig{CrewID: "crew_1", WorkspaceID: "ws_1"}}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "crew_1=free" {
		t.Fatalf("observer saw %v", got)
	}
}
