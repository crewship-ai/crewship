package dockerutil

import (
	"bytes"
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
	"syscall"
	"time"
)

// Probe on the connection the create request will actually use. A Unix socket
// can forward to another machine, and the listener's SO_PEERCRED may identify
// systemd. SCM_CREDENTIALS on the HTTP reply names the actual writer.
func dialPodmanBinds(ctx context.Context, socket string, binds []string) (net.Conn, error) {
	return queryPodmanBinds(ctx, func(ctx context.Context) (net.Conn, error) {
		return dialPodmanBindsOnce(ctx, socket, binds)
	})
}

func queryPodmanBinds(ctx context.Context, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	var conn net.Conn
	var refused error
	err := QueryEngine(ctx, "verify the local Podman connection", func(ctx context.Context) error {
		c, err := retryPodmanBindView(ctx, dial)
		// A refused peer or path is final, however long the check took.
		var refusal *relabelRefusal
		if errors.As(err, &refusal) {
			refused = err
			return nil
		}
		conn = c
		return err
	})
	if err == nil {
		err = refused
	}
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// Nothing has been sent to ContainerCreate yet. The retry opens a new socket
// and repeats the complete local-peer and pathname verification.
func retryPodmanBindView(ctx context.Context, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	conn, err := dial(ctx)
	if !retryablePodmanBindView(err) {
		return conn, err
	}
	timer := time.NewTimer(75 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return dial(ctx)
}

func retryablePodmanBindView(err error) bool {
	var refusal *relabelRefusal
	return errors.As(err, &refusal) && errors.Is(refusal.cause, ErrPodmanBindViewUnavailable)
}

func dialPodmanBindsOnce(ctx context.Context, socket string, binds []string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			conn.Close()
		}
	}()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	// A cancelled start must not wait for the reply.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	resp, control, err := unixHTTPPeer(conn.(*net.UnixConn), http.MethodHead, "/_ping")
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Close || resp.Header.Get("Libpod-Api-Version") == "" {
		return nil, errors.New("SELinux relabel requires a persistent local Podman connection")
	}
	if err := verifyPodmanBindPeer(control, binds); err != nil {
		return nil, &relabelRefusal{err}
	}
	if !stop() {
		return nil, ctx.Err()
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	success = true
	return conn, nil
}

func verifyPodmanBindPeer(control []byte, binds []string) error {
	cred, err := peerCredentials(control)
	if err != nil {
		return err
	}
	// Hold the process directory across all checks, including PID reuse.
	proc, err := os.Open(fmt.Sprintf("/proc/%d", cred.Pid))
	if err != nil {
		return err
	}
	defer proc.Close()
	dir := fmt.Sprintf("/proc/self/fd/%d", proc.Fd())
	installed, err := os.Stat("/usr/bin/podman")
	if err != nil {
		return fmt.Errorf("identify installed Podman for SELinux relabel: %w", err)
	}
	exe, err := os.Stat(filepath.Join(dir, "exe"))
	if err != nil || !os.SameFile(exe, installed) {
		return errors.New("SELinux relabel peer is not the installed Podman executable")
	}
	args, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return err
	}
	// A podman system dial-stdio process can itself be a forwarder.
	if !localPodmanServiceCommand(args) {
		return errors.New("SELinux relabel peer is not a local Podman system service")
	}
	if err := verifyRelabelSources(filepath.Join(dir, "root"), binds); err != nil {
		var viewFailure *podmanBindLookupError
		missingPeerView := errors.As(err, &viewFailure) && errors.Is(err, os.ErrNotExist)
		slog.Warn("Podman SELinux bind validation failed",
			"missing_peer_view", missingPeerView,
			"crewship", relabelThreadMountViews("/proc/self"),
			"podman", relabelThreadMountViews(dir))
		if missingPeerView && cred.Uid != 0 {
			return fmt.Errorf("%w: %w", ErrPodmanBindViewUnavailable, err)
		}
		return err
	}
	return nil
}

// These bounded observations are diagnostics only. A matching sibling's
// namespace never authorizes a request from a failing peer.
func relabelThreadMountViews(procDir string) slog.Value {
	const maxThreads = 32
	task, err := os.Open(filepath.Join(procDir, "task"))
	if err != nil {
		return slog.GroupValue(slog.String("status", "tasks_unavailable"))
	}
	defer task.Close()
	threads, _ := task.Readdirnames(maxThreads + 1)
	views := make([]slog.Attr, 0, min(len(threads), maxThreads))
	for _, tid := range threads[:min(len(threads), maxThreads)] {
		if _, err := strconv.ParseUint(tid, 10, 32); err != nil {
			continue
		}
		thread := filepath.Join(procDir, "task", tid)
		link, _ := os.Readlink(filepath.Join(thread, "ns/mnt"))
		ns, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(link, "mnt:["), "]"), 10, 64)
		if err != nil || link != fmt.Sprintf("mnt:[%d]", ns) {
			views = append(views, slog.String(tid, "namespace_unavailable"))
			continue
		}
		info, err := os.Stat(filepath.Join(thread, "root"))
		if err != nil {
			views = append(views, slog.Group(tid, slog.Uint64("ns", ns), slog.String("root", "unavailable")))
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			views = append(views, slog.Group(tid, slog.Uint64("ns", ns),
				slog.Uint64("root_dev", uint64(stat.Dev)), slog.Uint64("root_ino", stat.Ino)))
		}
	}
	return slog.GroupValue(slog.Bool("truncated", len(threads) > maxThreads), slog.Attr{Key: "threads", Value: slog.GroupValue(views...)})
}

// Only a lookup in the authenticated peer's view can be transient. Local
// absence, unsafe ancestors and a different existing inode still fail closed.
type podmanBindLookupError struct{ cause error }

func (e *podmanBindLookupError) Error() string { return e.cause.Error() }
func (e *podmanBindLookupError) Unwrap() error { return e.cause }

func localPodmanServiceCommand(cmdline []byte) bool {
	args := strings.Split(string(bytes.TrimSuffix(cmdline, []byte{0})), "\x00")
	// Recognize the packaged systemd unit and the default manual service.
	// Unknown forms must not authorize a host relabel.
	args = args[1:]
	if len(args) > 0 && strings.HasPrefix(args[0], "--log-level=") {
		args = args[1:]
	}
	return len(args) >= 2 && args[0] == "system" && args[1] == "service"
}

func verifyRelabelSources(serviceRoot string, binds []string) error {
	root, err := os.OpenRoot(serviceRoot)
	if err != nil {
		return &podmanBindLookupError{err}
	}
	defer root.Close()
	for _, bind := range binds {
		if !sharedCrewRelabel(bind) {
			continue
		}
		src, _, _ := strings.Cut(bind, ":")
		if !filepath.IsAbs(src) || filepath.Clean(src) != src || src == "/" {
			return fmt.Errorf("invalid SELinux relabel source %q", src)
		}
		if canonical, err := filepath.EvalSymlinks(src); err != nil || canonical != src {
			return fmt.Errorf("SELinux bind source %q no longer resolves to its approved path", src)
		}
		local, err := os.Stat(src)
		if err != nil {
			return err
		}
		// The engine opens this pathname again at start. Each parent must
		// protect its child from replacement by other host users, including
		// through a different parent in the service's mount namespace.
		for child := src; ; {
			relative := strings.TrimPrefix(child, "/")
			if relative == "" {
				relative = "."
			}
			remote, err := root.Lstat(relative)
			if err != nil {
				stat := local.Sys().(*syscall.Stat_t)
				return &podmanBindLookupError{fmt.Errorf("inspect Podman SELinux bind path %q (local dev=%d ino=%d): %w", child, stat.Dev, stat.Ino, err)}
			}
			if !os.SameFile(local, remote) {
				here, peer := local.Sys().(*syscall.Stat_t), remote.Sys().(*syscall.Stat_t)
				return fmt.Errorf("Podman sees a different SELinux bind path at %q (local dev=%d ino=%d, peer dev=%d ino=%d)", child, here.Dev, here.Ino, peer.Dev, peer.Ino)
			}
			if child == "/" {
				break
			}
			parent := filepath.Dir(child)
			info, err := os.Lstat(parent)
			if err != nil {
				return err
			}
			if !info.IsDir() || !trustedRelabelOwner(info) ||
				(info.Mode().Perm()&0022 != 0 && (info.Mode()&os.ModeSticky == 0 || !trustedRelabelOwner(local))) {
				return fmt.Errorf("SELinux bind path %q can be replaced in %q", child, parent)
			}
			child, local = parent, info
		}
	}
	return nil
}

func trustedRelabelOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || int(stat.Uid) == os.Geteuid())
}
