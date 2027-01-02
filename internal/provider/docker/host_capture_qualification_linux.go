//go:build linux

package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/provider"
)

const hostStopProbeProtocol = "crewship-run-stop-process-v1"

// QualifyHostCapture runs before a protected claim or workload exec. Old or
// unqualified readonly helper binds use the legacy transport; daemon/inspection
// errors refuse admission rather than silently downgrade a qualified runtime.
func (p *Provider) QualifyHostCapture(ctx context.Context, containerID string) (provider.HostCapture, error) {
	if !p.SupportsHostCapture() || p.cfg.SidecarBinaryPath == "" {
		return provider.HostCapture{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	inspected, err := p.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return provider.HostCapture{}, err
	}
	c := inspected.Container
	if c.State == nil || !c.State.Running || c.ID == "" || c.Image == "" || c.State.StartedAt == "" {
		return provider.HostCapture{}, errors.New("host capture qualification requires a running immutable container")
	}
	trusted, err := filepath.EvalSymlinks(p.cfg.SidecarBinaryPath)
	if errors.Is(err, os.ErrNotExist) {
		return provider.HostCapture{}, nil
	}
	if err != nil {
		return provider.HostCapture{}, err
	}
	if !trustedHostHelperPath(trusted) {
		return provider.HostCapture{}, nil
	}
	bound := false
	for _, m := range c.Mounts {
		if m.Destination != "/usr/local/bin/crewship-sidecar" {
			continue
		}
		if m.Type != mount.TypeBind || m.RW {
			return provider.HostCapture{}, nil
		}
		source, err := filepath.EvalSymlinks(m.Source)
		if err != nil {
			return provider.HostCapture{}, err
		}
		if source != trusted {
			return provider.HostCapture{}, nil
		}
		bound = true
	}
	if !bound {
		return provider.HostCapture{}, nil
	}
	sourceBefore, err := os.Stat(trusted)
	if err != nil {
		return provider.HostCapture{}, err
	}
	f, err := os.Open(trusted)
	if err != nil {
		return provider.HostCapture{}, err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, f)
	closeErr := f.Close()
	if err = errors.Join(copyErr, closeErr); err != nil {
		return provider.HostCapture{}, err
	}
	expected := hex.EncodeToString(hash.Sum(nil))
	probe, err := p.Exec(ctx, provider.ExecConfig{ContainerID: c.ID, User: "1001:1001", Cmd: []string{"/usr/local/bin/crewship-sidecar", "--host-capture-probe-v1"}})
	if err != nil {
		return provider.HostCapture{}, err
	}
	data, readErr := io.ReadAll(io.LimitReader(probe.Reader, 257))
	closeErr = probe.Reader.Close()
	if err = errors.Join(readErr, closeErr); err != nil {
		return provider.HostCapture{}, err
	}
	code, err := provider.WaitExecExit(ctx, p, probe.ExecID, 5*time.Second)
	if err != nil {
		return provider.HostCapture{}, err
	}
	fresh, err := p.client.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
	if err != nil {
		return provider.HostCapture{}, err
	}
	if fresh.Container.State == nil || !fresh.Container.State.Running || fresh.Container.ID != c.ID || fresh.Container.Image != c.Image || fresh.Container.State.StartedAt != c.State.StartedAt {
		return provider.HostCapture{}, errors.New("container identity changed during host capture qualification")
	}
	if code != 0 || len(data) > 256 {
		p.explainCaptureRefusal(c.ID, c.State.StartedAt, code, data)
		return provider.HostCapture{}, nil
	}
	sourceAfter, err := os.Stat(trusted)
	if err != nil {
		return provider.HostCapture{}, err
	}
	if !os.SameFile(sourceBefore, sourceAfter) || !sourceBefore.ModTime().Equal(sourceAfter.ModTime()) || sourceBefore.Size() != sourceAfter.Size() {
		return provider.HostCapture{}, errors.New("host helper source changed during qualification")
	}
	return captureProbeAnswer(data, expected), nil
}

// captureProbeAnswer reads what the helper in the container said of itself. A
// container that outlived an upgrade still holds the older helper: that one has
// another digest and names no session, so its runs take the legacy transport.
func captureProbeAnswer(data []byte, digest string) provider.HostCapture {
	fields := strings.Fields(string(data))
	if len(fields) != 3 || fields[0] != hostStopProbeProtocol || fields[1] != digest {
		return provider.HostCapture{}
	}
	switch fields[2] {
	case provider.CaptureLeadsSession:
		return provider.HostCapture{Qualified: true}
	case provider.CaptureStartsSession:
		return provider.HostCapture{Qualified: true, StartSession: true}
	}
	return provider.HostCapture{}
}

// explainCaptureRefusal says once for each start of a container why its runs are
// not captured: a restart of the server then loses a reply in progress, and an
// administrator looks for the reason here.
func (p *Provider) explainCaptureRefusal(containerID, startedAt string, code int, output []byte) {
	if _, said := p.captureRefused.LoadOrStore(containerID+" "+startedAt, true); said || p.logger == nil {
		return
	}
	reason := strings.TrimSpace(strings.ToValidUTF8(string(output[:min(len(output), 256)]), ""))
	p.logger.Warn("agent output is not kept through a server restart in this container", "container_id", containerID, "exit_code", code, "reason", reason)
}

// The mounted binary and each canonical ancestor must be controlled by the
// controller/root. Root-owned sticky /tmp permits private fixture/install dirs.
func trustedHostHelperPath(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (stat.Uid != 0 && stat.Uid != uint32(os.Geteuid())) || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		if info.Mode().Perm()&0022 != 0 && !(stat.Uid == 0 && info.IsDir() && info.Mode()&os.ModeSticky != 0) {
			return false
		}
		if current == path {
			if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
				return false
			}
		} else if !info.IsDir() {
			return false
		}
		if current == filepath.Dir(current) {
			return true
		}
	}
}
