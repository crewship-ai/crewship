package dockerutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/diskusage"
)

// PodmanDisk verifies the process answering libpod/info, including when
// systemd owns the listener. Never follow paths through the peer's root.
func PodmanDisk(ctx context.Context, host, root, dataDir string) (diskusage.Stats, error) {
	var zero diskusage.Stats
	if !LocalPodmanSocket(host) {
		return zero, errors.New("not a local Podman socket")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := new(net.Dialer).DialContext(ctx, "unix", strings.TrimPrefix(host, "unix://"))
	if err != nil {
		return zero, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	res, control, err := unixHTTPPeer(conn.(*net.UnixConn), "GET", "/v5.0.0/libpod/info")
	if err != nil {
		return zero, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return zero, fmt.Errorf("libpod info HTTP %d", res.StatusCode)
	}
	cred, err := peerCredentials(control)
	if err != nil {
		return zero, err
	}
	proc := fmt.Sprintf("/proc/%d/", cred.Pid)
	cmd, err := os.ReadFile(proc + "cmdline")
	if err != nil {
		return zero, err
	}
	comm, err := os.ReadFile(proc + "comm")
	if err != nil {
		return zero, err
	}
	if strings.TrimSpace(string(comm)) != "podman" || !localPodmanServiceCommand(cmd) || (cred.Uid != 0 && cred.Uid != uint32(os.Geteuid())) {
		return zero, errors.New("cannot verify local Podman service")
	}
	var info struct {
		Store struct {
			GraphRoot          string
			GraphRootAllocated uint64
		}
	}
	if err = json.NewDecoder(res.Body).Decode(&info); err != nil {
		return zero, err
	}
	if info.Store.GraphRoot != root {
		return zero, errors.New("Podman graph root mismatch")
	}
	return stablePodmanUsage(ctx, root, dataDir, info.Store.GraphRootAllocated, func() (string, string, error) {
		peer, err := os.ReadFile(proc + "mountinfo")
		if err != nil {
			return "", "", err
		}
		local, err := os.ReadFile("/proc/self/mountinfo")
		return string(peer), string(local), err
	})
}
