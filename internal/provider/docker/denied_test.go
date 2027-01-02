package docker

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestDeniedSocketInSeparatesAccessFromAStoppedRuntime(t *testing.T) {
	sock := func(path string) socketCandidate { return socketCandidate{path, "unix://" + path, "docker"} }
	dial := func(path string) error {
		switch path {
		case "/denied.sock", "/unreadable/podman.sock":
			return &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EACCES)}
		case "/stopped.sock":
			return fmt.Errorf("dial: %w", syscall.ECONNREFUSED)
		}
		return fmt.Errorf("dial: %w", syscall.ENOENT)
	}
	exists := func(path string) bool { return path == "/denied.sock" || path == "/stopped.sock" }
	for _, tc := range []struct {
		name, dockerHost string
		candidates       []socketCandidate
		want             string
	}{
		{"no socket", "", []socketCandidate{sock("/absent.sock")}, ""},
		{"stopped runtime", "", []socketCandidate{sock("/stopped.sock")}, ""},
		{"access denied", "", []socketCandidate{sock("/absent.sock"), sock("/denied.sock")}, "/denied.sock"},
		{"unreadable folder", "", []socketCandidate{sock("/unreadable/podman.sock")}, ""},
		{"unreadable folder before a denied socket", "", []socketCandidate{sock("/unreadable/podman.sock"), sock("/denied.sock")}, "/denied.sock"},
		{"configured endpoint denied", "unix:///denied.sock", nil, "/denied.sock"},
		{"configured endpoint decides alone", "unix:///stopped.sock", []socketCandidate{sock("/denied.sock")}, ""},
		{"remote endpoint", "tcp://docker.example:2375", []socketCandidate{sock("/denied.sock")}, ""},
	} {
		if got := deniedSocketIn(tc.dockerHost, tc.candidates, exists, dial); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDeniedSocketOnARealSocket(t *testing.T) {
	// A short path: a socket address holds about 100 bytes.
	dir, err := os.MkdirTemp("", "ds")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("DOCKER_HOST", "unix://"+path)
	if got := DeniedSocket(t.Context()); got != "" {
		t.Fatalf("open socket reported as denied: %q", got)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	want := path
	if os.Getuid() == 0 {
		want = "" // root may open every socket
	}
	if got := DeniedSocket(t.Context()); got != want {
		t.Fatalf("socket without rights = %q, want %q", got, want)
	}
}

// /run/podman is readable by root only, also on a host where nothing listens
// in it. That is a stopped or missing runtime, not a refused one.
func TestDeniedSocketIgnoresAFolderItCannotRead(t *testing.T) {
	// A short path: a socket address holds about 100 bytes, and a longer one
	// fails for its length, not for the folder.
	dir, err := os.MkdirTemp("", "ds")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if os.Getuid() != 0 {
		// Owned by this user, so take the rights away; root reads it anyway.
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(dir, "podman.sock"))
	if got := DeniedSocket(t.Context()); got != "" {
		t.Fatalf("a folder without a socket reported as denied: %q", got)
	}
}
