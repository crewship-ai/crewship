package docker

import "testing"

// Podman's compat API reports its file-backed store as "overlay" with the
// graph root as DockerRootDir; the build storage check and image reclaim
// must be able to measure it.
func TestClassicImageStoreMeasuresPodmanOverlay(t *testing.T) {
	podman := DaemonStorageInfo{RootDir: "/var/lib/containers/storage", Driver: "overlay",
		DriverStatus: [][2]string{{"Backing Filesystem", "extfs"}, {"Supports d_type", "true"}}}
	if !podman.ClassicImageStore() {
		t.Fatal("Podman overlay store not measurable")
	}
	snapshotter := DaemonStorageInfo{Driver: "overlay", DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}}
	if snapshotter.ClassicImageStore() {
		t.Fatal("containerd snapshotter treated as measurable")
	}
}
