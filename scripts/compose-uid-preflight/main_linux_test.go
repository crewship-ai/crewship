package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestComposeRefusesWritableSource(t *testing.T) {
	root := t.TempDir()
	if err := preflight(root, "", ""); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("writable input: %v", err)
	}
}

// A private user and mount namespace keeps the fixture off the host mount
// table. No sudo, Docker socket or existing installation is involved.
func TestComposeReadOnlyBind(t *testing.T) {
	const parentNS = "CREWSHIP_COMPOSE_TEST_PARENT_MNT"
	ns, err := os.Readlink("/proc/self/ns/mnt")
	must(t, err)
	if parent := os.Getenv(parentNS); parent == "" {
		unshare, err := exec.LookPath("unshare")
		if err != nil {
			t.Skip("requires util-linux unshare")
		}
		exe, err := os.Executable()
		must(t, err)
		cmd := exec.CommandContext(t.Context(), unshare, "--user", "--map-root-user", "--mount", "--propagation", "private", exe, "-test.run=^TestComposeReadOnlyBind$", "-test.v")
		cmd.Env = append(os.Environ(), parentNS+"="+ns, "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if err != nil {
			if strings.HasPrefix(string(out), "unshare:") && strings.Contains(string(out), "Operation not permitted") {
				t.Skipf("private namespaces unavailable: %s", out)
			}
			t.Fatalf("bind test: %v: %s", err, out)
		}
		if !strings.Contains(string(out), "--- PASS: TestComposeReadOnlyBind") {
			t.Fatalf("missing bind test evidence: %s", out)
		}
		return
	} else if parent == ns {
		t.Fatal("mount namespace was not isolated")
	}

	source, fp := fixture(t, "bootstrap")
	target := t.TempDir()
	bind := func(from, to string) {
		must(t, unix.Mount(from, to, "", unix.MS_BIND, ""))
		t.Cleanup(func() { must(t, unix.Unmount(to, 0)) })
		must(t, unix.Mount("", to, "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY, ""))
	}
	bind(source, target)
	check := func() error {
		return inspectMount(target, testInstance, fp, uint32(os.Geteuid()), uint32(os.Getegid()))
	}
	must(t, check())
	bind(t.TempDir(), filepath.Join(target, "storage"))
	if err := check(); err == nil || !strings.Contains(err.Error(), "nested mount") {
		t.Fatalf("nested bind: %v", err)
	}
}
