package devcontainer

import "testing"

func TestIsAllowedMountSource(t *testing.T) {
	tests := []struct {
		source string
		want   bool
	}{
		{"/var/run/docker.sock", false}, // F3: socket no longer allowed (container escape)
		{"/tmp", false},                 // host /tmp bind-mount removed — container has its own /tmp tmpfs
		{"/tmp/foo", false},             // exact-match allowlist: no /tmp prefix leniency
		{"tmp", true},                   // a volume literally named "tmp" is still a valid named volume
		{"/", false},
		{"/etc/shadow", false},
		{"/etc/passwd", false},
		{"/root/.ssh/id_rsa", false},
		{"my-volume", true},                     // named volume, no leading /
		{"/dev/fuse", true},                     // still-allowed FUSE source
		{"/var/lib/docker/overlay2/foo", false}, // F3: daemon storage no longer allowed
		{"", false},
		{"crewship-home-crew-abc123", false},  // managed volume namespace
		{"Crewship-tools-crew-abc123", false}, // case-insensitive
		{"crewship", true},                    // not the managed namespace
	}
	for _, tt := range tests {
		got := IsAllowedMountSource(tt.source)
		if got != tt.want {
			t.Errorf("IsAllowedMountSource(%q) = %v, want %v", tt.source, got, tt.want)
		}
	}
}

func TestIsReservedVolumeName(t *testing.T) {
	for _, tt := range []struct {
		source, prefix string
		want           bool
	}{
		{"crewship-svc-crew-vol-data", "", true},
		{"acme-home-crew-abc", "acme", true},
		{"acme-home-crew-abc", "", false},
		{"my-volume", "acme", false},
		{"acmevolume", "acme", false},
	} {
		if got := IsReservedVolumeName(tt.source, tt.prefix); got != tt.want {
			t.Errorf("IsReservedVolumeName(%q, %q) = %v, want %v", tt.source, tt.prefix, got, tt.want)
		}
	}
}
