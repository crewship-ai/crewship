package devcontainer

import (
	"errors"
	"strings"
	"testing"
)

func TestIsAllowedMountSource(t *testing.T) {
	tests := []struct {
		source string
		want   bool
	}{
		{"/var/run/docker.sock", false}, // F3: socket no longer allowed (container escape)
		{"/tmp", false},                 // host /tmp bind-mount removed — container has its own /tmp tmpfs
		{"/tmp/foo", false},             // exact-match allowlist: no /tmp prefix leniency
		{"tmp", false},                  // a bare volume name attaches whatever host volume has it
		{"tmp-${devcontainerId}", true}, // the crew's own volume
		{"/", false},
		{"/etc/shadow", false},
		{"/etc/passwd", false},
		{"/root/.ssh/id_rsa", false},
		{"my-volume", false},                  // bare named volume: not the crew's own
		{"docker_crewship-db", false},         // a Compose install's database volume
		{"docker_crewship-data", false},       // a Compose install's data volume
		{"my-volume-${devcontainerId}", true}, // crew volume
		{"${devcontainerId}", true},           // the bare id is a crew volume too
		{"${devcontainerId}-x", false},        // the id must end the name
		{"a-${devcontainerId}-${devcontainerId}", false},
		{"../x-${devcontainerId}", false},
		{"crewship-home-${devcontainerId}", false}, // managed namespace
		{"/dev/fuse", true},                        // still-allowed FUSE source
		{"/var/lib/docker/overlay2/foo", false},    // F3: daemon storage no longer allowed
		{"", false},
		{"crewship-home-crew-abc123", false},  // managed volume namespace
		{"Crewship-tools-crew-abc123", false}, // case-insensitive
		{"crewship-${devcontainerId}", false}, // managed namespace once expanded
		{"crewship${devcontainerId}", true},   // not the managed namespace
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

func TestIsCrewVolumeName(t *testing.T) {
	own := ExpandVars("data-${devcontainerId}", "crew-a")
	other := ExpandVars("data-${devcontainerId}", "crew-b")
	for _, tt := range []struct {
		source, crew string
		want         bool
	}{
		{own, "crew-a", true},
		{other, "crew-a", false}, // another crew's (and maybe another workspace's) volume
		{own, "crew-b", false},
		{"data", "crew-a", false},
		{"docker_crewship-db", "crew-a", false},
		{"data-${devcontainerId}", "crew-a", false}, // unexpanded
		{own, "", false},
		{"crewship-home-" + devcontainerIDFor("crew-a"), "crew-a", false},
	} {
		if got := IsCrewVolumeName(tt.source, tt.crew); got != tt.want {
			t.Errorf("IsCrewVolumeName(%q, %q) = %v, want %v", tt.source, tt.crew, got, tt.want)
		}
	}
}

func TestValidateMountTarget(t *testing.T) {
	for _, tt := range []struct {
		source, target string
		ok             bool
	}{
		{"v-${devcontainerId}", "/mnt/data", true},
		{"v-${devcontainerId}", "/var/lib/docker", true},
		{"v-${devcontainerId}", "/data", true},
		{"v-${devcontainerId}", "/home/vscode/.minikube", true},
		{"/dev/fuse", "/dev/fuse", true},
		{"/dev/fuse", "/dev/other", false},
		{"v-${devcontainerId}", "/", false},
		{"v-${devcontainerId}", "", false},
		{"v-${devcontainerId}", "mnt", false},
		{"v-${devcontainerId}", "/mnt/../secrets", false},
		{"v-${devcontainerId}", "/mnt/", false},
		{"v-${devcontainerId}", "/secrets", false},
		{"v-${devcontainerId}", "/secrets/agent", false},
		{"v-${devcontainerId}", "/workspace", false},
		{"v-${devcontainerId}", "/workspace/sub", false},
		{"v-${devcontainerId}", "/output", false},
		{"v-${devcontainerId}", "/crew", false},
		{"v-${devcontainerId}", "/home/agent", false},
		{"v-${devcontainerId}", "/home", false}, // contains /home/agent
		{"v-${devcontainerId}", "/opt", false},  // contains /opt/crew-tools
		{"v-${devcontainerId}", "/opt/crew-tools", false},
		{"v-${devcontainerId}", "/usr/local/bin", false},
		{"v-${devcontainerId}", "/etc", false},
		{"v-${devcontainerId}", "/proc/self", false},
		{"v-${devcontainerId}", "/var/run", false},
		{"v-${devcontainerId}", "/var", false},
	} {
		err := ValidateMountTarget(tt.source, tt.target)
		if (err == nil) != tt.ok {
			t.Errorf("ValidateMountTarget(%q, %q) = %v, want ok=%v", tt.source, tt.target, err, tt.ok)
		}
		if err != nil && !errors.Is(err, ErrMountTargetNotAllowed) {
			t.Errorf("ValidateMountTarget(%q, %q) = %v, want ErrMountTargetNotAllowed", tt.source, tt.target, err)
		}
	}
}

func TestValidateRuntimeMount(t *testing.T) {
	own := ExpandVars("data-${devcontainerId}", "crew-a")
	if err := ValidateRuntimeMount(own, "/mnt/data", "crew-a"); err != nil {
		t.Fatalf("own crew volume refused: %v", err)
	}
	if err := ValidateRuntimeMount("/dev/fuse", "/dev/fuse", "crew-a"); err != nil {
		t.Fatalf("allowlisted device refused: %v", err)
	}
	// A config stored before the rule, a volume of another crew, and a
	// Compose install's database volume all fail closed with a reason.
	for _, source := range []string{"sec2-shared", ExpandVars("data-${devcontainerId}", "crew-b"), "docker_crewship-db", "data-${devcontainerId}"} {
		err := ValidateRuntimeMount(source, "/mnt/data", "crew-a")
		if !errors.Is(err, ErrMountNotAllowed) {
			t.Errorf("ValidateRuntimeMount(%q) = %v, want ErrMountNotAllowed", source, err)
		} else if !strings.Contains(err.Error(), CrewVolumeToken) {
			t.Errorf("error for %q does not say how to fix it: %v", source, err)
		}
	}
	if err := ValidateRuntimeMount(own, "/secrets", "crew-a"); !errors.Is(err, ErrMountTargetNotAllowed) {
		t.Errorf("target /secrets = %v, want ErrMountTargetNotAllowed", err)
	}
}

func TestLooksLikeCrewVolumeName(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{ExpandVars("cache-${devcontainerId}", "crew2"), true},
		{"cache-0123456789abcdef", true},
		{"cache-0123456789ABCDEF", false},
		{"cache0123456789abcdef", false},
		{"-0123456789abcdef", false},
		{"pgdata", false},
		{"crewship-home-0123456789abcdef", false},
	} {
		if got := LooksLikeCrewVolumeName(tc.name); got != tc.want {
			t.Errorf("LooksLikeCrewVolumeName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
