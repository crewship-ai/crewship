package backup

import (
	"slices"
	"testing"
)

// A record read back from a bundle keeps only the options that confine a
// container the way the runtime's default does; everything else is dropped
// and reported.
func TestSanitizeRestoredConfig_SecurityOptAllowlist(t *testing.T) {
	keep := []string{
		// What Crewship writes for crew containers on Docker and Podman.
		"no-new-privileges", "no-new-privileges:true", "no-new-privileges=true",
		"seccomp=default", "seccomp=builtin", "seccomp:builtin",
		"apparmor=docker-default", "apparmor=containers-default-0.57.4",
		// The single-sensitivity level SELinux hosts assign.
		"label=level:s0:c123,c456", "label=level:s0:c7", "label=level:s0", "label:level:s0:c1,c2",
	}
	drop := []string{
		"label=level:s0-s0:c0.c1023", "label=level:s0:c0.c1023", "label=level:s0-s15",
		"label=level:s0:c1,c2,c3",
		"label=type:container_runtime_t", "label=type:spc_t", "label=type:container_t",
		"label=user:system_u", "label=role:system_r", "label=disable", "label=nested",
		"unmask=ALL", "unmask=/proc/kcore", "mask=/proc/acpi", "proc-opts=subset=pid",
		"systempaths=unconfined", "seccomp=unconfined", "apparmor=unconfined",
		"apparmor=my-profile", `seccomp={"defaultAction":"SCMP_ACT_ALLOW"}`, "seccomp=/etc/profile.json",
		"no-new-privileges=false", "privileged", "",
	}
	in := EnvironmentConfig{SecurityOpt: append(slices.Clone(keep), drop...)}
	out, dropped := SanitizeRestoredConfig(in)
	if !slices.Equal(out.SecurityOpt, keep) {
		t.Errorf("kept = %q, want %q", out.SecurityOpt, keep)
	}
	var details []string
	for _, d := range dropped {
		if d.Kind != UnsafeSecurityOpt {
			t.Errorf("dropped %q as %q, want %q", d.Detail, d.Kind, UnsafeSecurityOpt)
		}
		details = append(details, d.Detail)
	}
	if !slices.Equal(details, drop) {
		t.Errorf("reported = %q, want %q", details, drop)
	}
}
