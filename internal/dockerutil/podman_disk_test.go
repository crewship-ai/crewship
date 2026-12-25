package dockerutil

import (
	"testing"

	"github.com/crewship-ai/crewship/internal/diskusage"
)

func TestPodmanDiskMount(t *testing.T) {
	const peer = "1 0 0:35 /root / rw\n2 1 0:35 /home /home rw"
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
			s, err := podmanMountUsage("/home/user/storage", 100, peer, tc.mounts, func(path string) (diskusage.Stats, error) {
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
