//go:build !windows

package orchestrator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// healthProbeFakes writes a fake crewship-sidecar with the given body and
// curl/wget fakes that record that they ran, into a fresh directory.
func healthProbeFakes(t *testing.T, sidecarBody string) (dir, marker string) {
	t.Helper()
	dir = t.TempDir()
	marker = filepath.Join(dir, "fallback-ran")
	for name, body := range map[string]string{
		"crewship-sidecar": sidecarBody,
		"curl":             `echo "curl $*" >>'` + marker + `'; echo '{"status":"ok","from":"curl"}'`,
		"wget":             `echo "wget $*" >>'` + marker + `'; echo '{"status":"ok","from":"wget"}'`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dir, marker
}

func runHealthScript(t *testing.T, dir, script string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	out, err := cmd.Output()
	return string(out), err
}

// Review finding 1: checkSidecar and the private document task run their
// probe as the sidecar UID. curl and wget read ~/.curlrc and ~/.wgetrc, which
// the agent writes (wget's use_askpass runs a program). With a sidecar binary
// that has --health-json, neither may run, whether the sidecar answers or not.
func TestSidecarHealthProbe_CurrentBinaryNeverRunsCurlOrWget(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantOK     bool
	}{
		{"healthy", `[ "$1" = --health-json ] || exit 9; echo '{"status":"ok","from":"sidecar"}'`, true},
		{"down", `[ "$1" = --health-json ] || exit 9; exit 1`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, marker := healthProbeFakes(t, tc.body)
			out, err := runHealthScript(t, dir, sidecarHealthProbeScript(filepath.Join(dir, "crewship-sidecar")))
			if ran, _ := os.ReadFile(marker); len(ran) != 0 {
				t.Fatalf("probe ran %q as the sidecar UID", ran)
			}
			if tc.wantOK && (err != nil || !strings.Contains(out, `"from":"sidecar"`)) {
				t.Fatalf("healthy probe: %q, %v", out, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("down sidecar reported healthy: %q", out)
			}
		})
	}
	if strings.Contains(sidecarHealthScript, "curl -s") || !strings.Contains(sidecarHealthScript, sidecarBinaryPath+" --health-json") {
		t.Fatalf("shipped probe %q does not ask the sidecar binary first", sidecarHealthScript)
	}
}

// A container still running a sidecar binary from before --health-json
// rejects the flag with exit 2; only then does the probe fall back, and curl
// skips every curlrc (-q).
func TestSidecarHealthProbe_OldBinaryFallsBack(t *testing.T) {
	dir, marker := healthProbeFakes(t, `echo "flag provided but not defined: -health-json" >&2; exit 2`)
	out, err := runHealthScript(t, dir, sidecarHealthProbeScript(filepath.Join(dir, "crewship-sidecar")))
	if err != nil || !strings.Contains(out, `"from":"curl"`) {
		t.Fatalf("fallback probe: %q, %v", out, err)
	}
	ran, _ := os.ReadFile(marker)
	if !strings.HasPrefix(string(ran), "curl -q ") {
		t.Fatalf("fallback curl ran as %q, want -q first so no curlrc is read", ran)
	}
}

// The launch script's readiness loop: while the current binary says "not yet"
// (exit 1), curl and wget must not run either; they only stand in for a binary
// without --health-check.
func TestSidecarLaunchReadiness_CurrentBinaryNeverRunsCurlOrWget(t *testing.T) {
	dir, marker := healthProbeFakes(t, `if [ "$1" = --health-check ]; then test -f ready; exit $?; fi
sleep 0.5; touch ready; exec sleep 30`)
	cmd := exec.Command("sh")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdin = strings.NewReader(hostLaunchScript())
	out, err := cmd.CombinedOutput()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		t.Fatalf("launch: %v: %s", err, out)
	}
	if ran, _ := os.ReadFile(marker); len(ran) != 0 {
		t.Fatalf("readiness loop ran %q as the sidecar UID beside a binary with --health-check", ran)
	}
}
