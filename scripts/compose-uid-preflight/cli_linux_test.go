package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Only the mount helper is namespace root. The CLI and the files it sees
// share the single mapping from that namespace's 0:0 to 1001:1001.
func TestComposeCLI1001(t *testing.T) {
	const parentKey = "CREWSHIP_CLI_PARENT_MNT"
	ns, err := os.Readlink("/proc/self/ns/mnt")
	must(t, err)
	if parent := os.Getenv(parentKey); parent == "" {
		exe, err := os.Executable()
		must(t, err)
		// Probe namespace creation alone before configuring any ID maps.
		// Every subsequent error, including a denied map or exec, must fail.
		probe := exec.CommandContext(t.Context(), exe, "-test.run=^$")
		probe.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNS}
		if err := probe.Run(); namespaceUnavailable(err) {
			t.Skipf("private user and mount namespaces unavailable: %v", err)
		} else {
			must(t, err)
		}
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestComposeCLI1001$", "-test.v")
		mnt, err := os.Open("/proc/self/ns/mnt")
		must(t, err)
		defer mnt.Close()
		cmd.ExtraFiles = []*os.File{mnt}
		cmd.Env = append(os.Environ(), parentKey+"="+ns)
		cmd.SysProcAttr = mapUser(0, 0, os.Geteuid(), os.Getegid())
		cmd.SysProcAttr.Cloneflags |= unix.CLONE_NEWNS
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("isolated CLI test: %v: %s", err, out)
		}
		if !strings.Contains(string(out), "--- PASS: TestComposeCLI1001") {
			t.Fatalf("missing child result: %s", out)
		}
		t.Logf("isolated helper: %s", out)
		return
	} else if inherited, err := os.Readlink("/proc/self/fd/3"); err != nil || inherited != parent || ns == parent || os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Fatal("missing private mount helper")
	}

	must(t, unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""))
	cli := filepath.Join(t.TempDir(), "compose-uid-preflight")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", cli, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v: %s", err, out)
	}
	source, fp := fixture(t, "bootstrap")
	before := snapshot(t, source)
	target := t.TempDir()
	bind := func(from, to string) {
		must(t, unix.Mount(from, to, "", unix.MS_BIND, ""))
		t.Cleanup(func() { must(t, unix.Unmount(to, 0)) })
		// Retain restrictions inherited from the runner's temporary filesystem.
		var fs unix.Statfs_t
		must(t, unix.Statfs(to, &fs))
		flags := uintptr(fs.Flags) & (unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_NOSUID | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME)
		must(t, unix.Mount("", to, "", flags|unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY, ""))
	}
	bind(source, target)
	run := func(root, instance, pin string, uid, gid int, refusal string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), cli, "-snapshot", root, "-instance-id", instance, "-ipc-fingerprint", pin)
		cmd.SysProcAttr = mapUser(uid, gid, 0, 0)
		out, err := cmd.CombinedOutput()
		if !matchesCLIResult(out, err, refusal) {
			t.Fatalf("CLI %d:%d expected refusal %q, got %v: %s", uid, gid, refusal, err, out)
		}
	}
	run(target, testInstance, fp, 1001, 1001, "")
	run(source, testInstance, fp, 1001, 1001, "mount the offline snapshot read-only")
	run(target, testInstance, fp, 1001, 1003, "unexpected server ownership")
	run(target, testInstance, fp, 1003, 1001, "unexpected server ownership")
	run(target, testInstance, fp, 1003, 1003, "unexpected server ownership")
	run(target, testNonce, fp, 1001, 1001, "installation ID or database location mismatch")
	run(target, testInstance, testNonce, 1001, 1001, "restore and verify the original managed IPC identity")
	bind(t.TempDir(), filepath.Join(target, "storage"))
	run(target, testInstance, fp, 1001, 1001, "unreadable snapshot or nested mount")
	if !reflect.DeepEqual(before, snapshot(t, source)) {
		t.Fatal("CLI changed source")
	}
}

func mapUser(uid, gid, hostUID, hostGID int) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWUSER,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: uid, HostID: hostUID, Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: gid, HostID: hostGID, Size: 1}},
		GidMappingsEnableSetgroups: false}
}

func namespaceUnavailable(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOSPC)
}

func matchesCLIResult(out []byte, err error, refusal string) bool {
	if refusal == "" {
		return err == nil && strings.HasPrefix(string(out), "Offline layout and identity checks passed.")
	}
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1 && strings.HasPrefix(string(out), "STOP: "+refusal)
}

func TestComposeCLIDecisions(t *testing.T) {
	for _, pair := range [][2]int{{1001, 1003}, {1003, 1001}} {
		attr := mapUser(pair[0], pair[1], 42, 43)
		if attr.UidMappings[0] != (syscall.SysProcIDMap{ContainerID: pair[0], HostID: 42, Size: 1}) || attr.GidMappings[0] != (syscall.SysProcIDMap{ContainerID: pair[1], HostID: 43, Size: 1}) {
			t.Fatalf("incorrect user or group mapping for %v", pair)
		}
	}
	for _, tc := range []struct {
		err         error
		unavailable bool
	}{{unix.EPERM, true}, {unix.ENOSPC, true}, {unix.EINVAL, false}, {unix.ENOENT, false}} {
		err := &os.PathError{Op: "fork/exec", Path: "fixture", Err: tc.err}
		if namespaceUnavailable(err) != tc.unavailable {
			t.Fatalf("incorrect initial probe decision for %v", err)
		}
		if matchesCLIResult([]byte("Offline layout and identity checks passed."), err, "") || matchesCLIResult([]byte("STOP: unexpected server ownership"), err, "unexpected server ownership") {
			t.Fatalf("accepted failed CLI start: %v", err)
		}
	}
}
