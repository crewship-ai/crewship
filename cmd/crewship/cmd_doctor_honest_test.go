//go:build !clionly

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/provider/docker"
)

// `doctor codex` used to run every check and exit 0, so the user read a full
// report as the answer to a question doctor never asked.
func TestDoctorRejectsUnknownWords(t *testing.T) {
	if err := doctorCmd.Args(doctorCmd, []string{"codex"}); err == nil {
		t.Fatal("doctor accepted an unknown word")
	}
	if err := doctorCmd.Args(doctorCmd, nil); err != nil {
		t.Fatalf("doctor refused no arguments: %v", err)
	}
	for _, sub := range []string{"cleanup", "execution-origins", "automation-stops"} {
		c, _, err := doctorCmd.Find([]string{sub})
		if err != nil || c.Name() != sub {
			t.Errorf("subcommand %s not found: %v", sub, err)
		}
	}
}

// Under Docker Compose the server reaches Docker through the socket proxy.
// When the proxy is down, doctor said "Docker Engine installed but not
// running" about an engine that was running.
func TestCheckContainerRuntime_NetworkDockerHostNamesTheEndpoint(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://docker-socket-proxy.invalid:2375")
	t.Setenv("PATH", "/nonexistent")
	r := checkContainerRuntime(context.Background())
	if r.status != "FAIL" || !strings.Contains(r.detail, "Docker API at tcp://docker-socket-proxy.invalid:2375 did not answer") {
		t.Fatalf("got %+v", r)
	}
	if strings.Contains(r.detail, "installed but not running") || !strings.Contains(r.hint, "docker compose ps docker-socket-proxy") {
		t.Fatalf("got %+v", r)
	}
}

func TestNetworkDockerHost(t *testing.T) {
	for host, want := range map[string]bool{
		"tcp://docker-socket-proxy:2375": true,
		"ssh://builder@host":             true,
		"unix:///var/run/docker.sock":    false,
		"npipe:////./pipe/docker_engine": false,
		"":                               false,
	} {
		if got := networkDockerHost(host); got != want {
			t.Errorf("%q: got %v", host, got)
		}
	}
	if h := dockerHostUnreachable("tcp://10.0.0.5:2376", errors.New("refused")).hint; strings.Contains(h, "socket proxy") {
		t.Errorf("a plain remote daemon got the proxy hint: %q", h)
	}
	host := "tcp://docker-socket-proxy:2375"
	r := dockerHostUnreachable(host, errors.New("docker ping (DOCKER_HOST="+host+"): failed to connect to the docker API at "+host+": lookup docker-socket-proxy: no such host"))
	if r.detail != "Docker API at "+host+" did not answer: lookup docker-socket-proxy: no such host" {
		t.Errorf("detail = %q", r.detail)
	}
}

// The CLI on a Compose host, or on a laptop pointed at a remote server, has
// no database of its own. Rows about the server's files then describe this
// machine and must not warn that the database "has never run".
func TestApplyServerPlacement(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DATABASE_URL", "file:"+filepath.Join(dir, "crewship.db"))
	rows := func(reach string) []checkResult {
		return []checkResult{
			{name: "container runtime", status: "FAIL", detail: "no container runtime installed"},
			{name: "data directory", status: "WARN", detail: "/home/u/.crewship does not exist"},
			{name: "db migration version", status: "WARN", detail: "database file does not exist (crewshipd has never run)"},
			{name: "sidecar binary", status: "WARN", detail: "not found on disk"},
			{name: "NEXTAUTH_SECRET", status: "INFO", detail: "not yet bootstrapped"},
			{name: "server reachable", status: reach, detail: "TCP crewship.example:443 ok"},
			{name: "cli config perms", status: "PASS", detail: "0600"},
		}
	}

	saveCLIState(t)
	flagServer = ""
	cliCfg = &cli.CLIConfig{Server: "https://crewship.example"}
	t.Setenv("CREWSHIP_SERVER", "")

	got, elsewhere := applyServerPlacement(rows("PASS"))
	if !elsewhere {
		t.Fatal("a reachable server with no local database is not elsewhere")
	}
	// "not yet bootstrapped" was as misleading as the warnings.
	for _, r := range got[:5] {
		if r.status != "INFO" || !strings.Contains(r.hint, "docker compose exec crewship crewship doctor") {
			t.Errorf("%s: %+v", r.name, r)
		}
	}

	// On this machine's loopback the server may be a deb/rpm service whose
	// data this CLI does not see: its runtime fault stays a FAIL.
	cliCfg = &cli.CLIConfig{Server: "http://127.0.0.1:8080"}
	got, _ = applyServerPlacement(rows("PASS"))
	if got[0].status != "FAIL" || got[2].status != "INFO" {
		t.Errorf("loopback server: runtime %s, db %s", got[0].status, got[2].status)
	}
	cliCfg = &cli.CLIConfig{Server: "https://crewship.example"}
	if !strings.Contains(got[2].detail, "crewship.example:443") {
		t.Errorf("detail does not name the server: %q", got[2].detail)
	}
	if got[6].status != "PASS" {
		t.Errorf("a local CLI row changed: %+v", got[6])
	}

	if _, elsewhere := applyServerPlacement(rows("FAIL")); elsewhere {
		t.Error("a server that does not answer is treated as elsewhere")
	}

	if err := os.WriteFile(filepath.Join(dir, "crewship.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, elsewhere = applyServerPlacement(rows("PASS"))
	if elsewhere || got[2].status != "WARN" {
		t.Errorf("the server's own machine had its rows hidden: %+v", got[2])
	}
}

// The getting-started steps belong only to a server that does not answer.
func TestPrintDoctorSummary_NextStepsOnlyWithoutAServer(t *testing.T) {
	up := captureStdoutCovCli2(t, func() { printDoctorSummary(0, 2, true) })
	if strings.Contains(up, "crewship start") || !strings.Contains(up, "2 warned") {
		t.Errorf("running server:\n%s", up)
	}
	down := captureStdoutCovCli2(t, func() { printDoctorSummary(0, 0, false) })
	if !strings.Contains(down, "crewship start") {
		t.Errorf("no server:\n%s", down)
	}
	failed := captureStdoutCovCli2(t, func() { printDoctorSummary(1, 0, false) })
	if strings.Contains(failed, "crewship start") || !strings.Contains(failed, "troubleshooting") {
		t.Errorf("failed checks:\n%s", failed)
	}
}

func TestCheckDiskAt_Thresholds(t *testing.T) {
	orig := diskStats
	t.Cleanup(func() { diskStats = orig })
	const gib = 1 << 30
	for _, tc := range []struct {
		free uint64
		pct  float64
		want string
	}{
		{free: 200 * gib, pct: 40, want: "PASS"},
		{free: 4 * gib, pct: 60, want: "WARN"},
		{free: 50 * gib, pct: 91, want: "WARN"},
		{free: 512 << 20, pct: 60, want: "FAIL"},
		{free: 20 * gib, pct: 99, want: "FAIL"},
	} {
		diskStats = func(p string) (diskusage.Stats, error) {
			return diskusage.Stats{Path: p, TotalBytes: 500 * gib, FreeBytes: tc.free, UsedPct: tc.pct}, nil
		}
		// A path not created yet is measured on its nearest existing parent.
		r := checkDiskAt("disk space (data)", filepath.Join(t.TempDir(), "not", "yet"))
		if r.status != tc.want {
			t.Errorf("free=%d pct=%v: got %s (%s)", tc.free, tc.pct, r.status, r.detail)
		}
	}
}

// Images are measured only where this machine can see them: a daemon in a VM
// or behind a proxy reports a root directory that is not on this disk.
func TestRunCheckDiskSpace_ImagesOnlyWhenLocal(t *testing.T) {
	origStats, origDaemon := diskStats, daemonStorage
	t.Cleanup(func() { diskStats, daemonStorage = origStats, origDaemon })
	diskStats = func(p string) (diskusage.Stats, error) {
		return diskusage.Stats{Path: p, TotalBytes: 100 << 30, FreeBytes: 50 << 30, UsedPct: 50}, nil
	}
	local := t.TempDir()
	for root, want := range map[string]int{local: 2, "/nonexistent/var/lib/docker": 1} {
		daemonStorage = func(context.Context) (docker.DaemonStorageInfo, error) {
			return docker.DaemonStorageInfo{RootDir: root, Driver: "overlay2"}, nil
		}
		if got := runCheckDiskSpace(context.Background()); len(got) != want {
			t.Errorf("root %s: %d rows, want %d: %+v", root, len(got), want, got)
		}
	}
	daemonStorage = func(context.Context) (docker.DaemonStorageInfo, error) {
		return docker.DaemonStorageInfo{}, errors.New("no daemon")
	}
	if got := runCheckDiskSpace(context.Background()); len(got) != 1 || got[0].name != "disk space (data)" {
		t.Errorf("without a daemon: %+v", got)
	}
}

// A DOCKER_HOST may carry credentials; doctor output is pasted into issues.
func TestDockerHostUnreachable_RedactsUserInfo(t *testing.T) {
	host := "tcp://admin:s3cret@docker.example:2376"
	r := dockerHostUnreachable(host, errors.New("docker ping (DOCKER_HOST="+host+"): failed to connect to the docker API at "+host+": refused; dialing "+host))
	if strings.Contains(r.detail, "s3cret") || strings.Contains(r.detail, "admin") {
		t.Fatalf("user information printed: %q", r.detail)
	}
	if !strings.Contains(r.detail, "tcp://docker.example:2376") {
		t.Fatalf("address missing: %q", r.detail)
	}
	if got := redactDockerHost("ssh://builder@10.0.0.5"); got != "ssh://10.0.0.5" {
		t.Errorf("ssh: %q", got)
	}
}

func TestRunCheckDiskSpaceHiddenPodman(t *testing.T) {
	old := daemonStorage
	t.Cleanup(func() { daemonStorage = old })
	daemonStorage = func(context.Context) (docker.DaemonStorageInfo, error) {
		return docker.DaemonStorageInfo{RootDir: t.TempDir() + "/missing", Driver: "overlay", PodmanSocket: "unix:///run/user/999999999/podman/podman.sock"}, nil
	}
	rows := runCheckDiskSpace(t.Context())
	if len(rows) != 2 || rows[1].status != "WARN" || !strings.Contains(rows[1].detail, "Podman storage unknown") {
		t.Fatalf("%+v", rows)
	}
}
