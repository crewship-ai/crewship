package diskusage

import "testing"

func TestCoveringMount(t *testing.T) {
	const info = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
30 22 8:2 / /var/lib rw,relatime shared:2 - ext4 /dev/sda2 rw
31 30 8:3 / /var/lib/containerd\040data rw,relatime shared:3 - xfs /dev/sda3 rw
32 22 0:5 / /var/lib-other rw - tmpfs tmpfs rw`
	for path, want := range map[string]string{
		"/var/lib/containerd/io.containerd.snapshotter.v1.overlayfs": "/var/lib",
		"/var/lib/containerd data/snapshots":                         "/var/lib/containerd data",
		"/var/lib-other/x":                                           "/var/lib-other",
		"/var/lib":                                                   "/var/lib",
		"/srv":                                                       "/",
		"relative/path":                                              "",
	} {
		if got := CoveringMount(info, path); got != want {
			t.Errorf("CoveringMount(%q) = %q, want %q", path, got, want)
		}
	}
}
