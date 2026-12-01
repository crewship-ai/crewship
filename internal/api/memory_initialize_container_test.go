//go:build unix

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// recordingInitOps answers ExecAs like the in-container script would and
// records what was asked of it.
type recordingInitOps struct {
	stubDockerOps
	calls [][]string
	users []string
	code  int
}

func (o *recordingInitOps) ExecAs(_ context.Context, _ string, user string, cmd []string) (int, []byte, error) {
	o.users = append(o.users, user)
	o.calls = append(o.calls, cmd)
	return o.code, nil, nil
}

// lockHostMemory makes the crew tree unwritable for the server, the way a
// rootless Podman installation leaves it (owned by a subordinate uid).
func lockHostMemory(t *testing.T, base, crew string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Fatal("run as an unprivileged user: root bypasses the directory permissions this test relies on")
	}
	dir := filepath.Join(base, "crews", crew, "shared", ".memory")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
}

func TestMemoryInitializeFallsBackToContainerWhenHostIsDenied(t *testing.T) {
	h, _, user, ws, crew, base := newMemPortHandlerTest(t)
	lockHostMemory(t, base, crew)
	ops := &recordingInitOps{}
	h.SetContainerWriter(ops, func(context.Context, string, string) (string, error) { return "crew-container", nil })

	rr := initializeMemoryRequest(t, h, user, ws, "OWNER", crew, "", []memoryDocPayload{{Path: "CREW.md", Body: "crew knowledge"}, {Path: "learned.md", Body: "lesson"}})
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
	}
	var res map[string]int
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res["written"] != 2 || res["existing"] != 0 {
		t.Fatalf("result = %v", res)
	}
	if len(ops.calls) != 2 {
		t.Fatalf("container writes = %d, want 2", len(ops.calls))
	}
	for i, cmd := range ops.calls {
		if ops.users[i] != initializeContainerUser {
			t.Errorf("exec user = %q", ops.users[i])
		}
		if len(cmd) != 7 || cmd[0] != "sh" || cmd[4] != "/crew/shared/.memory" {
			t.Fatalf("cmd = %q", cmd)
		}
	}
	if ops.calls[0][5] != "CREW.md" || ops.calls[0][6] != "crew knowledge" {
		t.Errorf("first document = %q %q", ops.calls[0][5], ops.calls[0][6])
	}
}

func TestMemoryInitializeContainerReportsExisting(t *testing.T) {
	h, _, user, ws, crew, base := newMemPortHandlerTest(t)
	lockHostMemory(t, base, crew)
	ops := &recordingInitOps{code: initializeContainerExisting}
	h.SetContainerWriter(ops, func(context.Context, string, string) (string, error) { return "crew-container", nil })

	rr := initializeMemoryRequest(t, h, user, ws, "OWNER", crew, "", []memoryDocPayload{{Path: "CREW.md", Body: "crew knowledge"}})
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rr.Code, rr.Body.String())
	}
	var res map[string]int
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res["written"] != 0 || res["existing"] != 1 {
		t.Fatalf("result = %v", res)
	}
}

func TestMemoryInitializeDeniedHostIsNotAConflict(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wire  func(h *MemoryPortabilityHandler)
		code  int
		cause string
	}{
		{"no container writer", func(*MemoryPortabilityHandler) {}, http.StatusInternalServerError, "not writable by the server"},
		{"crew stopped", func(h *MemoryPortabilityHandler) {
			h.SetContainerWriter(&recordingInitOps{}, func(context.Context, string, string) (string, error) { return "", nil })
		}, http.StatusServiceUnavailable, "no running container"},
		{"container write fails", func(h *MemoryPortabilityHandler) {
			h.SetContainerWriter(&recordingInitOps{code: 1}, func(context.Context, string, string) (string, error) { return "crew-container", nil })
		}, http.StatusInternalServerError, "not writable by the server"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, user, ws, crew, base := newMemPortHandlerTest(t)
			lockHostMemory(t, base, crew)
			tc.wire(h)
			rr := initializeMemoryRequest(t, h, user, ws, "OWNER", crew, "", []memoryDocPayload{{Path: "CREW.md", Body: "crew knowledge"}})
			if rr.Code != tc.code {
				t.Fatalf("got %d, want %d: %s", rr.Code, tc.code, rr.Body.String())
			}
			if !strings.Contains(rr.Body.String(), tc.cause) || strings.Contains(rr.Body.String(), "preserved") {
				t.Fatalf("body = %s", rr.Body.String())
			}
		})
	}
}

func TestInitializeFailureClassification(t *testing.T) {
	denied := &os.PathError{Op: "openat", Path: "CREW.md.tmp", Err: syscall.EACCES}
	cases := []struct {
		err  error
		code int
	}{
		{os.ErrPermission, http.StatusConflict},
		{fmt.Errorf("wrapped: %w", os.ErrPermission), http.StatusConflict},
		{denied, http.StatusInternalServerError},
		{errors.Join(denied, errMemoryCrewStopped), http.StatusServiceUnavailable},
		{errors.New("disk full"), http.StatusInternalServerError},
	}
	for _, c := range cases {
		if got, _ := initializeFailure(c.err, "engineering", "CREW.md"); got != c.code {
			t.Errorf("initializeFailure(%v) = %d, want %d", c.err, got, c.code)
		}
	}
	if !hostMemoryAccessDenied(denied) || hostMemoryAccessDenied(os.ErrPermission) {
		t.Fatal("EACCES must be retried in the container, the refusal sentinel must not")
	}
}

func TestExecInitializeDocumentRefusesUnsafeInput(t *testing.T) {
	ops := &recordingInitOps{}
	for _, rel := range []string{"", "/CREW.md", "../CREW.md", "daily/../CREW.md"} {
		if _, err := execInitializeDocument(context.Background(), ops, "c", "/crew/shared/.memory", rel, []byte("x")); err == nil {
			t.Errorf("rel %q accepted", rel)
		}
	}
	if _, err := execInitializeDocument(context.Background(), ops, "c", "/crew/shared/.memory", "CREW.md", []byte("a\x00b")); err == nil {
		t.Error("NUL byte accepted")
	}
	if len(ops.calls) != 0 {
		t.Fatalf("unsafe input reached the container: %q", ops.calls)
	}
}

// The script is what runs inside the crew container; exercise it with the
// local shell so its create-only and symlink rules are tested for real.
func TestInitializeContainerScriptSemantics(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("sh is required: %v", err)
	}
	run := func(root, rel, body string) int {
		cmd := exec.Command(sh, "-c", initializeContainerScript, "crewship-memory-init", root, rel, body)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		if err != nil {
			t.Fatalf("run: %v %s", err, out)
		}
		return 0
	}
	base := t.TempDir()
	root := filepath.Join(base, "agents", "alex", ".memory")
	if code := run(root, "daily/2026-10-01.md", "day one"); code != 0 {
		t.Fatalf("create exit %d", code)
	}
	b, err := os.ReadFile(filepath.Join(root, "daily", "2026-10-01.md"))
	if err != nil || string(b) != "day one" {
		t.Fatalf("content %q %v", b, err)
	}
	for _, dir := range []string{root, filepath.Join(root, "daily")} {
		info, err := os.Stat(dir)
		if err != nil || info.Mode()&os.ModeSetgid == 0 {
			t.Fatalf("%s not setgid: %v %v", dir, info.Mode(), err)
		}
	}
	if code := run(root, "daily/2026-10-01.md", "replacement"); code != initializeContainerExisting {
		t.Fatalf("second write exit %d", code)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "daily", "2026-10-01.md")); string(b) != "day one" {
		t.Fatalf("existing document replaced: %q", b)
	}
	outside := filepath.Join(base, "outside")
	if err := os.Symlink(outside, filepath.Join(root, "pins.md")); err != nil {
		t.Fatal(err)
	}
	if code := run(root, "pins.md", "x"); code != 3 {
		t.Fatalf("symlink leaf exit %d", code)
	}
	if _, err := os.Lstat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("wrote through a symlink")
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Fatalf("temporary file left behind: %s", e.Name())
		}
	}
}
