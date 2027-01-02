package apple

// Tests for Exec / ExecInteractive's fail-closed privileged-user guard — #1158.
//
// The Docker provider refuses to exec as an empty or root user: an empty
// cfg.User is resolved to the container's REAL configured run-as user and
// refused if that cannot be proven non-root, and an explicitly supplied
// privileged user ("0", "root", "0:0", …) is refused on every path. The single
// audited exception is cfg.AllowPrivileged, which the orchestrator's
// root-requiring preflight steps set explicitly.
//
// This provider had none of it: `container exec --user root` went straight
// through, and cfg.AllowPrivileged was read nowhere in the package — so the
// containment guarantee the whole /execute path assumes simply did not exist
// on macOS. These tests pin the Docker semantics on the Apple provider.

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
)

// drainExec consumes an exec's output so the process can finish, then closes.
func drainExec(t *testing.T, res *provider.ExecResult) {
	t.Helper()
	_, _ = io.Copy(io.Discard, res.Reader)
	_ = res.Reader.Close()
}

// An omitted User must resolve to the container's configured run-as user
// rather than being passed through as "no --user at all", which lets the CLI
// pick the image's default (root on almost every base image).
//
// The container here reports a user that is NOT agentContainerUser. That is
// deliberate: while ContainerUser returned the create-time constant, this test
// passed without the resolve reading anything at all, so it could not tell
// "resolved from the container" from "guessed the usual value". Only a
// distinctive user distinguishes them.
func TestExec_EmptyUser_ResolvesContainerUser(t *testing.T) {
	const customUser = "1500:1500"
	fake := installFakeContainer(t, inspectBody(customUser)+`exit 0`)
	p := newTestProvider(Config{})

	res, err := p.Exec(context.Background(), provider.ExecConfig{
		ContainerID: "cid-1",
		Cmd:         []string{"true"},
		// User intentionally empty.
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	drainExec(t, res)

	want := "exec --user " + customUser + " cid-1 true"
	if !fake.hasCall(t, want) {
		t.Errorf("expected CLI call %q, got %v", want, fake.calls(t))
	}
}

func TestExec_RefusesPrivilegedUser(t *testing.T) {
	for _, user := range []string{"root", "0", "0:0", "1001:0"} {
		t.Run(user, func(t *testing.T) {
			fake := installFakeContainer(t, `exit 0`)
			p := newTestProvider(Config{})

			_, err := p.Exec(context.Background(), provider.ExecConfig{
				ContainerID: "cid-1",
				Cmd:         []string{"id"},
				User:        user,
			})
			if err == nil {
				t.Fatalf("Exec with user %q succeeded; want refusal", user)
			}
			if !strings.Contains(err.Error(), "privileged") {
				t.Errorf("err = %v, want a privileged-user refusal", err)
			}
			// The refusal has to happen before the process starts, not after.
			if calls := fake.calls(t); len(calls) != 0 {
				t.Errorf("refused exec still invoked the CLI: %v", calls)
			}
		})
	}
}

// cfg.AllowPrivileged is the audited exception the orchestrator's
// root-requiring preflight steps use; without it being honoured those steps
// break, so the guard must not be an unconditional ban.
func TestExec_AllowPrivilegedPermitsRoot(t *testing.T) {
	fake := installFakeContainer(t, inspectBody(agentContainerUser)+`exit 0`)
	p := newTestProvider(Config{})

	res, err := p.Exec(context.Background(), provider.ExecConfig{
		ContainerID:     "cid-1",
		Cmd:             []string{"/usr/bin/id"},
		User:            "root",
		AllowPrivileged: true,
	})
	if err != nil {
		t.Fatalf("Exec with AllowPrivileged: %v", err)
	}
	drainExec(t, res)

	// The command runs under env -i with only the fixed environment; the
	// loader overrides for env(1) itself travel in the env file, not argv.
	want := "--user root cid-1 /usr/bin/env -i PATH=" + dockerutil.PrivilegedExecPath + " HOME=" + dockerutil.PrivilegedExecHome + " LANG=C.UTF-8 /usr/bin/id"
	if !fake.hasCall(t, "exec --env-file /dev/fd/3 "+want) {
		t.Errorf("expected CLI call ending %q, got %v", want, fake.calls(t))
	}
}

func TestExecInteractive_EmptyUser_ResolvesContainerUser(t *testing.T) {
	const customUser = "1500:1500" // see TestExec_EmptyUser_ResolvesContainerUser
	fake := installFakeContainer(t, inspectBody(customUser)+`exit 0`)
	p := newTestProvider(Config{})

	res, err := p.ExecInteractive(context.Background(), provider.InteractiveExecConfig{
		ContainerID: "cid-2",
		Cmd:         []string{"sh"},
	})
	if err != nil {
		t.Fatalf("ExecInteractive: %v", err)
	}
	// Close the stdin half so the process sees EOF, then read to EOF: that is
	// what proves the CLI ran and its argv reached the call log.
	closeConnWriteHalf(t, res.Conn)
	_, _ = io.Copy(io.Discard, res.Conn)
	_ = res.Conn.Close()

	want := "exec --tty --user " + customUser + " cid-2 sh"
	if !fake.hasCall(t, want) {
		t.Errorf("expected CLI call %q, got %v", want, fake.calls(t))
	}
}

// The interactive path is the web terminal: there is no AllowPrivileged on
// InteractiveExecConfig at all, so a privileged user is refused outright —
// same as Docker.
func TestExecInteractive_RefusesPrivilegedUser(t *testing.T) {
	fake := installFakeContainer(t, `exit 0`)
	p := newTestProvider(Config{})

	_, err := p.ExecInteractive(context.Background(), provider.InteractiveExecConfig{
		ContainerID: "cid-2",
		Cmd:         []string{"sh"},
		User:        "0:0",
	})
	if err == nil {
		t.Fatal("ExecInteractive as root succeeded; want refusal")
	}
	if !strings.Contains(err.Error(), "privileged") {
		t.Errorf("err = %v, want a privileged-user refusal", err)
	}
	if calls := fake.calls(t); len(calls) != 0 {
		t.Errorf("refused interactive exec still invoked the CLI: %v", calls)
	}
}

// inspectEnvBody answers `container inspect` with a container whose
// configured environment is env, and succeeds silently for everything else.
func inspectEnvBody(env ...string) string {
	quoted := make([]string, len(env))
	for i, kv := range env {
		quoted[i] = `"` + kv + `"`
	}
	return `
case "$1" in
  inspect)
    printf '%s' '[{"status":{"state":"running"},"configuration":{"id":"cid-1","initProcess":{"user":{"raw":{"userString":"1001:1001"}},"environment":[` + strings.Join(quoted, ",") + `]}}}]'
    exit 0;;
esac
exit 0`
}

// Security review 5, finding 5: the Apple provider checks the container's
// configured environment before a privileged exec, like Docker and Podman. A
// presence-only loader variable (env(1) would exit 0 without running) is
// refused on every CLI. On a CLI whose environment transport is not verified
// the loader overrides cannot be applied, so the crew's LD_PRELOAD (or any
// loader variable) is refused there too instead of reaching a root env(1). On
// a verified CLI the code-loading ones are refused as well, because its exec
// may append the override instead of replacing the container's value.
// The CLI never execs in a refused case.
func TestExec_PrivilegedRefusesLoaderVariablesInContainerEnv(t *testing.T) {
	cases := []struct {
		name    string
		version string
		env     []string
		refused error
	}{
		{"presence variable, verified CLI", "1.7.1", []string{"PATH=/usr/bin", "LD_TRACE_LOADED_OBJECTS=1"}, dockerutil.ErrPresenceLoaderEnv},
		{"presence variable, old CLI", "0.9.0", []string{"LD_SHOW_AUXV=1"}, dockerutil.ErrPresenceLoaderEnv},
		{"LD_PRELOAD, old CLI", "0.9.0", []string{"LD_PRELOAD=/workspace/x.so"}, dockerutil.ErrUnoverriddenLoaderEnv},
		{"GCONV_PATH, unknown CLI", "", []string{"GCONV_PATH=/workspace/gconv"}, dockerutil.ErrUnoverriddenLoaderEnv},
		// A verified CLI may still append the exec Env to the container's
		// rather than replace it, so a code-loading variable is refused there
		// as well (security review 7, finding 1); other loader variables keep
		// relying on the override.
		{"LD_PRELOAD, verified CLI", "1.7.1", []string{"LD_PRELOAD=/workspace/x.so"}, dockerutil.ErrAppendedLoaderEnv},
		{"LD_AUDIT, verified CLI", "1.7.1", []string{"LD_AUDIT=/workspace/a.so"}, dockerutil.ErrAppendedLoaderEnv},
		{"LD_LIBRARY_PATH, verified CLI", "1.7.1", []string{"LD_LIBRARY_PATH=/workspace/lib"}, dockerutil.ErrAppendedLoaderEnv},
		{"GCONV_PATH, verified CLI", "1.7.1", []string{"GCONV_PATH=/workspace/gconv"}, dockerutil.ErrAppendedLoaderEnv},
		{"GLIBC_TUNABLES, verified CLI", "1.7.1", []string{"GLIBC_TUNABLES=glibc.malloc.check=3"}, dockerutil.ErrAppendedLoaderEnv},
		{"RES_OPTIONS, verified CLI", "1.7.1", []string{"RES_OPTIONS=ndots:2"}, dockerutil.ErrAppendedLoaderEnv},
		{"clean env, old CLI", "0.9.0", []string{"PATH=/usr/bin", "LANGUAGE=en"}, nil},
	}
	for _, tc := range cases {
		for _, interactive := range []bool{false, true} {
			name := tc.name
			if interactive {
				name += "/interactive"
			}
			t.Run(name, func(t *testing.T) {
				fake := installFakeContainer(t, inspectEnvBody(tc.env...))
				p := newTestProvider(Config{})
				p.cliVersion = tc.version
				var err error
				if interactive {
					var res *provider.InteractiveExecResult
					res, err = p.ExecInteractive(context.Background(), provider.InteractiveExecConfig{ContainerID: "cid-1", Cmd: []string{"/bin/sh"}, User: "1002:1002"})
					if err == nil {
						closeConnWriteHalf(t, res.Conn)
						_, _ = io.ReadAll(res.Conn)
						waitExecDone(t, p, res.ExecID)
						_ = res.Conn.Close()
					}
				} else {
					var res *provider.ExecResult
					res, err = p.Exec(context.Background(), provider.ExecConfig{ContainerID: "cid-1", Cmd: []string{"/usr/bin/id"}, User: "root", AllowPrivileged: true})
					if err == nil {
						drainExec(t, res)
					}
				}
				execs := 0
				for _, c := range fake.calls(t) {
					if strings.HasPrefix(c, "exec ") {
						execs++
					}
				}
				if tc.refused == nil {
					if err != nil || execs != 1 {
						t.Fatalf("err = %v, execs = %d; want the exec to run", err, execs)
					}
					return
				}
				if !errors.Is(err, tc.refused) || execs != 0 {
					t.Fatalf("err = %v, execs = %d; want %v before any exec", err, execs, tc.refused)
				}
				if name, _, _ := strings.Cut(tc.env[len(tc.env)-1], "="); !strings.Contains(err.Error(), name) {
					t.Fatalf("refusal %q does not name %s", err, name)
				}
			})
		}
	}
}
