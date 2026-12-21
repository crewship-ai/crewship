package devcontainer

import (
	"encoding/json"
	"errors"
	"testing"
)

// config_security_test.go covers the #1380 top-level container-privilege
// controls: parsing, persistence through canonicalMap (the bug was that these
// keys were parsed-and-discarded), save-time validation, and the filtered
// runtime extraction.

func TestParseBytes_TopLevelSecurityParsed(t *testing.T) {
	cfg, err := ParseBytes([]byte(`{
		"image":"debian:bookworm-slim",
		"privileged":true,
		"init":true,
		"capAdd":["NET_BIND_SERVICE"],
		"mounts":[{"source":"/dev/fuse","target":"/dev/fuse","type":"bind"}]
	}`))
	if err != nil {
		t.Fatalf("ParseBytes: %v", err)
	}
	if !cfg.Privileged {
		t.Error("privileged not parsed")
	}
	if !cfg.Init {
		t.Error("init not parsed")
	}
	if len(cfg.CapAdd) != 1 || cfg.CapAdd[0] != "NET_BIND_SERVICE" {
		t.Errorf("capAdd = %v", cfg.CapAdd)
	}
	if len(cfg.Mounts) != 1 || cfg.Mounts[0].Source != "/dev/fuse" {
		t.Errorf("mounts = %v", cfg.Mounts)
	}
}

// The pre-#1380 bug: EnsureAgentUser re-marshals the Config, and canonicalMap
// dropped the security keys — so a create that triggered auto-inject silently
// discarded privileged/capAdd/mounts. Guard against regression.
func TestCanonicalMap_PersistsSecurityKeys(t *testing.T) {
	cfg := &Config{
		Image:      "debian:bookworm-slim",
		Privileged: true,
		Init:       true,
		CapAdd:     []string{"NET_BIND_SERVICE"},
		Mounts:     []FeatureMount{{Source: "/dev/fuse", Target: "/dev/fuse", Type: "bind"}},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back["privileged"] != true {
		t.Errorf("privileged dropped from canonical form: %s", data)
	}
	if back["init"] != true {
		t.Errorf("init dropped: %s", data)
	}
	if _, ok := back["capAdd"]; !ok {
		t.Errorf("capAdd dropped: %s", data)
	}
	if _, ok := back["mounts"]; !ok {
		t.Errorf("mounts dropped: %s", data)
	}
}

// Runtime-only fields must not perturb the provisioning hash (flipping
// privileged should not force a full image rebuild).
func TestHash_IgnoresSecurityKeys(t *testing.T) {
	base := &Config{Image: "debian:bookworm-slim"}
	priv := &Config{Image: "debian:bookworm-slim", Privileged: true, Init: true,
		CapAdd: []string{"NET_BIND_SERVICE"}, Mounts: []FeatureMount{{Source: "/dev/fuse", Target: "/dev/fuse"}}}
	if base.Hash() != priv.Hash() {
		t.Errorf("hash changed by runtime-only security keys: %s vs %s", base.Hash(), priv.Hash())
	}
}

func TestValidateSecurity(t *testing.T) {
	// The workspace flag decides here; the server setting is covered in
	// privileged_policy_test.go.
	SetPrivilegedCrewsAllowed(true)
	t.Cleanup(func() { SetPrivilegedCrewsAllowed(false) })
	tests := []struct {
		name      string
		cfg       *Config
		allowPriv bool
		wantErr   error
	}{
		{"privileged without flag", &Config{Image: "x", Privileged: true}, false, ErrPrivilegedNotAllowed},
		{"privileged with flag", &Config{Image: "x", Privileged: true}, true, nil},
		{"allowed cap", &Config{Image: "x", CapAdd: []string{"NET_BIND_SERVICE"}}, false, nil},
		{"allowed cap CAP_ form", &Config{Image: "x", CapAdd: []string{"cap_net_bind_service"}}, false, nil},
		{"disallowed cap", &Config{Image: "x", CapAdd: []string{"SYS_ADMIN"}}, false, ErrCapabilityNotAllowed},
		{"allowed mount", &Config{Image: "x", Mounts: []FeatureMount{{Source: "/dev/fuse", Target: "/dev/fuse"}}}, false, nil},
		{"disallowed mount", &Config{Image: "x", Mounts: []FeatureMount{{Source: "/var/run/docker.sock", Target: "/x"}}}, false, ErrMountNotAllowed},
		{"host path mount", &Config{Image: "x", Mounts: []FeatureMount{{Source: "/etc", Target: "/x"}}}, false, ErrMountNotAllowed},
		{"crew volume", &Config{Image: "x", Mounts: []FeatureMount{{Source: "cache-${devcontainerId}", Target: "/mnt/cache", Type: "volume"}}}, false, nil},
		{"bare named volume", &Config{Image: "x", Mounts: []FeatureMount{{Source: "sec2-shared", Target: "/mnt/sec2", Type: "volume"}}}, false, ErrMountNotAllowed},
		{"compose database volume", &Config{Image: "x", Mounts: []FeatureMount{{Source: "docker_crewship-db", Target: "/x", Type: "volume"}}}, false, ErrMountNotAllowed},
		{"compose data volume", &Config{Image: "x", Mounts: []FeatureMount{{Source: "crewship_crewship-data", Target: "/x", Type: "volume"}}}, false, ErrMountNotAllowed},
		{"anonymous-looking volume", &Config{Image: "x", Mounts: []FeatureMount{{Source: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Target: "/x", Type: "volume"}}}, false, ErrMountNotAllowed},
		{"target over secrets", &Config{Image: "x", Mounts: []FeatureMount{{Source: "cache-${devcontainerId}", Target: "/secrets", Type: "volume"}}}, false, ErrMountTargetNotAllowed},
		{"target over system bin", &Config{Image: "x", Mounts: []FeatureMount{{Source: "cache-${devcontainerId}", Target: "/usr/local/bin", Type: "volume"}}}, false, ErrMountTargetNotAllowed},
		{"target over workspace", &Config{Image: "x", Mounts: []FeatureMount{{Source: "cache-${devcontainerId}", Target: "/workspace", Type: "volume"}}}, false, ErrMountTargetNotAllowed},
		{"presence loader var in containerEnv", &Config{Image: "x", ContainerEnv: map[string]string{"LD_SHOW_AUXV": "1"}}, false, ErrLoaderEnvNotAllowed},
		{"trace loader var in containerEnv", &Config{Image: "x", ContainerEnv: map[string]string{"LD_TRACE_LOADED_OBJECTS": ""}}, false, ErrLoaderEnvNotAllowed},
		{"prelink trace var in containerEnv", &Config{Image: "x", ContainerEnv: map[string]string{"LD_TRACE_PRELINKING": "1"}}, true, ErrLoaderEnvNotAllowed},
		// Security review 6, finding 6: the wrapper Env neutralises these for
		// privileged steps (internal/dockerutil, Linux test), so a crew may
		// keep them for its own tools.
		{"LD_LIBRARY_PATH in containerEnv", &Config{Image: "x", ContainerEnv: map[string]string{"LD_LIBRARY_PATH": "/opt/oracle/instantclient"}}, false, nil},
		{"LD_PRELOAD in containerEnv", &Config{Image: "x", ContainerEnv: map[string]string{"LD_PRELOAD": "/usr/lib/libjemalloc.so.2"}}, false, nil},
		{"C library tuning in containerEnv", &Config{Image: "x", ContainerEnv: map[string]string{"GCONV_PATH": "/w", "LOCALDOMAIN": "corp", "RES_OPTIONS": "ndots:2", "MALLOC_ARENA_MAX": "2", "LD_AUDIT": "/usr/lib/x.so"}}, false, nil},
		{"plain containerEnv", &Config{Image: "x", ContainerEnv: map[string]string{"APP_MODE": "x", "LANGUAGE": "en", "ENV": "prod"}}, false, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.ValidateSecurity(tc.allowPriv)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("want nil, got %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestParseConfigSecurity_FiltersUnsafe(t *testing.T) {
	// A tampered stored blob: privileged plus a disallowed cap and mount. The
	// runtime extraction must keep privileged/init but drop the unlisted
	// cap/mount (defense in depth — the save gate already rejects these, but a
	// direct-DB tamper must not smuggle them into the HostConfig).
	req := ParseConfigSecurity(`{
		"image":"x",
		"privileged":true,
		"init":true,
		"capAdd":["NET_BIND_SERVICE","SYS_ADMIN"],
		"mounts":[
			{"source":"/dev/fuse","target":"/dev/fuse"},
			{"source":"/var/run/docker.sock","target":"/var/run/docker.sock"}
		]
	}`)
	if !req.Privileged || !req.Init {
		t.Errorf("privileged/init not honoured: %+v", req)
	}
	if len(req.CapAdd) != 1 || req.CapAdd[0] != "NET_BIND_SERVICE" {
		t.Errorf("capAdd not filtered to allowlist: %v", req.CapAdd)
	}
	if len(req.Mounts) != 1 || req.Mounts[0].Source != "/dev/fuse" {
		t.Errorf("mounts not filtered to allowlist: %v", req.Mounts)
	}
}

func TestParseConfigSecurity_EmptyAndMalformed(t *testing.T) {
	if got := ParseConfigSecurity(""); got.Privileged || len(got.CapAdd) > 0 {
		t.Errorf("empty blob should yield zero value, got %+v", got)
	}
	if got := ParseConfigSecurity(`{not json`); got.Privileged {
		t.Errorf("malformed blob should fail closed (non-privileged), got %+v", got)
	}
}

// A config stored before named volumes had to be crew-owned keeps its bare
// volume mount through the runtime extraction: dropping it would start the
// crew without it and without a reason. The provider refuses it instead
// (ValidateRuntimeMount), which fails the start with an explanation.
func TestParseConfigSecurity_KeepsVolumeMountsForTheRuntimeCheck(t *testing.T) {
	req := ParseConfigSecurity(`{"image":"x","mounts":[
		{"source":"sec2-shared","target":"/mnt/sec2","type":"volume"},
		{"source":"/etc","target":"/x"}
	]}`)
	if len(req.Mounts) != 1 || req.Mounts[0].Source != "sec2-shared" {
		t.Fatalf("mounts = %+v, want only the named volume", req.Mounts)
	}
}

func TestMergeConfigSecurity(t *testing.T) {
	if got := MergeConfigSecurity(nil, `{"image":"x"}`); got != nil {
		t.Fatalf("no controls: got %+v, want nil", got)
	}
	got := MergeConfigSecurity(&AggregatedRequirements{Mounts: []FeatureMount{{Source: "f-${devcontainerId}", Target: "/var/lib/docker"}}},
		`{"image":"x","privileged":true,"capAdd":["NET_BIND_SERVICE"],"mounts":[{"source":"c-${devcontainerId}","target":"/mnt/c","type":"volume"}]}`)
	if got == nil || !got.Privileged || len(got.CapAdd) != 1 || len(got.Mounts) != 2 || got.Mounts[1].Target != "/mnt/c" {
		t.Fatalf("merged = %+v", got)
	}
}
