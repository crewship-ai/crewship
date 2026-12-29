package dockerutil

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func TestPodmanSELinuxRejectsForwardedSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "forward.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Libpod-Api-Version", "6.2.0")
	})}
	go srv.Serve(l)
	defer srv.Close()
	if conn, err := dialPodmanBinds(context.Background(), socket, []string{"/tmp:/mnt:rw,z"}); err == nil {
		conn.Close()
		t.Fatal("a forwarding process with Podman headers authenticated as the local service")
	}
	cli, err := client.New(client.WithHost("unix://" + socket))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_, err = CreateCrewContainer(context.Background(), cli, client.ContainerCreateOptions{
		Config:     &container.Config{Image: "test"},
		HostConfig: &container.HostConfig{Binds: []string{"/tmp:/mnt:rw,z"}, OomScoreAdj: 1},
	})
	if err == nil || !strings.Contains(err.Error(), "verify Podman SELinux binds") || client.IsErrConnectionFailed(err) {
		t.Fatalf("connected peer failed validation, got %v", err)
	}
}

func TestPodmanSELinuxSourceIdentity(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "source")
	if err := os.WriteFile(src, nil, 0600); err != nil {
		t.Fatal(err)
	}
	binds := []string{src + ":/mnt:ro,z"}
	if err := verifyRelabelSources("/", binds); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "remote")
	remoteSrc := filepath.Join(other, src)
	if err := os.MkdirAll(filepath.Dir(remoteSrc), 0755); err != nil {
		t.Fatal(err)
	}
	var lookup *podmanBindLookupError
	if err := verifyRelabelSources(other, binds); !errors.As(err, &lookup) || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "local dev=") {
		t.Fatalf("missing peer path lost its lookup error or local identity: %v", err)
	}
	if err := os.WriteFile(remoteSrc, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyRelabelSources(other, binds); err == nil || errors.As(err, &lookup) || !strings.Contains(err.Error(), "peer dev=") || strings.Count(err.Error(), "ino=") != 2 {
		t.Fatalf("different inodes must report both identities without a retryable lookup: %v", err)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := verifyRelabelSources(other, binds); err == nil || errors.As(err, &lookup) {
		t.Fatalf("missing local source was classified as a peer lookup: %v", err)
	}
}

func TestPodmanSELinuxOrdinaryBindsAndServiceIdentity(t *testing.T) {
	for _, bind := range []string{"/host:/mnt", "/host:/mnt:ro", "/host:/mnt:rw"} {
		if sharedCrewRelabel(bind) {
			t.Fatalf("ordinary bind triggered SELinux verification: %s", bind)
		}
	}
	if !localPodmanServiceCommand([]byte("/usr/bin/podman\x00--log-level=info\x00system\x00service\x00")) {
		t.Fatal("packaged systemd service not recognized")
	}
	if localPodmanServiceCommand([]byte("/usr/bin/podman\x00system\x00dial-stdio\x00")) {
		t.Fatal("podman forwarding process accepted as the local service")
	}
}

func TestPodmanSELinuxRefusesReplaceableSource(t *testing.T) {
	parent := t.TempDir()
	source := filepath.Join(parent, "staged")
	if err := os.WriteFile(source, nil, 0555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0777); err != nil {
		t.Fatal(err)
	}
	if err := verifyRelabelSources("/", []string{source + ":/mnt:ro,z"}); err == nil {
		t.Fatal("accepted a source that another user can replace")
	}
}

func TestPodmanSELinuxMountDiagnostics(t *testing.T) {
	proc := t.TempDir()
	for tid := 100; tid <= 132; tid++ {
		thread := filepath.Join(proc, "task", strconv.Itoa(tid))
		if err := os.MkdirAll(filepath.Join(thread, "ns"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(fmt.Sprintf("mnt:[%d]", 4000+tid), filepath.Join(thread, "ns/mnt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(proc, filepath.Join(thread, "root")); err != nil {
			t.Fatal(err)
		}
	}
	view := relabelThreadMountViews(proc)
	fields := map[string]slog.Value{}
	for _, attr := range view.Group() {
		fields[attr.Key] = attr.Value
	}
	threads := fields["threads"].Group()
	if !fields["truncated"].Bool() || len(threads) != 32 || strings.Contains(view.String(), proc) {
		t.Fatalf("unexpected namespace diagnostics: %v", fields)
	}
	for _, thread := range threads {
		tid, err := strconv.ParseUint(thread.Key, 10, 64)
		got := thread.Value.Group()
		if err != nil || len(got) != 3 || got[0].Key != "ns" || got[0].Value.Uint64() != 4000+tid {
			t.Fatalf("thread namespace not sanitized: %v", thread)
		}
	}
}

func TestPodmanSELinuxRetriesOnlyTransientAuthenticatedViewOnce(t *testing.T) {
	refusal := &relabelRefusal{ErrPodmanBindViewUnavailable}
	for _, tc := range []struct {
		name          string
		first, second error
		want          error
		calls         int
	}{
		{"recover", refusal, nil, nil, 2},
		{"still unavailable", refusal, refusal, refusal, 2},
		{"unauthenticated", &relabelRefusal{os.ErrNotExist}, nil, nil, 1},
		{"socket missing", os.ErrNotExist, nil, os.ErrNotExist, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			_, err := retryPodmanBindView(t.Context(), func(context.Context) (net.Conn, error) {
				calls++
				if calls == 1 {
					return nil, tc.first
				}
				return nil, tc.second
			})
			want := tc.want
			if tc.calls == 1 {
				want = tc.first
			}
			if calls != tc.calls || !errors.Is(err, want) {
				t.Fatalf("calls=%d, error=%v, want calls=%d, error=%v", calls, err, tc.calls, want)
			}
		})
	}
}

// silentThenPodman accepts connections, leaves the first n unanswered and
// replies to the rest with Podman headers. It is not the installed Podman, so
// a verified connection must still be refused.
func silentThenPodman(t *testing.T, n int32) (string, *atomic.Int32) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "p.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	release := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) <= n {
			<-release
			return
		}
		w.Header().Set("Libpod-Api-Version", "6.2.0")
	})}
	go srv.Serve(l)
	t.Cleanup(func() { close(release); srv.Close() })
	return socket, &calls
}

func TestPodmanSELinuxAsksASlowServiceAgain(t *testing.T) {
	timeout, pause := engineQueryTimeout, engineQueryPause
	engineQueryTimeout, engineQueryPause = 300*time.Millisecond, time.Millisecond
	t.Cleanup(func() { engineQueryTimeout, engineQueryPause = timeout, pause })
	binds := []string{"/tmp:/mnt:rw,z"}

	socket, calls := silentThenPodman(t, 1)
	conn, err := dialPodmanBinds(t.Context(), socket, binds)
	var refusal *relabelRefusal
	if conn != nil || !errors.As(err, &refusal) || calls.Load() != 2 {
		t.Fatalf("late impostor: conn=%v err=%v calls=%d", conn, err, calls.Load())
	}

	socket, calls = silentThenPodman(t, 99)
	conn, err = dialPodmanBinds(t.Context(), socket, binds)
	if conn != nil || err == nil || !strings.Contains(err.Error(), "did not answer after 3 attempts") || calls.Load() != 3 {
		t.Fatalf("silent service: conn=%v err=%v calls=%d", conn, err, calls.Load())
	}
}

// Creating a container asks about its image first. An engine that is silent
// then is not asked three more times by the create request.
func TestCreateCrewContainerAsksASilentServiceOnce(t *testing.T) {
	timeout, pause := engineQueryTimeout, engineQueryPause
	engineQueryTimeout, engineQueryPause = 300*time.Millisecond, time.Millisecond
	t.Cleanup(func() { engineQueryTimeout, engineQueryPause = timeout, pause })
	socket, calls := silentThenPodman(t, 99)
	cli, err := client.New(client.WithHost("unix://" + socket))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	_, err = CreateCrewContainer(t.Context(), cli, client.ContainerCreateOptions{
		Config:     &container.Config{Image: "test"},
		HostConfig: &container.HostConfig{Binds: []string{"/tmp:/mnt:rw,z"}, OomScoreAdj: 1},
	})
	if !errors.Is(err, ErrEngineSilent) || calls.Load() != 3 {
		t.Fatalf("err=%v after %d questions", err, calls.Load())
	}
}

func TestPodmanSELinuxLateRefusalIsFinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		refusal, calls := &relabelRefusal{os.ErrPermission}, 0
		conn, err := queryPodmanBinds(t.Context(), func(ctx context.Context) (net.Conn, error) {
			calls++
			<-ctx.Done() // the check took longer than the attempt
			return nil, refusal
		})
		if conn != nil || !errors.Is(err, refusal) || calls != 1 || strings.Contains(err.Error(), "did not answer") {
			t.Fatalf("conn=%v err=%v calls=%d", conn, err, calls)
		}
	})
}

func TestPodmanSELinuxCancellationInterruptsTheReply(t *testing.T) {
	socket, _ := silentThenPodman(t, 99)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	conn, err := dialPodmanBinds(ctx, socket, []string{"/tmp:/mnt:rw,z"})
	if conn != nil || !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Fatalf("conn=%v err=%v after %s", conn, err, time.Since(start))
	}
}

func TestPodmanSELinuxCancellationStopsRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	_, err := retryPodmanBindView(ctx, func(context.Context) (net.Conn, error) {
		calls++
		cancel()
		return nil, &relabelRefusal{ErrPodmanBindViewUnavailable}
	})
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("calls=%d error=%v", calls, err)
	}
}
