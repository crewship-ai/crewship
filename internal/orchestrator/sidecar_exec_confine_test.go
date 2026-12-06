package orchestrator

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Security review finding 1: the crew container's PATH starts with
// agent-writable directories (~/.local/bin, /opt/crew-tools/bin). A sidecar or
// root exec that names `sh`, `base64` or `crewship-sidecar` bare, or leaves
// PATH unset, runs whatever the agent planted there with the sidecar's
// privileges, and the sidecar launch hands it every crew credential on stdin.

// assertConfined fails for any recorded exec that is not the agent's own and
// either names a program the runtime would look up, or (as the sidecar UID)
// does not pin PATH for the bare names inside its script.
func assertConfined(t *testing.T, calls []provider.ExecConfig) {
	t.Helper()
	for _, cfg := range calls {
		if dockerutil.IsAgentExecUser(cfg.User) {
			continue
		}
		// The provider wraps the command in env -i; the command it then runs
		// must be the one the call site named, unchanged.
		confined, _, err := dockerutil.ConfineExec(cfg.User, cfg.Cmd, nil)
		if err != nil || len(confined) < len(cfg.Cmd) || !slices.Equal(confined[len(confined)-len(cfg.Cmd):], cfg.Cmd) {
			t.Errorf("exec as %q names %q; want an absolute system path (confined: %q, err: %v)", cfg.User, cfg.Cmd, confined, err)
		}
		if cfg.User == sidecarExecUser && !slices.Equal(cfg.Env, []string{"PATH=" + dockerutil.PrivilegedExecPath}) {
			t.Errorf("exec as the sidecar UID with Env %q; want PATH pinned to %s", cfg.Env, dockerutil.PrivilegedExecPath)
		}
	}
}

func TestSidecarSettle_StopAndLaunchNeverResolveThroughContainerPath(t *testing.T) {
	c := &covContainer{}
	c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if strings.Contains(covScript(cfg), "127.0.0.1:9119/health") && !strings.Contains(covScript(cfg), "SIDECAR_PID") {
			return covResult("health", `{"status":"ok","network_mode":"free","config_fingerprint":"old"}`), nil
		}
		return nil, nil
	}
	o := &Orchestrator{container: c, logger: covQuietLogger(), sidecarEnabled: true}
	started, err := o.settleSidecar(t.Context(), sidecarSettleSpec{containerID: "ctr", desiredMode: "free", restartFingerprint: "new"})
	if err != nil || !started {
		t.Fatalf("settleSidecar: started=%v err=%v", started, err)
	}
	calls := c.snapshotCalls()
	var sawCheck, sawStop, sawLaunch bool
	for _, cfg := range calls {
		script := covScript(cfg)
		switch {
		case strings.Contains(script, "SIDECAR_PID"):
			sawLaunch = true
			// The credential pipe must not look anything up either.
			if !strings.Contains(script, "| /usr/bin/base64 -d | /usr/local/bin/crewship-sidecar --addr") {
				t.Errorf("launch pipe resolves base64 or crewship-sidecar through PATH:\n%s", script)
			}
			if regexp.MustCompile(`(?m)^\s*probe crewship-sidecar`).MatchString(script) {
				t.Errorf("readiness probe resolves crewship-sidecar through PATH")
			}
		case strings.Contains(script, "pkill"):
			sawStop = true
			// Old sidecars run as `crewship-sidecar`, new ones by absolute path.
			if !strings.Contains(script, "'^crewship-sidecar'") || !strings.Contains(script, "'^/usr/local/bin/crewship-sidecar'") {
				t.Errorf("stop does not match both sidecar argv[0] spellings: %s", script)
			}
		case strings.Contains(script, "/health"):
			sawCheck = true
		}
	}
	if !sawCheck || !sawStop || !sawLaunch {
		t.Fatalf("check=%v stop=%v launch=%v; the test did not exercise all three sidecar execs", sawCheck, sawStop, sawLaunch)
	}
	assertConfined(t, calls)
}

func TestMooringSidecarHealthAndPreRunInstallNeverResolveThroughContainerPath(t *testing.T) {
	c := &covContainer{}
	_ = mooringDocumentSidecarHealth(t.Context(), c, "ctr")
	if err := PreRunInstallPackages(t.Context(), c, "ctr", []string{"jq"}, covQuietLogger()); err != nil {
		t.Fatalf("PreRunInstallPackages: %v", err)
	}
	calls := c.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("recorded %d execs, want health probe and install", len(calls))
	}
	assertConfined(t, calls)
}
