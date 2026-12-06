package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
)

// presenceLoaderImage answers every image inspect with an ENV that sets a
// presence-only loader variable (as a custom image or a baked containerEnv
// could).
func presenceLoaderImage(int) (string, int) {
	return `{"Id":"sha256:cov","RepoDigests":[],"Config":{"Env":["PATH=/home/agent/.local/bin:/usr/bin:/bin","LD_TRACE_LOADED_OBJECTS=1"]}}`, 200
}

// assertConfinedHelper checks a root helper container starts with the
// confined-exec environment and an absolute shell: the image ENV carries the
// crew's containerEnv, so its PATH, LD_PRELOAD or LD_AUDIT could otherwise
// run a file from the agent's home as root (security review 7, finding 2).
func assertConfinedHelper(t *testing.T, name, user string, env, entrypoint []string) {
	t.Helper()
	if user != "0:0" {
		t.Fatalf("%s: user %q, want 0:0", name, user)
	}
	if !slices.Equal(env, dockerutil.PrivilegedExecWrapperEnv()) {
		t.Fatalf("%s: Env = %v, want the privileged wrapper env", name, env)
	}
	for _, want := range []string{"PATH=" + dockerutil.PrivilegedExecPath, "LD_PRELOAD=", "LD_AUDIT=", "LD_LIBRARY_PATH=", "GCONV_PATH=", "GLIBC_TUNABLES=", "SHELLOPTS=", "BASHOPTS="} {
		if !slices.Contains(env, want) {
			t.Fatalf("%s: Env lacks %q: %v", name, want, env)
		}
	}
	if len(entrypoint) < 2 || !slices.Equal(entrypoint[:len(entrypoint)-1], dockerutil.PrivilegedHelperCommand("/bin/sh", "-c")) {
		t.Fatalf("%s: entrypoint %v, want a confined /bin/sh", name, entrypoint)
	}
}

func TestOwnershipHelper_StartsWithConfinedEnv(t *testing.T) {
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))
	p.detected.Runtime = "docker"
	if err := p.fixBindMountOwnership(context.Background(), "crew-image", crewDirs{}, []string{"home"}); err != nil {
		t.Fatalf("ownership helper: %v", err)
	}
	if len(f.creates) != 1 {
		t.Fatalf("creates = %d, want the one ownership helper", len(f.creates))
	}
	c := f.creates[0]
	assertConfinedHelper(t, "ownership helper", c.User, c.Env, c.Entrypoint)
}

func TestOwnershipHelper_RefusesPresenceLoaderImage(t *testing.T) {
	for _, rt := range []string{"docker", "podman"} {
		f := &covRT{imgInspectFn: presenceLoaderImage}
		p := f.provider(t, covRTConfig(t))
		p.detected.Runtime = rt
		err := p.fixBindMountOwnership(context.Background(), "crew-image", crewDirs{}, []string{"home"})
		if !errors.Is(err, dockerutil.ErrPresenceLoaderEnv) {
			t.Fatalf("%s: err = %v, want ErrPresenceLoaderEnv", rt, err)
		}
		if len(f.creates) != 0 {
			t.Fatalf("%s: helper created despite the refusal", rt)
		}
	}
}

func TestLegacyHomeCopyHelper_StartsWithConfinedEnv(t *testing.T) {
	f := &covRT{}
	p := f.provider(t, covRTConfig(t))
	_ = p.migrateLegacyVolume(context.Background(), "legacy-home", "target-home", "crew-image")
	if len(f.creates) == 0 {
		t.Fatal("copy helper not created")
	}
	c := f.creates[0]
	if c.Image != "sha256:cov" {
		t.Fatalf("copy image = %q", c.Image)
	}
	assertConfinedHelper(t, "copy helper", c.User, c.Env, c.Entrypoint)
}

func TestLegacyHomeCopyHelper_RefusesPresenceLoaderImage(t *testing.T) {
	f := &covRT{imgInspectFn: presenceLoaderImage}
	p := f.provider(t, covRTConfig(t))
	err := p.migrateLegacyVolume(context.Background(), "legacy-home", "target-home", "crew-image")
	if !errors.Is(err, dockerutil.ErrPresenceLoaderEnv) {
		t.Fatalf("err = %v, want ErrPresenceLoaderEnv", err)
	}
	if len(f.creates) != 0 || f.volumeCreates != 0 {
		t.Fatalf("refused migration still created %d containers and %d volumes", len(f.creates), f.volumeCreates)
	}
}

// A failed image inspect must not let the legacy home copy run unverified:
// a presence-only loader variable the inspect would have caught turns the
// helper into a no-op that exits 0, and exit 0 removes the legacy volume
// (security review 8, finding 1). The migration fails safe instead.
func TestLegacyHomeCopyHelper_InspectFailureKeepsLegacyVolume(t *testing.T) {
	f := &covRT{imgInspectFn: func(int) (string, int) { return `{"message":"daemon busy"}`, 500 }}
	p := f.provider(t, covRTConfig(t))
	err := p.migrateLegacyVolume(context.Background(), "legacy-home", "target-home", "crew-image")
	if err == nil {
		t.Fatal("migration succeeded although the helper image could not be inspected")
	}
	if !strings.Contains(err.Error(), "was NOT removed") {
		t.Fatalf("err = %v, want the fail-safe error that keeps the legacy volume", err)
	}
	if len(f.creates) != 0 || f.volumeCreates != 0 {
		t.Fatalf("unverified migration still created %d containers and %d volumes", len(f.creates), f.volumeCreates)
	}
}

func TestOwnershipHelper_InspectFailurePreventsCreate(t *testing.T) {
	f := &covRT{imgInspectFn: func(int) (string, int) { return `{"message":"daemon busy"}`, 500 }}
	p := f.provider(t, covRTConfig(t))
	p.detected.Runtime = "docker"
	if err := p.fixBindMountOwnership(context.Background(), "crew-image", crewDirs{}, []string{"home"}); err == nil || len(f.creates) != 0 {
		t.Fatalf("inspect failure: err=%v creates=%d", err, len(f.creates))
	}
}

func TestOwnershipHelper_RefusesUnverifiedImageConfig(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
	}{
		{name: "absent", body: `{"Id":"sha256:cov"}`},
		{name: "null", body: `{"Id":"sha256:cov","Config":null}`},
		{name: "no image env", body: `{"Id":"sha256:cov","Config":{}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &covRT{imgInspectFn: func(int) (string, int) { return tt.body, 200 }}
			p := f.provider(t, covRTConfig(t))
			p.detected.Runtime = "docker"
			err := p.fixBindMountOwnership(context.Background(), "crew-image", crewDirs{}, []string{"home"})
			if tt.name == "no image env" {
				if err != nil || len(f.creates) != 1 {
					t.Fatalf("verified empty image configuration: err=%v creates=%d", err, len(f.creates))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "missing image configuration") || len(f.creates) != 0 {
				t.Fatalf("unverified image configuration: err=%v creates=%d", err, len(f.creates))
			}
		})
	}
}

func fenceCrewContainer(env string) string {
	return `{"Id":"0123456789abcdef0123","Image":"sha256:crew","Config":{"Image":"crew-image","Env":` + env + `},"State":{"Running":true,"StartedAt":"2026-12-06T10:00:00Z"}}`
}

func TestEgressFenceHelper_StartsWithConfinedEnv(t *testing.T) {
	t.Setenv("CREWSHIP_RUNTIME", "runc")
	f := &covRT{inspectBody: fenceCrewContainer(`[]`), imgInspectFn: func(int) (string, int) {
		return `{"Id":"sha256:crew","Config":{"Env":["PATH=/usr/bin:/bin"]}}`, 200
	}}
	p := f.provider(t, covRTConfig(t))
	team := provider.CrewConfig{ID: "crew-1", Slug: "lab", NetworkMode: "restricted"}
	if err := p.installEgressFence(context.Background(), team, "0123456789abcdef0123"); err != nil {
		t.Fatalf("fence: %v", err)
	}
	if len(f.creates) != 1 {
		t.Fatalf("creates = %d, want the fence helper", len(f.creates))
	}
	c := f.creates[0]
	if c.Image != "sha256:crew" || !slices.Equal(c.Entrypoint, dockerutil.PrivilegedHelperCommand("/usr/local/bin/crewship-sidecar")) {
		t.Fatalf("unexpected fence image or entrypoint: %q %v", c.Image, c.Entrypoint)
	}
	if !slices.Equal(c.Env, dockerutil.PrivilegedExecWrapperEnv()) {
		t.Fatalf("fence helper Env = %v, want the privileged wrapper env", c.Env)
	}
}

func TestEgressFenceHelper_RefusesPresenceLoaderEnv(t *testing.T) {
	t.Setenv("CREWSHIP_RUNTIME", "runc")
	// ldd mode exits 0, which the helper protocol reads as "fence present".
	f := &covRT{inspectBody: fenceCrewContainer(`["LD_TRACE_LOADED_OBJECTS=1"]`)}
	p := f.provider(t, covRTConfig(t))
	team := provider.CrewConfig{ID: "crew-1", Slug: "lab", NetworkMode: "restricted"}
	err := p.installEgressFence(context.Background(), team, "0123456789abcdef0123")
	if !errors.Is(err, dockerutil.ErrPresenceLoaderEnv) {
		t.Fatalf("err = %v, want ErrPresenceLoaderEnv", err)
	}
	if len(f.creates) != 0 {
		t.Fatal("fence helper created despite the refusal")
	}
}
