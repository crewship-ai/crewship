package dockerutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/diskusage"
)

func TestPodmanDiskMount(t *testing.T) {
	const peer = "1 0 0:35 /root / rw\n2 1 0:35 /home /home rw\n5 2 0:35 /home/user/storage/overlay /home/user/storage/overlay rw"
	const local = "3 0 0:35 /root / rw\n4 3 0:67 / /home rw"
	for _, tc := range []struct {
		name, mounts string
		total        uint64
		ok           bool
	}{
		{"masked home", local, 100, true}, {"private root", "5 0 0:35 / / rw", 100, true},
		{"other device", "5 0 8:1 / / rw", 100, false}, {"missing", "", 100, false}, {"quota", local, 50, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := podmanMountUsage("/home/user/storage", "", 100, func() (string, string, error) { return peer, tc.mounts, nil }, func(path string) (diskusage.Stats, error) {
				if path != "/" {
					t.Fatal(path)
				}
				return diskusage.Stats{Path: path, TotalBytes: tc.total, UsedBytes: 80, FreeBytes: 7}, nil
			})
			if (err == nil) != tc.ok || tc.ok && s.FreeBytes != 7 {
				t.Fatalf("%+v %v", s, err)
			}
		})
	}
}

func TestPodmanDiskConfiguredDataMount(t *testing.T) {
	const root = "/home/user/storage"
	const peer = "1 0 8:2 / / rw\n2 1 8:2 /home/user/storage/overlay /home/user/storage/overlay rw"
	const local = "3 0 8:1 / / rw\n4 3 8:2 /data /srv/custom rw"
	for _, tc := range []struct {
		name, dataDir, after string
		ok                   bool
	}{
		{"configured", "/srv/custom/instance", local, true},
		{"unknown", "", local, false},
		{"other device", "/srv/other", local, false},
		{"remounted", "/srv/custom/instance", strings.Replace(local, "4 3 ", "5 3 ", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			st, err := podmanMountUsage(root, tc.dataDir, 100, func() (string, string, error) {
				reads++
				if reads == 1 {
					return peer, local, nil
				}
				return peer, tc.after, nil
			}, func(path string) (diskusage.Stats, error) {
				if path != "/srv/custom" {
					t.Fatalf("unexpected probe of %q", path)
				}
				return diskusage.Stats{Path: path, TotalBytes: 100, FreeBytes: 7}, nil
			})
			if (err == nil) != tc.ok || tc.ok && (reads != 2 || st.FreeBytes != 7) || !tc.ok && st.TotalBytes != 0 {
				t.Fatalf("reads=%d result=%+v err=%v", reads, st, err)
			}
		})
	}
}

func TestLocalPodmanSocket(t *testing.T) {
	for host, want := range map[string]bool{
		"unix:///run/podman/podman.sock":           true,
		"unix:///run/user/1001/podman/podman.sock": true,
		"unix:///run/user/../podman/podman.sock":   false,
		"unix:///run/user/demo/podman/podman.sock": false,
		"unix:///var/run/docker.sock":              false,
		"tcp://example.org/run/podman/podman.sock": false,
	} {
		if LocalPodmanSocket(host) != want {
			t.Errorf("%s want %t", host, want)
		}
	}
}

func TestPodmanDiskRequiresStableOverlay(t *testing.T) {
	const root = "/var/lib/containers/storage"
	const host = "29 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw"
	const peer = host + "\n60 29 8:1 " + root + "/overlay " + root + "/overlay rw - ext4 /dev/sda1 rw"
	const container = "455 383 0:55 / / rw,relatime - overlay overlay rw"
	for _, tc := range []struct {
		name, first, last, localAfter string
		ok                            bool
	}{
		{"stable", peer, peer, host, true},
		{"container root", container, container, host, false},
		{"missing bind", host, host, host, false},
		{"peer switched", peer, container, host, false},
		{"local remounted", peer, peer, strings.Replace(host, "29 ", "91 ", 1), false},
		{"replaced overlay", peer, strings.Replace(peer, "60 ", "61 ", 1), host, false},
		{"other parent", strings.Replace(peer, "60 29", "60 27", 1), peer, host, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, calls := 0, 0
			st, err := podmanMountUsage(root, "", 100, func() (string, string, error) {
				reads++
				if reads == 1 {
					return tc.first, host, nil
				}
				return tc.last, tc.localAfter, nil
			}, func(p string) (diskusage.Stats, error) {
				calls++
				return diskusage.Stats{Path: p, TotalBytes: 100, FreeBytes: 7}, nil
			})
			if (err == nil) != tc.ok || tc.ok && (calls != 1 || st.FreeBytes != 7) || !tc.ok && st.TotalBytes != 0 {
				t.Fatalf("calls=%d result=%+v err=%v", calls, st, err)
			}
		})
	}
}

func TestPodmanDiskSymlinkToSameSizeVolume(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "other")
	if err := os.MkdirAll(filepath.Join(target, "overlay"), 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "storage")
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	child, err := filepath.EvalSymlinks(filepath.Join(root, "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	const host = "1 0 8:1 / / rw"
	peer := host + "\n2 1 8:2 / " + target + " rw\n3 2 8:2 /overlay " + child + " rw"
	_, err = podmanMountUsage(root, "", 100, func() (string, string, error) { return peer, host, nil }, func(p string) (diskusage.Stats, error) {
		t.Errorf("measured unverified mount %q", p)
		return diskusage.Stats{TotalBytes: 100}, nil
	})
	if err == nil {
		t.Fatal("accepted lexical parent of symlink")
	}
}

func TestPodmanDiskRetryBound(t *testing.T) {
	const container = "455 383 0:55 / / rw,relatime - overlay overlay rw"
	reads := 0
	_, err := stablePodmanUsage(t.Context(), "/var/lib/containers/storage", "", 100, func() (string, string, error) {
		reads++
		return container, container, nil
	})
	if err == nil || reads != 3 {
		t.Fatalf("reads=%d error=%v", reads, err)
	}
}
