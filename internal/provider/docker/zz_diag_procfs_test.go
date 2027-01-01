//go:build conformance

package docker

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/provider"
)

// diagSecurityOpt applies the one difference a diagnosis run asks for.
func diagSecurityOpt(opts []string) []string {
	if os.Getenv("DIAG_PRIVILEGES") != "" {
		opts = slices.DeleteFunc(slices.Clone(opts), func(o string) bool { return strings.HasPrefix(o, "no-new-privileges") })
	}
	if profile := os.Getenv("DIAG_APPARMOR"); profile != "" {
		opts = append(opts, "apparmor="+profile)
	}
	return opts
}

// TestDiagProcfs reports what one uid may read of its own processes in a real
// crew container, and whether the product's Stop finds a command that left the
// run's process tree. DIAG_APPARMOR picks the AppArmor profile; empty keeps the
// runtime's default. It measures and judges nothing.
func TestDiagProcfs(t *testing.T) {
	dir := os.Getenv("DIAG_PROBES")
	if dir == "" {
		t.Skip("DIAG_PROBES is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	image := conformanceImageRef()
	p, cleanup := newConformanceProvider(ctx, t)
	defer cleanup()
	ensureConformanceImage(ctx, t, p, image)
	crew := provider.CrewConfig{ID: "conformance-diag-id", Slug: "diag", MemoryMB: conformanceMemoryMB, CPUs: conformanceCPUs}
	dirs, err := p.prepareCrewDirs(crew)
	if err != nil {
		t.Fatal(err)
	}
	ensureCrewVolumesOwned(ctx, t, p, image, crew, dirs)
	name := p.CrewContainerName(crew.ID, crew.Slug)
	_, _ = p.client.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	cfg, hostCfg, err := p.buildCrewContainerConfig(ctx, crew, name, image, "", conformanceMemoryMB, conformanceCPUs, dirs)
	if err != nil {
		t.Fatal(err)
	}
	profile := os.Getenv("DIAG_VARIANT")
	hostCfg.SecurityOpt = diagSecurityOpt(hostCfg.SecurityOpt)
	created, err := p.client.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), time.Minute)
		defer rmCancel()
		_, _ = p.client.ContainerRemove(rmCtx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}()
	if _, err := p.client.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForPID1(ctx, t, p, created.ID)
	run := func(what, script string) {
		t.Helper()
		execCtx, execCancel := context.WithTimeout(ctx, 40*time.Second)
		defer execCancel()
		res, err := p.Exec(execCtx, provider.ExecConfig{ContainerID: created.ID, User: "1001:1001", Cmd: []string{"/bin/sh", "-c", script}})
		if err != nil {
			t.Errorf("%s: %v", what, err)
			return
		}
		defer res.Reader.Close()
		out, err := io.ReadAll(res.Reader)
		t.Logf("DIAG variant=%q %s: %s (err %v)", profile, what, strings.Join(strings.Fields(string(out)), " "), err)
	}
	probe := func(file string) string {
		t.Helper()
		script, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(script)
	}
	// The stand-in for the CLI records itself as a direct run does. Its command
	// starts a session of its own and loses its parent.
	run("start", `export HOME=/crew/runs/agent/diagrun
setsid sh -c 'echo "$$ $(awk "{print \$22}" /proc/$$/stat)" > /tmp/crewship-direct-diagrun.pid
(setsid sleep 211 > /dev/null 2>&1 < /dev/null & echo $! > /tmp/diag-escaped)
exec sleep 212' > /dev/null 2>&1 < /dev/null &
sleep 1; echo record=$(cat /tmp/crewship-direct-diagrun.pid) escaped=$(cat /tmp/diag-escaped)`)
	run("access", `p=$(cat /tmp/diag-escaped); echo "label=$(cat /proc/self/attr/current 2>&1)"
echo "target=$(cat /proc/$p/attr/current 2>&1)"
echo "parent=$(awk '{print $4}' /proc/$p/stat)"
for f in environ cwd exe fd/0 maps; do case $f in environ|maps) cat /proc/$p/$f > /dev/null 2>&1;; *) readlink /proc/$p/$f > /dev/null 2>&1;; esac && echo "$f=yes" || echo "$f=no"; done
cat /proc/self/environ > /dev/null 2>&1 && echo self_environ=yes || echo self_environ=no
echo "ptrace_scope=$(cat /proc/sys/kernel/yama/ptrace_scope 2>&1)"`)
	alive := `p=$(cat /tmp/diag-escaped); [ -d /proc/$p ] && echo escaped=ALIVE || echo escaped=gone`
	run("look", probe("look.sh"))
	run("left before stop", probe("left.sh"))
	for _, round := range []string{"1", "2", "3"} {
		run("stop "+round, probe("stop.sh"))
		run("after stop "+round, alive)
	}
	run("left after stop", probe("left.sh"))
}
