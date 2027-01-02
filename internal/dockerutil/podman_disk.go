package dockerutil

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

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

type podmanMounts struct {
	store, overlay, visible diskusage.Mount
}

// Podman self-binds its overlay directory. The kernel lists the resolved
// mount point, so a symlink to another volume cannot be established by the
// lexical parent alone. Require the exact child and its parent relationship.
func verifyPodmanMounts(peer, local, root, candidate string) (podmanMounts, bool) {
	store := diskusage.MountAt(peer, root)
	child := filepath.Join(root, "overlay")
	overlay := diskusage.MountAt(peer, child)
	visible := diskusage.MountAt(local, candidate)
	rel, err := filepath.Rel(store.Path, child)
	ok := err == nil && store.Device != "" && store.Device == visible.Device &&
		overlay.Path == child && overlay.Parent == store.ID && overlay.Device == store.Device &&
		overlay.Root == filepath.Join(store.Root, rel)
	return podmanMounts{store, overlay, visible}, ok
}

type mountTables func() (peer, local string, err error)

// graphRootAllocated gives size. Subtracting graphRootUsed would include
// reserved blocks. Read Bavail once and retain the verified sample.
func podmanMountUsage(root, dataDir string, total uint64, read mountTables, usage func(string) (diskusage.Stats, error)) (diskusage.Stats, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || total == 0 {
		return diskusage.Stats{}, errors.New("unknown Podman storage path or capacity")
	}
	peer, local, err := read()
	if err != nil {
		return diskusage.Stats{}, err
	}
	candidates := []string{root, "/", "/var"}
	if filepath.IsAbs(dataDir) {
		candidates = append(candidates, dataDir)
	}
	for _, candidate := range candidates {
		before, ok := verifyPodmanMounts(peer, local, root, candidate)
		if !ok {
			continue
		}
		st, err := usage(before.visible.Path)
		if err != nil || st.TotalBytes != total {
			continue
		}
		peerAfter, localAfter, err := read()
		if err != nil {
			return diskusage.Stats{}, err
		}
		after, ok := verifyPodmanMounts(peerAfter, localAfter, root, candidate)
		if !ok || after != before {
			return diskusage.Stats{}, errors.New("Podman storage mounts changed during measurement")
		}
		return st, nil
	}
	return diskusage.Stats{}, errors.New("cannot verify Podman overlay mount and filesystem capacity")
}

// Podman can temporarily switch mount namespaces during a container copy.
func stablePodmanUsage(ctx context.Context, root, dataDir string, total uint64, read mountTables) (diskusage.Stats, error) {
	for attempt := 0; ; attempt++ {
		st, err := podmanMountUsage(root, dataDir, total, read, diskusage.Usage)
		if err == nil || attempt == 2 {
			return st, err
		}
		select {
		case <-ctx.Done():
			return diskusage.Stats{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
