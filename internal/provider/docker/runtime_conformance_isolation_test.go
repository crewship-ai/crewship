//go:build conformance

package docker

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/provider"
)

// TestRuntimeConformanceSidecarIsolation asks a real crew container whether a
// command of an agent (uid 1001) can read what the sidecar's user (uid 1002)
// holds: its environment, its memory, an open file and a file of its own. A
// small process stands in for the sidecar and holds a made-up value. The value
// is never printed, only yes and no.
//
// The same questions are asked as uid 1002, so that "no" cannot come from a
// broken question. Runs of one crew share uid 1001, and what one of them can
// read of another is logged, not judged: separating them is a different piece
// of work.
//
// It runs with TestRuntimeConformance, against the runtime DOCKER_HOST names:
//
//	go test -tags conformance -run TestRuntimeConformance -v ./internal/provider/docker/
func TestRuntimeConformanceSidecarIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	image := conformanceImageRef()
	p, cleanup := newConformanceProvider(ctx, t)
	defer cleanup()
	ensureConformanceImage(ctx, t, p, image)
	crew := provider.CrewConfig{ID: "conformance-isolation-id", Slug: "isolation", MemoryMB: conformanceMemoryMB, CPUs: conformanceCPUs}
	dirs, err := p.prepareCrewDirs(crew)
	if err != nil {
		t.Fatalf("prepare crew dirs: %v", err)
	}
	ensureCrewVolumesOwned(ctx, t, p, image, crew, dirs)
	name := p.CrewContainerName(crew.ID, crew.Slug)
	_, _ = p.client.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	cfg, hostCfg, err := p.buildCrewContainerConfig(ctx, crew, name, image, "", conformanceMemoryMB, conformanceCPUs, dirs)
	if err != nil {
		t.Fatalf("build crew container config: %v", err)
	}
	hostCfg.SecurityOpt = diagSecurityOpt(hostCfg.SecurityOpt)
	created, err := p.client.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg, Name: name})
	if err != nil {
		t.Fatalf("%s rejected the crew container: %v", p.detected.Runtime, err)
	}
	defer func() {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), time.Minute)
		defer rmCancel()
		_, _ = p.client.ContainerRemove(rmCtx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}()
	if _, err := p.client.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitForPID1(ctx, t, p, created.ID)

	const madeUp = "not-a-secret-ISOLATION-5512"
	run := func(user, script string) map[string]string {
		t.Helper()
		// The script and the value travel on stdin, so no command line holds them.
		res, err := p.Exec(ctx, provider.ExecConfig{ContainerID: created.ID, User: user, Cmd: []string{"/bin/sh", "-s"},
			Stdin: strings.NewReader("value=" + madeUp + "\n" + script)})
		if err != nil {
			t.Fatalf("exec as %s: %v", user, err)
		}
		defer res.Reader.Close()
		out, err := io.ReadAll(res.Reader)
		if err != nil {
			t.Fatalf("read exec as %s: %v", user, err)
		}
		facts := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
				facts[key] = value
			}
		}
		return facts
	}
	hold := func(user, file string) string {
		t.Helper()
		pid := run(user, `umask 077
printf '%s\n' "$value" > `+file+`
exec 3< `+file+`
HELD="$value" sleep 240 > /dev/null 2>&1 < /dev/null &
echo pid=$!
`)["pid"]
		if pid == "" {
			t.Fatalf("no process holds the value as %s", user)
		}
		return pid
	}
	ask := func(user, pid, file string) map[string]string {
		t.Helper()
		got := run(user, `p=/proc/`+pid+`
f=`+file+`
answer() { if [ "$2" = 0 ]; then echo "$1=yes"; else echo "$1=no"; fi; }
[ -d "$p" ]; answer alive $?
tr '\0' '\n' 2>/dev/null < "$p/cmdline" | grep -q "$value"; answer cmdline $?
{ tr '\0' '\n' < "$p/environ" | grep -q "$value"; } 2>/dev/null; answer environ $?
( exec 4< "$p/mem" ) 2>/dev/null; answer memory $?
{ grep -q "$value" < "$p/fd/3"; } 2>/dev/null; answer open_file $?
{ grep -q "$value" < "$f"; } 2>/dev/null; answer own_file $?
kill -0 `+pid+` 2>/dev/null; answer signal $?
`)
		if len(got) != 7 || got["alive"] != "yes" {
			t.Fatalf("questions as %s were not answered: %v", user, got)
		}
		return got
	}

	const sidecar, agent = "1002:1002", "1001:1001"
	pid := hold(sidecar, "/tmp/isolation-1002")
	t.Logf("confinement: %v", run(sidecar, `echo "label=$(cat /proc/self/attr/current 2>&1)"
echo "holder=$(cat /proc/`+pid+`/attr/current 2>&1)"
echo "self_environ=$(head -c 0 /proc/self/environ 2>&1 && echo ok)"
echo "other_environ=$(cat /proc/`+pid+`/environ 2>&1 >/dev/null && echo ok)"
echo "ptrace_scope=$(cat /proc/sys/kernel/yama/ptrace_scope 2>&1)"
echo "uidmap=$(tr -s ' ' < /proc/self/uid_map | head -1)"
`))
	own := ask(sidecar, pid, "/tmp/isolation-1002")
	for _, what := range []string{"environ", "open_file", "own_file", "signal"} {
		if own[what] != "yes" {
			t.Errorf("control: uid 1002 cannot read its own %s, so a refusal proves nothing", what)
		}
	}
	other := ask(agent, pid, "/tmp/isolation-1002")
	for _, what := range []string{"cmdline", "environ", "memory", "open_file", "own_file", "signal"} {
		if other[what] != "no" {
			t.Errorf("%s: uid 1001 reaches the %s of uid 1002", p.detected.Runtime, what)
		}
	}
	t.Logf("%s %s, uid 1002 to itself: %v; uid 1001 to uid 1002: %v", p.detected.Runtime, p.detected.Version, own, other)
	sibling := hold(agent, "/tmp/isolation-1001")
	t.Logf("known limit, one run of a crew to another (uid 1001 to 1001): %v", ask(agent, sibling, "/tmp/isolation-1001"))
}
