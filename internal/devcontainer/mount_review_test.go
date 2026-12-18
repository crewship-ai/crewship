package devcontainer

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// The container's /tmp is the runtime's own tmpfs. A configured mount may not
// cover it or sit inside it, and the save path says so rather than leaving it
// to the engine's duplicate-mount error at start.
func TestValidateMountTarget_RejectsTmp(t *testing.T) {
	for _, target := range []string{"/tmp", "/tmp/cache"} {
		if err := ValidateMountTarget("v-${devcontainerId}", target); !errors.Is(err, ErrMountTargetNotAllowed) {
			t.Errorf("target %q: err = %v, want ErrMountTargetNotAllowed", target, err)
		}
		cfg := &Config{Image: "x", Mounts: []FeatureMount{{Source: "v-${devcontainerId}", Target: target, Type: "volume"}}}
		if err := cfg.ValidateSecurity(false); !errors.Is(err, ErrMountTargetNotAllowed) {
			t.Errorf("save with target %q: err = %v, want ErrMountTargetNotAllowed", target, err)
		}
	}
	// A sibling that only shares the prefix is fine.
	if err := ValidateMountTarget("v-${devcontainerId}", "/tmpdata"); err != nil {
		t.Errorf("/tmpdata refused: %v", err)
	}
}

// The mount type follows the source: a path is a bind, a name is a volume. A
// config that says otherwise is refused at save, so what is stored is what
// runs.
func TestValidateSecurity_MountTypeMustMatchSource(t *testing.T) {
	for _, m := range []FeatureMount{
		{Source: "cache-${devcontainerId}", Target: "/mnt/cache", Type: "bind"},
		{Source: "/dev/fuse", Target: "/dev/fuse", Type: "volume"},
		{Source: "cache-${devcontainerId}", Target: "/mnt/cache", Type: "tmpfs"},
	} {
		cfg := &Config{Image: "x", Mounts: []FeatureMount{m}}
		if err := cfg.ValidateSecurity(false); !errors.Is(err, ErrMountNotAllowed) {
			t.Errorf("%+v: err = %v, want ErrMountNotAllowed", m, err)
		}
	}
	for _, m := range []FeatureMount{
		{Source: "cache-${devcontainerId}", Target: "/mnt/cache", Type: "volume"},
		{Source: "cache-${devcontainerId}", Target: "/mnt/cache"},
		{Source: "/dev/fuse", Target: "/dev/fuse", Type: "bind"},
		{Source: "/dev/fuse", Target: "/dev/fuse"},
	} {
		cfg := &Config{Image: "x", Mounts: []FeatureMount{m}}
		if err := cfg.ValidateSecurity(false); err != nil {
			t.Errorf("%+v refused: %v", m, err)
		}
	}
}

// Read-only survives the stored config and the runtime extraction.
func TestParseConfigSecurity_KeepsReadOnly(t *testing.T) {
	cfg, err := ParseBytes([]byte(`{"image":"x","mounts":[{"source":"c-${devcontainerId}","target":"/mnt/c","type":"volume","readonly":true}]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := cfg.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"readonly":true`) {
		t.Fatalf("stored config lost readonly: %s", b)
	}
	req := ParseConfigSecurity(string(b))
	rb, _ := json.Marshal(req.Mounts)
	if len(req.Mounts) != 1 || !strings.Contains(string(rb), `"readonly":true`) {
		t.Fatalf("runtime mounts = %s, want read-only", rb)
	}
}

// A config stored before the rule names a bare host volume. The start fails
// with a message that names the crew's own volume to switch to, says the old
// volume is left as it is, and points at the copy step that keeps its data.
func TestValidateRuntimeMount_LegacyRepairMessage(t *testing.T) {
	err := ValidateRuntimeMount("sec2-shared", "/mnt/sec2", "crew-a")
	if !errors.Is(err, ErrMountNotAllowed) {
		t.Fatalf("err = %v, want ErrMountNotAllowed", err)
	}
	msg := err.Error()
	for _, want := range []string{
		`"sec2-shared-${devcontainerId}"`,
		ExpandVars("sec2-shared-${devcontainerId}", "crew-a"),
		"nothing is deleted",
		"copy",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q: %s", want, msg)
		}
	}
}
