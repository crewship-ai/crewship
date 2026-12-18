package backup

// Coverage tests for docker.go — MobyDockerOps against a fake Docker
// daemon served over httptest (no real daemon needed), plus the pure
// helpers WithPaused / shouldExclude / RepackTar.

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

// fakeDaemon is a minimal Docker Engine API stand-in. Each endpoint's
// behaviour is configurable per test; requests are recorded so tests
// can assert on what the client actually sent.
type fakeDaemon struct {
	mu sync.Mutex

	// pauseStatus / pauseMsg control POST /containers/{id}/pause.
	pauseStatus int
	pauseMsg    string
	// unpauseStatus / unpauseMsg control POST /containers/{id}/unpause.
	unpauseStatus int
	unpauseMsg    string
	// inspectStatus / inspectMsg control GET /containers/{id}/json.
	inspectStatus int
	inspectMsg    string
	// archiveGetStatus + archiveGetBody control GET /containers/{id}/archive.
	archiveGetStatus int
	archiveGetBody   []byte
	// archivePutStatus controls PUT /containers/{id}/archive; received
	// body is recorded in archivePutBody.
	archivePutStatus int
	archivePutBody   []byte
	// execCreateStatus controls POST /containers/{id}/exec. The decoded
	// exec request is recorded.
	execCreateStatus int
	execUser         string
	execCmd          []string
	execEnv          []string
	// execStartHijack: when false, /exec/{id}/start responds with
	// execStartStatus instead of upgrading — exercising the attach
	// error path.
	execStartHijack bool
	execStartStatus int
	// execStdout is written (stdcopy-framed) after stdin is drained.
	execStdout []byte
	// execReadStdin: drain the hijacked conn before responding (true
	// for tar-pipe flows; false for plain Exec).
	execApprove     chan string
	execUnknownOnce bool
	execReadStdin   bool
	execStdin       []byte
	// execInspectStatus + execExitCode control GET /exec/{id}/json.
	execInspectStatus int
	execExitCode      int
}

func newFakeDaemon() *fakeDaemon {
	return &fakeDaemon{
		pauseStatus:       http.StatusNoContent,
		unpauseStatus:     http.StatusNoContent,
		inspectStatus:     http.StatusOK,
		archiveGetStatus:  http.StatusOK,
		archivePutStatus:  http.StatusOK,
		execCreateStatus:  http.StatusCreated,
		execStartHijack:   true,
		execStartStatus:   http.StatusInternalServerError,
		execInspectStatus: http.StatusOK,
	}
}

var versionPrefixRe = regexp.MustCompile(`^/v[0-9.]+`)

// stdcopyFrame builds one stdcopy-framed message ([StreamType,0,0,0,BE-len]
// + payload) — replicates the removed stdcopy.NewStdWriter for test fixtures.
func stdcopyFrame(t stdcopy.StdType, payload []byte) []byte {
	header := make([]byte, 8)
	header[0] = byte(t)
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	return append(header, payload...)
}

func writeDaemonErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := versionPrefixRe.ReplaceAllString(r.URL.Path, "")
	switch {
	case strings.HasSuffix(path, "/pause"):
		if d.pauseStatus >= 400 {
			writeDaemonErr(w, d.pauseStatus, d.pauseMsg)
			return
		}
		w.WriteHeader(d.pauseStatus)
	case strings.HasSuffix(path, "/unpause"):
		if d.unpauseStatus >= 400 {
			writeDaemonErr(w, d.unpauseStatus, d.unpauseMsg)
			return
		}
		w.WriteHeader(d.unpauseStatus)
	case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
		if d.inspectStatus >= 400 {
			writeDaemonErr(w, d.inspectStatus, d.inspectMsg)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Id":"abc123","Name":"/c1","State":{"Running":true}}`))
	case strings.HasSuffix(path, "/archive") && r.Method == http.MethodGet:
		if d.archiveGetStatus >= 400 {
			writeDaemonErr(w, d.archiveGetStatus, "Could not find the file")
			return
		}
		stat, _ := json.Marshal(map[string]any{"name": "f", "size": len(d.archiveGetBody)})
		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(stat))
		w.Header().Set("Content-Type", "application/x-tar")
		_, _ = w.Write(d.archiveGetBody)
	case strings.HasSuffix(path, "/archive") && r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.archivePutBody = body
		d.mu.Unlock()
		if d.archivePutStatus >= 400 {
			writeDaemonErr(w, d.archivePutStatus, "rootfs is marked read-only")
			return
		}
		w.WriteHeader(d.archivePutStatus)
	case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/exec"):
		var req struct {
			User string   `json:"User"`
			Cmd  []string `json:"Cmd"`
			Env  []string `json:"Env"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		d.mu.Lock()
		d.execUser = req.User
		d.execCmd = req.Cmd
		d.execEnv = req.Env
		d.mu.Unlock()
		if d.execCreateStatus >= 400 {
			writeDaemonErr(w, d.execCreateStatus, "exec create refused")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(d.execCreateStatus)
		_, _ = w.Write([]byte(`{"Id":"exec123"}`))
	case strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/start"):
		if !d.execStartHijack {
			writeDaemonErr(w, d.execStartStatus, "exec start refused")
			return
		}
		_, _ = io.ReadAll(r.Body)
		hj, ok := w.(http.Hijacker)
		if !ok {
			writeDaemonErr(w, http.StatusInternalServerError, "no hijack")
			return
		}
		conn, bufrw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufrw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		_ = bufrw.Flush()
		if d.execApprove != nil {
			_, _ = conn.Write(stdcopyFrame(stdcopy.Stdout, []byte("?")))
			var b [1]byte
			n, _ := io.ReadFull(bufrw.Reader, b[:])
			d.execApprove <- string(b[:n])
			return
		}
		if d.execReadStdin {
			// Drain stdin until the client half-closes its write side.
			got, _ := io.ReadAll(bufrw.Reader)
			d.mu.Lock()
			d.execStdin = got
			d.mu.Unlock()
		}
		if len(d.execStdout) > 0 {
			_, _ = conn.Write(stdcopyFrame(stdcopy.Stdout, d.execStdout))
		}
	case strings.HasPrefix(path, "/exec/") && strings.HasSuffix(path, "/json"):
		if d.execInspectStatus >= 400 {
			writeDaemonErr(w, d.execInspectStatus, "exec inspect refused")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		d.mu.Lock()
		defer d.mu.Unlock()
		exit := d.execExitCode
		if d.execUnknownOnce {
			d.execUnknownOnce = false
			exit = -1
		}
		_, _ = fmt.Fprintf(w, `{"ID":"exec123","Running":false,"ExitCode":%d}`, exit)
	default:
		writeDaemonErr(w, http.StatusNotFound, "page not found: "+path)
	}
}

// newMobyOps spins up the fake daemon and returns a MobyDockerOps
// whose client talks to it.
func newMobyOps(t *testing.T, d *fakeDaemon) *MobyDockerOps {
	t.Helper()
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	cli, err := client.New(
		client.WithHost("tcp://"+srv.Listener.Addr().String()),
		client.WithAPIVersion("1.47"),
	)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return &MobyDockerOps{Client: cli}
}

func TestMobyDockerOps_PauseUnpause(t *testing.T) {
	ctx := context.Background()

	t.Run("pause ok", func(t *testing.T) {
		ops := newMobyOps(t, newFakeDaemon())
		if err := ops.Pause(ctx, "c1"); err != nil {
			t.Fatalf("pause: %v", err)
		}
	})
	t.Run("pause already paused returns ErrAlreadyPaused", func(t *testing.T) {
		d := newFakeDaemon()
		d.pauseStatus = http.StatusConflict
		d.pauseMsg = "Container c1 is already paused"
		ops := newMobyOps(t, d)
		err := ops.Pause(ctx, "c1")
		if !errors.Is(err, ErrAlreadyPaused) {
			t.Fatalf("expected ErrAlreadyPaused, got %v", err)
		}
	})
	t.Run("pause not running returns ErrNotRunning", func(t *testing.T) {
		d := newFakeDaemon()
		d.pauseStatus = http.StatusConflict
		// Wording per live daemon 29.x (#2612 reproduction); older
		// daemons capitalise "Container c1 is not running" — matched on
		// the shared "is not running" substring.
		d.pauseMsg = "container c1 is not running"
		ops := newMobyOps(t, d)
		err := ops.Pause(ctx, "c1")
		if !errors.Is(err, ErrNotRunning) {
			t.Fatalf("expected ErrNotRunning, got %v", err)
		}
	})
	t.Run("pause other error wrapped", func(t *testing.T) {
		d := newFakeDaemon()
		d.pauseStatus = http.StatusInternalServerError
		d.pauseMsg = "daemon on fire"
		ops := newMobyOps(t, d)
		err := ops.Pause(ctx, "c1")
		if err == nil || !strings.Contains(err.Error(), "docker pause c1") {
			t.Fatalf("expected wrapped pause error, got %v", err)
		}
	})
	t.Run("unpause ok", func(t *testing.T) {
		ops := newMobyOps(t, newFakeDaemon())
		if err := ops.Unpause(ctx, "c1"); err != nil {
			t.Fatalf("unpause: %v", err)
		}
	})
	t.Run("unpause not paused is success", func(t *testing.T) {
		d := newFakeDaemon()
		d.unpauseStatus = http.StatusConflict
		d.unpauseMsg = "Container c1 is not paused"
		ops := newMobyOps(t, d)
		if err := ops.Unpause(ctx, "c1"); err != nil {
			t.Fatalf("expected not-paused to be treated as success, got %v", err)
		}
	})
	t.Run("unpause not running is success", func(t *testing.T) {
		// A container that stopped (or was force-removed) while we held
		// it paused cannot be left paused — see MobyDockerOps.Unpause.
		d := newFakeDaemon()
		d.unpauseStatus = http.StatusConflict
		d.unpauseMsg = "container c1 is not running"
		ops := newMobyOps(t, d)
		if err := ops.Unpause(ctx, "c1"); err != nil {
			t.Fatalf("expected not-running to be treated as success, got %v", err)
		}
	})
	t.Run("unpause no such container is success", func(t *testing.T) {
		d := newFakeDaemon()
		d.unpauseStatus = http.StatusConflict
		d.unpauseMsg = "No such container: c1"
		ops := newMobyOps(t, d)
		if err := ops.Unpause(ctx, "c1"); err != nil {
			t.Fatalf("expected no-such-container to be treated as success, got %v", err)
		}
	})
	t.Run("unpause other error wrapped", func(t *testing.T) {
		d := newFakeDaemon()
		d.unpauseStatus = http.StatusInternalServerError
		d.unpauseMsg = "daemon on fire"
		ops := newMobyOps(t, d)
		err := ops.Unpause(ctx, "c1")
		if err == nil || !strings.Contains(err.Error(), "docker unpause c1") {
			t.Fatalf("expected wrapped unpause error, got %v", err)
		}
	})
}

func TestMobyDockerOps_CopyFrom(t *testing.T) {
	ctx := context.Background()

	t.Run("streams body", func(t *testing.T) {
		d := newFakeDaemon()
		d.archiveGetBody = []byte("tar-bytes-here")
		ops := newMobyOps(t, d)
		rc, err := ops.CopyFrom(ctx, "c1", "/workspace")
		if err != nil {
			t.Fatalf("CopyFrom: %v", err)
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(got) != "tar-bytes-here" {
			t.Errorf("body = %q, want tar-bytes-here", got)
		}
	})
	t.Run("error wrapped with container and path", func(t *testing.T) {
		d := newFakeDaemon()
		d.archiveGetStatus = http.StatusNotFound
		ops := newMobyOps(t, d)
		_, err := ops.CopyFrom(ctx, "c1", "/missing")
		if err == nil || !strings.Contains(err.Error(), "docker cp from c1:/missing") {
			t.Fatalf("expected wrapped CopyFrom error, got %v", err)
		}
	})
}

func TestMobyDockerOps_ContainerExists(t *testing.T) {
	ctx := context.Background()

	t.Run("exists", func(t *testing.T) {
		ops := newMobyOps(t, newFakeDaemon())
		ok, err := ops.ContainerExists(ctx, "c1")
		if err != nil || !ok {
			t.Fatalf("ContainerExists = (%v, %v), want (true, nil)", ok, err)
		}
	})
	t.Run("no such container resolves false nil", func(t *testing.T) {
		d := newFakeDaemon()
		d.inspectStatus = http.StatusNotFound
		d.inspectMsg = "No such container: c1"
		ops := newMobyOps(t, d)
		ok, err := ops.ContainerExists(ctx, "c1")
		if err != nil || ok {
			t.Fatalf("ContainerExists = (%v, %v), want (false, nil)", ok, err)
		}
	})
	t.Run("rootless podman wording resolves false nil", func(t *testing.T) {
		d := newFakeDaemon()
		d.inspectStatus = http.StatusNotFound
		d.inspectMsg = `no container with name or ID "c1" found: no such container`
		ops := newMobyOps(t, d)
		ok, err := ops.ContainerExists(ctx, "c1")
		if err != nil || ok {
			t.Fatalf("ContainerExists = (%v, %v), want (false, nil)", ok, err)
		}
	})
	t.Run("podman wording without a typed 404 resolves false nil", func(t *testing.T) {
		d := newFakeDaemon()
		d.inspectStatus = http.StatusInternalServerError
		d.inspectMsg = `no container with name or ID "c1" found: no such container`
		ops := newMobyOps(t, d)
		ok, err := ops.ContainerExists(ctx, "c1")
		if err != nil || ok {
			t.Fatalf("ContainerExists = (%v, %v), want (false, nil)", ok, err)
		}
	})
	t.Run("other error bubbles", func(t *testing.T) {
		d := newFakeDaemon()
		d.inspectStatus = http.StatusInternalServerError
		d.inspectMsg = "permission denied talking to daemon"
		ops := newMobyOps(t, d)
		ok, err := ops.ContainerExists(ctx, "c1")
		if ok || err == nil || !strings.Contains(err.Error(), "docker inspect c1") {
			t.Fatalf("expected wrapped inspect error, got (%v, %v)", ok, err)
		}
	})
}

func TestMobyDockerOps_CopyTo(t *testing.T) {
	ctx := context.Background()

	t.Run("ok and body forwarded", func(t *testing.T) {
		d := newFakeDaemon()
		ops := newMobyOps(t, d)
		if err := ops.CopyTo(ctx, "c1", "/workspace", strings.NewReader("tar-payload")); err != nil {
			t.Fatalf("CopyTo: %v", err)
		}
		d.mu.Lock()
		body := string(d.archivePutBody)
		d.mu.Unlock()
		if body != "tar-payload" {
			t.Errorf("daemon received %q, want tar-payload", body)
		}
	})
	t.Run("error wrapped", func(t *testing.T) {
		d := newFakeDaemon()
		d.archivePutStatus = http.StatusInternalServerError
		ops := newMobyOps(t, d)
		err := ops.CopyTo(ctx, "c1", "/home", strings.NewReader("x"))
		if err == nil || !strings.Contains(err.Error(), "docker cp to c1:/home") {
			t.Fatalf("expected wrapped CopyTo error, got %v", err)
		}
	})
}

// volumeSpec / systemSpec reproduce the two extraction policies that
// used to be baked into CopyToVolume and CopyToSystem, so the cases
// below keep asserting the same exec identity and tar flags they did
// before those methods collapsed into CopyToPath.
func volumeSpec(dst string) ExtractSpec { return ExtractSpec{Dest: dst, User: "1001:1001"} }
func systemSpec(dst string) ExtractSpec { return ExtractSpec{Dest: dst, User: "0:0"} }

func TestMobyDockerOps_CopyToVolumeAndSystem(t *testing.T) {
	ctx := context.Background()

	t.Run("volume streams stdin as agent user", func(t *testing.T) {
		d := newFakeDaemon()
		d.execReadStdin = true
		ops := newMobyOps(t, d)
		if err := ops.CopyToPath(ctx, "c1", volumeSpec("/home/agent"), strings.NewReader("inner-tar")); err != nil {
			t.Fatalf("CopyToPath: %v", err)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if string(d.execStdin) != "inner-tar" {
			t.Errorf("exec stdin = %q, want inner-tar", d.execStdin)
		}
		if d.execUser != "1001:1001" {
			t.Errorf("exec user = %q, want 1001:1001", d.execUser)
		}
		wantCmd := []string{"tar", "-x", "--overwrite", "--no-same-owner", "--no-same-permissions", "--touch", "-f", "-", "-C", "/home/agent"}
		if fmt.Sprint(d.execCmd) != fmt.Sprint(wantCmd) {
			t.Errorf("exec cmd = %v, want %v", d.execCmd, wantCmd)
		}
		// The agent's own exec keeps the container PATH.
		if len(d.execEnv) != 0 {
			t.Errorf("agent exec env = %q, want none", d.execEnv)
		}
	})
	t.Run("system runs as root", func(t *testing.T) {
		d := newFakeDaemon()
		d.execReadStdin = true
		ops := newMobyOps(t, d)
		if err := ops.CopyToPath(ctx, "c1", systemSpec("/var/lib"), strings.NewReader("root-tar")); err != nil {
			t.Fatalf("CopyToPath: %v", err)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.execUser != "0:0" {
			t.Errorf("exec user = %q, want 0:0", d.execUser)
		}
		// Review finding 1: root must not resolve tar through the crew
		// container's PATH, whose first entries the agent can write.
		// It runs under env -i, with nothing of the container environment.
		_, wantEnv, _ := dockerutil.ConfineExec("0:0", []string{"/bin/tar"}, nil)
		if len(d.execCmd) < 3 || d.execCmd[0] != "/usr/bin/env" || d.execCmd[1] != "-i" || !slices.Contains(d.execCmd, "/bin/tar") ||
			!slices.Contains(d.execCmd, "PATH="+dockerutil.PrivilegedExecPath) || fmt.Sprint(d.execEnv) != fmt.Sprint(wantEnv) {
			t.Errorf("root exec cmd = %v env = %v, want /bin/tar under env -i with only the system PATH", d.execCmd, d.execEnv)
		}
	})
	t.Run("exec create error", func(t *testing.T) {
		d := newFakeDaemon()
		d.execCreateStatus = http.StatusInternalServerError
		ops := newMobyOps(t, d)
		err := ops.CopyToPath(ctx, "c1", volumeSpec("/home/agent"), strings.NewReader("x"))
		if err == nil || !strings.Contains(err.Error(), "exec-tar create c1:/home/agent") {
			t.Fatalf("expected exec-tar create error, got %v", err)
		}
	})
	t.Run("attach error", func(t *testing.T) {
		d := newFakeDaemon()
		d.execStartHijack = false
		ops := newMobyOps(t, d)
		err := ops.CopyToPath(ctx, "c1", volumeSpec("/home/agent"), strings.NewReader("x"))
		if err == nil || !strings.Contains(err.Error(), "exec-tar attach c1:/home/agent") {
			t.Fatalf("expected exec-tar attach error, got %v", err)
		}
	})
	t.Run("stdin pump error closes conn and surfaces", func(t *testing.T) {
		d := newFakeDaemon()
		d.execReadStdin = true
		ops := newMobyOps(t, d)
		boom := errors.New("source stream torn")
		err := ops.CopyToPath(ctx, "c1", volumeSpec("/home/agent"), io.MultiReader(strings.NewReader("partial"), errReaderCov{boom}))
		if err == nil || !strings.Contains(err.Error(), "exec-tar stdin c1:/home/agent") {
			t.Fatalf("expected exec-tar stdin error, got %v", err)
		}
	})
	t.Run("non-zero exit includes output", func(t *testing.T) {
		d := newFakeDaemon()
		d.execReadStdin = true
		d.execExitCode = 2
		d.execStdout = []byte("tar: Permission denied\n")
		ops := newMobyOps(t, d)
		err := ops.CopyToPath(ctx, "c1", volumeSpec("/home/agent"), strings.NewReader("x"))
		if err == nil || !strings.Contains(err.Error(), "exited 2") || !strings.Contains(err.Error(), "Permission denied") {
			t.Fatalf("expected exit-2 error with output, got %v", err)
		}
	})
	t.Run("exec inspect error", func(t *testing.T) {
		d := newFakeDaemon()
		d.execReadStdin = true
		d.execInspectStatus = http.StatusInternalServerError
		ops := newMobyOps(t, d)
		err := ops.CopyToPath(ctx, "c1", volumeSpec("/home/agent"), strings.NewReader("x"))
		if err == nil || !strings.Contains(err.Error(), "exec-tar inspect c1:/home/agent") {
			t.Fatalf("expected exec-tar inspect error, got %v", err)
		}
	})
}

func TestMobyDockerOps_Exec(t *testing.T) {
	ctx := context.Background()

	t.Run("runs as root and returns output plus exit code", func(t *testing.T) {
		d := newFakeDaemon()
		d.execStdout = []byte("hello from container")
		d.execExitCode = 7
		ops := newMobyOps(t, d)
		code, out, err := ops.Exec(ctx, "c1", []string{"sh", "-c", "exit 7"})
		if err != nil {
			t.Fatalf("Exec: %v", err)
		}
		if code != 7 {
			t.Errorf("exit code = %d, want 7", code)
		}
		if string(out) != "hello from container" {
			t.Errorf("output = %q", out)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.execUser != "0:0" {
			t.Errorf("exec user = %q, want 0:0", d.execUser)
		}
		// A root exec gets an absolute command under env -i with the system
		// PATH (dockerutil.ConfineExec).
		wantCmd, wantEnv, _ := dockerutil.ConfineExec("0:0", []string{"/bin/sh", "-c", "exit 7"}, nil)
		if fmt.Sprint(d.execCmd) != fmt.Sprint(wantCmd) || !slices.Contains(wantCmd, "PATH="+dockerutil.PrivilegedExecPath) {
			t.Errorf("cmd = %v, want %v", d.execCmd, wantCmd)
		}
		if fmt.Sprint(d.execEnv) != fmt.Sprint(wantEnv) {
			t.Errorf("env = %v, want %v", d.execEnv, wantEnv)
		}
	})
	t.Run("create error", func(t *testing.T) {
		d := newFakeDaemon()
		d.execCreateStatus = http.StatusInternalServerError
		ops := newMobyOps(t, d)
		code, _, err := ops.Exec(ctx, "c1", []string{"/bin/true"})
		if code != -1 || err == nil || !strings.Contains(err.Error(), "exec create c1") {
			t.Fatalf("expected exec create error, got (%d, %v)", code, err)
		}
	})
	t.Run("attach error", func(t *testing.T) {
		d := newFakeDaemon()
		d.execStartHijack = false
		ops := newMobyOps(t, d)
		code, _, err := ops.Exec(ctx, "c1", []string{"/bin/true"})
		if code != -1 || err == nil || !strings.Contains(err.Error(), "exec attach c1") {
			t.Fatalf("expected exec attach error, got (%d, %v)", code, err)
		}
	})
	t.Run("inspect error keeps collected output", func(t *testing.T) {
		d := newFakeDaemon()
		d.execStdout = []byte("partial logs")
		d.execInspectStatus = http.StatusInternalServerError
		ops := newMobyOps(t, d)
		code, out, err := ops.Exec(ctx, "c1", []string{"/bin/true"})
		if code != -1 || err == nil || !strings.Contains(err.Error(), "exec inspect c1") {
			t.Fatalf("expected exec inspect error, got (%d, %v)", code, err)
		}
		if string(out) != "partial logs" {
			t.Errorf("output = %q, want partial logs", out)
		}
	})
}

// errReaderCov fails with its error on the first Read.
type errReaderCov struct{ err error }

func (e errReaderCov) Read([]byte) (int, error) { return 0, e.err }

// pausableOps is a minimal DockerOps for WithPaused tests.
type pausableOps struct {
	pauseErr   error
	unpauseErr error
	pauses     int
	unpauses   int
	// unpauseCtxErr is what the deferred Unpause's context looked like
	// AT CALL TIME (nil = live), so tests can prove cleanup does not
	// ride the (possibly cancelled) collection context. The context
	// itself is cancelled by WithPaused's own defer before the test gets
	// to inspect it, hence capturing Err() rather than the ctx.
	unpauseCtxErr error
}

func (p *pausableOps) Pause(context.Context, string) error { p.pauses++; return p.pauseErr }
func (p *pausableOps) Unpause(ctx context.Context, _ string) error {
	p.unpauses++
	p.unpauseCtxErr = ctx.Err()
	return p.unpauseErr
}
func (p *pausableOps) CopyFrom(context.Context, string, string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (p *pausableOps) CopyTo(context.Context, string, string, io.Reader) error { return nil }
func (p *pausableOps) CopyToPath(context.Context, string, ExtractSpec, io.Reader) error {
	return nil
}
func (p *pausableOps) ContainerExists(context.Context, string) (bool, error) { return true, nil }
func (p *pausableOps) Exec(context.Context, string, []string) (int, []byte, error) {
	return 0, nil, nil
}
func (p *pausableOps) ExecAs(context.Context, string, string, []string) (int, []byte, error) {
	return 0, nil, nil
}

func TestWithPaused_Branches(t *testing.T) {
	ctx := context.Background()

	t.Run("pause error short-circuits", func(t *testing.T) {
		ops := &pausableOps{pauseErr: errors.New("nope")}
		err := WithPaused(ctx, ops, "c1", func() error {
			t.Fatal("fn must not run when pause fails")
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "nope") {
			t.Fatalf("expected pause error, got %v", err)
		}
		if ops.unpauses != 0 {
			t.Errorf("unpause must not run after failed pause")
		}
	})
	t.Run("fn error and unpause error are both reported", func(t *testing.T) {
		// #2612 review: a failed collection whose cleanup ALSO failed
		// used to drop ErrPauseUnpauseLost entirely — the container
		// stayed paused and nothing told the operator. Both facts must
		// reach the caller now.
		ops := &pausableOps{unpauseErr: errors.New("unpause broken")}
		fnErr := errors.New("fn failed")
		err := WithPaused(ctx, ops, "c1", func() error { return fnErr })
		if !errors.Is(err, fnErr) {
			t.Fatalf("expected collection error to be reported, got %v", err)
		}
		if !errors.Is(err, ErrPauseUnpauseLost) {
			t.Fatalf("expected ErrPauseUnpauseLost to be reported alongside, got %v", err)
		}
	})
	t.Run("cleanup unpause does not inherit a cancelled collection context", func(t *testing.T) {
		// A collection that failed because the request was cancelled
		// must not cancel its own unpause: the daemon is healthy, and
		// riding the dead context would leave the container paused for
		// no reason (#2612 review).
		ops := &pausableOps{}
		collCtx, cancel := context.WithCancel(ctx)
		fnErr := errors.New("collect failed after cancellation")
		err := WithPaused(collCtx, ops, "c1", func() error {
			cancel()
			return fnErr
		})
		if !errors.Is(err, fnErr) {
			t.Fatalf("expected fn error, got %v", err)
		}
		if ops.unpauses != 1 {
			t.Fatalf("unpause calls = %d, want 1", ops.unpauses)
		}
		if ops.unpauseCtxErr != nil {
			t.Fatalf("cleanup unpause ran on a %v context — the container would stay paused against a healthy daemon", ops.unpauseCtxErr)
		}
	})
	t.Run("collection error under an owned pause still unpauses", func(t *testing.T) {
		// #2612: a failed collection must not leave a running container
		// paused. The unpause runs from a defer regardless of fn's
		// outcome; this pins that contract down where it lives.
		ops := &pausableOps{}
		fnErr := errors.New("collect blew up")
		err := WithPaused(ctx, ops, "c1", func() error { return fnErr })
		if !errors.Is(err, fnErr) {
			t.Fatalf("expected fn error to propagate, got %v", err)
		}
		if ops.unpauses != 1 {
			t.Errorf("unpause must still run after a collection error, ran %d times", ops.unpauses)
		}
	})
	t.Run("already paused: fn runs and the pause is not resumed", func(t *testing.T) {
		// #2612: the backup must not resume a pause it does not own.
		ops := &pausableOps{pauseErr: ErrAlreadyPaused}
		ran := false
		if err := WithPaused(ctx, ops, "c1", func() error { ran = true; return nil }); err != nil {
			t.Fatalf("WithPaused: %v", err)
		}
		if !ran {
			t.Fatal("fn must run under a pre-existing pause")
		}
		if ops.unpauses != 0 {
			t.Errorf("must not unpause a container paused by someone else, unpaused %d times", ops.unpauses)
		}
	})
	t.Run("not running: fn runs without pause or unpause", func(t *testing.T) {
		// #2612: a stopped/created container is collected as-is — the
		// archive API reads its filesystem without it being started.
		ops := &pausableOps{pauseErr: ErrNotRunning}
		ran := false
		if err := WithPaused(ctx, ops, "c1", func() error { ran = true; return nil }); err != nil {
			t.Fatalf("WithPaused: %v", err)
		}
		if !ran {
			t.Fatal("fn must run for a not-running container")
		}
		if ops.unpauses != 0 {
			t.Errorf("nothing was paused, so nothing may be unpaused, unpaused %d times", ops.unpauses)
		}
	})
	t.Run("not running: collection error propagates without unpause", func(t *testing.T) {
		ops := &pausableOps{pauseErr: ErrNotRunning}
		fnErr := errors.New("collect blew up")
		err := WithPaused(ctx, ops, "c1", func() error { return fnErr })
		if !errors.Is(err, fnErr) {
			t.Fatalf("expected fn error to propagate, got %v", err)
		}
		if ops.unpauses != 0 {
			t.Errorf("nothing was paused, so nothing may be unpaused, unpaused %d times", ops.unpauses)
		}
	})
	t.Run("missing container fails before fn runs", func(t *testing.T) {
		// A vanished container is an explicit failure, not a silent
		// skip — an incomplete collection must never be sealable as a
		// complete bundle (#2612).
		ops := &pausableOps{pauseErr: errors.New("backup: docker pause c1: No such container")}
		err := WithPaused(ctx, ops, "c1", func() error {
			t.Fatal("fn must not run when the container is gone")
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "No such container") {
			t.Fatalf("expected missing-container error, got %v", err)
		}
	})
	t.Run("unpause failure after success surfaces ErrPauseUnpauseLost", func(t *testing.T) {
		ops := &pausableOps{unpauseErr: errors.New("daemon gone")}
		err := WithPaused(ctx, ops, "c1", func() error { return nil })
		if !errors.Is(err, ErrPauseUnpauseLost) {
			t.Fatalf("expected ErrPauseUnpauseLost, got %v", err)
		}
	})
	t.Run("happy path", func(t *testing.T) {
		ops := &pausableOps{}
		ran := false
		if err := WithPaused(ctx, ops, "c1", func() error { ran = true; return nil }); err != nil {
			t.Fatalf("WithPaused: %v", err)
		}
		if !ran || ops.pauses != 1 || ops.unpauses != 1 {
			t.Errorf("ran=%v pauses=%d unpauses=%d", ran, ops.pauses, ops.unpauses)
		}
	})
}

func TestShouldExclude_Patterns(t *testing.T) {
	cases := []struct {
		path     string
		patterns []string
		want     bool
	}{
		{"node_modules", []string{"node_modules/"}, true},                // exact dir, no trailing slash on path
		{"node_modules/react/index.js", []string{"node_modules/"}, true}, // descendant
		{"src/node_modules/x.js", []string{"node_modules/"}, true},       // nested anywhere
		{"a/b/node_modules", []string{"node_modules/"}, false},           // trailing dir without slash nested — not matched by "/pat" contains
		{".cache/mise/trusted", []string{".cache/"}, true},
		{"src/main.go", []string{"node_modules/", ".cache/"}, false},
		{"dump.rdb", []string{"dpkg/"}, false},
		{"exact", []string{"exact"}, true},        // bare pattern, exact match
		{"deep/exact", []string{"exact"}, true},   // bare pattern as component
		{"exactly-not", []string{"exact"}, false}, // prefix only — no match
		{"workspace/file.txt", nil, false},        // empty patterns
		{"a/__pycache__/mod.pyc", volumeExclusions, true},
		{"redis/dump.rdb", varLibExclusions, false},
		{"dpkg/status", varLibExclusions, true},
	}
	for _, tc := range cases {
		if got := shouldExclude(tc.path, tc.patterns); got != tc.want {
			t.Errorf("shouldExclude(%q, %v) = %v, want %v", tc.path, tc.patterns, got, tc.want)
		}
	}
}

// buildDockerStyleTar emits a tar the way Docker CopyFromContainer
// does: a leading wrapper dir entry followed by entries under it.
func buildDockerStyleTar(t *testing.T, wrapper string, entries map[string]string, links map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if wrapper != "" {
		if err := tw.WriteHeader(&tar.Header{Name: wrapper + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: time.Unix(0, 0)}); err != nil {
			t.Fatalf("wrapper header: %v", err)
		}
	}
	for name, content := range entries {
		full := name
		if wrapper != "" {
			full = wrapper + "/" + name
		}
		if err := tw.WriteHeader(&tar.Header{Name: full, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content)), ModTime: time.Unix(0, 0)}); err != nil {
			t.Fatalf("header %s: %v", full, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("body %s: %v", full, err)
		}
	}
	for name, target := range links {
		full := name
		if wrapper != "" {
			full = wrapper + "/" + name
		}
		if err := tw.WriteHeader(&tar.Header{Name: full, Typeflag: tar.TypeLink, Linkname: target, Mode: 0o644, ModTime: time.Unix(0, 0)}); err != nil {
			t.Fatalf("link header %s: %v", full, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return buf.Bytes()
}

// readTarZst decodes a tar.zst stream into name → (linkname, body).
func readTarZst(t *testing.T, data []byte) map[string][2]string {
	t.Helper()
	tr, err := NewTarZstReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("NewTarZstReader: %v", err)
	}
	defer tr.Close()
	out := map[string][2]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		body, _ := io.ReadAll(tr)
		out[hdr.Name] = [2]string{hdr.Linkname, string(body)}
	}
	return out
}

func TestRepackTar_StripsWrapperAndExcludes(t *testing.T) {
	src := buildDockerStyleTar(t, "agent",
		map[string]string{
			"notes.txt":                    "hello",
			".local/state/example/session": "login-state",
			".cache/mise/tool":             "cached",
			"project/node_modules/pkg/i.j": "dep",
		},
		map[string]string{
			"hardlink.txt": "agent/notes.txt",
		},
	)
	var sink bytes.Buffer
	dst, err := NewTarZstWriter(&sink)
	if err != nil {
		t.Fatalf("writer: %v", err)
	}
	res, err := RepackTar(bytes.NewReader(src), dst, "volumes/alpha/home")
	if err != nil {
		t.Fatalf("RepackTar: %v", err)
	}
	if err := dst.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if res.Bytes != int64(len("hellologin-state")) {
		t.Errorf("total bytes = %d, want %d (the non-excluded regular files)", res.Bytes, len("hellologin-state"))
	}
	entries := readTarZst(t, sink.Bytes())
	if got := entries["volumes/alpha/home/notes.txt"][1]; got != "hello" {
		t.Errorf("notes.txt body = %q", got)
	}
	if got := entries["volumes/alpha/home/.local/state/example/session"][1]; got != "login-state" {
		t.Errorf("local state body = %q", got)
	}
	if _, ok := entries["volumes/alpha/home/.cache/mise/tool"]; ok {
		t.Errorf(".cache content must be excluded by volumeExclusions")
	}
	if _, ok := entries["volumes/alpha/home/project/node_modules/pkg/i.j"]; ok {
		t.Errorf("node_modules content must be excluded")
	}
	// Hardlink target had the wrapper stripped.
	if link := entries["volumes/alpha/home/hardlink.txt"][0]; link != "notes.txt" {
		t.Errorf("hardlink target = %q, want notes.txt (wrapper stripped)", link)
	}
	// The wrapper dir entry itself must not appear.
	for name := range entries {
		if strings.Contains(name, "agent/") {
			t.Errorf("wrapper dir leaked into output: %s", name)
		}
	}
}

func TestRepackTarWithExcludes_NoWrapperDotLayout(t *testing.T) {
	// "./file" layout: no wrapper detected, names kept under prefix.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "./hello.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2, ModTime: time.Unix(0, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()

	var sink bytes.Buffer
	dst, err := NewTarZstWriter(&sink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RepackTarWithExcludes(bytes.NewReader(buf.Bytes()), dst, "workspace/w1", nil); err != nil {
		t.Fatalf("RepackTarWithExcludes: %v", err)
	}
	_ = dst.Close()
	entries := readTarZst(t, sink.Bytes())
	if got := entries["workspace/w1/hello.txt"][1]; got != "hi" {
		t.Errorf("entries = %v", entries)
	}
}

func TestRepackTarWithExcludes_CorruptInputErrors(t *testing.T) {
	var sink bytes.Buffer
	dst, err := NewTarZstWriter(&sink)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	_, err = RepackTarWithExcludes(strings.NewReader("this is not a tar stream at all, but it is long enough to look like one"), dst, "p", nil)
	if err == nil || !strings.Contains(err.Error(), "repack tar") {
		t.Fatalf("expected repack tar error, got %v", err)
	}
}

// UnlinkFirst swaps --overwrite for --unlink-first: GNU tar refuses the
// two together, and the crew memory section needs the second because
// overwriting in place makes tar chmod a file another uid owns (#1746).
func TestCopyToPath_UnlinkFirstReplacesOverwrite(t *testing.T) {
	ctx := context.Background()
	d := newFakeDaemon()
	d.execReadStdin = true
	ops := newMobyOps(t, d)
	spec := ExtractSpec{Dest: "/crew", User: "1002:1002", UnlinkFirst: true}
	if err := ops.CopyToPath(ctx, "c1", spec, strings.NewReader("inner-tar")); err != nil {
		t.Fatalf("CopyToPath: %v", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	got := fmt.Sprint(d.execCmd)
	if !strings.Contains(got, "--unlink-first") {
		t.Errorf("cmd = %v, want --unlink-first", d.execCmd)
	}
	if strings.Contains(got, "--overwrite") {
		t.Errorf("cmd = %v, must not carry both — GNU tar refuses them together", d.execCmd)
	}
	if d.execUser != "1002:1002" {
		t.Errorf("exec user = %q, want the memory writer", d.execUser)
	}
}

func TestMobyDockerOps_ExecApproval(t *testing.T) {
	for _, mode := range []string{"approved", "refused", "missing"} {
		t.Run(mode, func(t *testing.T) {
			d := newFakeDaemon()
			if mode != "missing" {
				d.execApprove = make(chan string, 1)
				d.execUnknownOnce = true
			}
			ops := newMobyOps(t, d)
			rejected := errors.New("expired")
			checks := 0
			code, _, err := ops.ExecAsWithApproval(t.Context(), "c1", "1002:1002", []string{"/usr/local/bin/crewship-sidecar", "--memory-publish-v2"}, func() error {
				checks++
				if mode == "refused" {
					return rejected
				}
				return nil
			})
			if mode == "missing" {
				if err == nil || checks != 0 {
					t.Fatal("accepted missing handshake")
				}
				return
			}
			var got string
			select {
			case got = <-d.execApprove:
			case <-time.After(3 * time.Second):
				t.Fatalf("missing approval exchange: %v", err)
			}
			if checks != 1 || mode == "approved" && (got != "!" || code != 0 || err != nil) || mode == "refused" && (got != "" || !errors.Is(err, rejected)) {
				t.Fatalf("checks=%d input=%q code=%d err=%v", checks, got, code, err)
			}
		})
	}
}
