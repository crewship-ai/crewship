package dockerutil

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/diskusage"
)

// LocalPodmanSocket limits fallback probes to standard Linux Podman sockets.
// The responding service must also be identified on the connection itself.
func LocalPodmanSocket(host string) bool {
	path, ok := strings.CutPrefix(host, "unix://")
	if !ok || filepath.Clean(path) != path {
		return false
	}
	if path == "/run/podman/podman.sock" {
		return true
	}
	uid, ok := strings.CutPrefix(path, "/run/user/")
	uid, tail, _ := strings.Cut(uid, "/")
	return ok && uid != "" && strings.Trim(uid, "0123456789") == "" && tail == "podman/podman.sock"
}

// graphRootAllocated is the filesystem size. Subtracting graphRootUsed
// would include reserved blocks. Only use Bavail from a verified mount.
func podmanMountUsage(root string, total uint64, peer, local string, usage func(string) (diskusage.Stats, error)) (diskusage.Stats, error) {
	_, dev := diskusage.MountDevice(peer, root)
	if dev == "" || total == 0 {
		return diskusage.Stats{}, errors.New("unknown Podman storage device or capacity")
	}
	// ProtectHome can mask the graph root with tmpfs while the same
	// underlying filesystem remains mounted at / or /var.
	for _, candidate := range []string{root, "/", "/var", "/var/lib/crewship"} {
		mount, id := diskusage.MountDevice(local, candidate)
		if id != dev {
			continue
		}
		st, err := usage(mount)
		if err == nil && st.TotalBytes == total {
			return st, nil
		}
	}
	return diskusage.Stats{}, fmt.Errorf("no visible mount matches Podman storage device %s and capacity", dev)
}
