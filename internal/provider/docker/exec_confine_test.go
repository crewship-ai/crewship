package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Security review finding 1: the crew container's PATH starts with
// agent-writable directories (~/.local/bin, /opt/crew-tools/bin). An exec that
// sets no PATH, as the sidecar UID or as root, resolves `sh` through them, so a
// planted ~/.local/bin/sh ran with the sidecar's privileges and received every
// crew credential on stdin.

const confineHostilePath = "PATH=/opt/crewship/bin:/opt/mise/data/shims:/home/agent/.local/bin:/opt/crew-tools/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

type execCapture struct {
	mu      sync.Mutex
	creates int
	req     container.ExecCreateRequest
}

func (c *execCapture) provider(t *testing.T) *Provider {
	t.Helper()
	return newCovProviderTCP(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/cid/json") && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid", "Config": map[string]any{"User": "1001:1001"}})
		case strings.HasSuffix(path, "/containers/cid/exec") && r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			c.mu.Lock()
			c.creates++
			_ = json.Unmarshal(body, &c.req)
			c.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"e1"}`))
		case strings.Contains(path, "/exec/e1/start"):
			covHijackUpgrade(t, w, r, covStdcopyFrame(1, "ok"))
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
}

func (c *execCapture) sent(t *testing.T) container.ExecCreateRequest {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.creates != 1 {
		t.Fatalf("exec create calls = %d, want 1", c.creates)
	}
	return c.req
}

// confinedTarget returns the command a confined `/usr/bin/env -i VAR=... cmd`
// argv runs.
func confinedTarget(t *testing.T, cmd []string) []string {
	t.Helper()
	if len(cmd) < 2 || cmd[0] != "/usr/bin/env" || cmd[1] != "-i" {
		t.Fatalf("Cmd = %q, want it wrapped in /usr/bin/env -i", cmd)
	}
	i := 2
	for i < len(cmd) && strings.Contains(cmd[i], "=") && !strings.HasPrefix(cmd[i], "/") {
		i++
	}
	if i == len(cmd) {
		t.Fatalf("Cmd = %q runs nothing", cmd)
	}
	return cmd[i:]
}

func onlyPinnedPath(env []string) bool {
	var paths []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			paths = append(paths, kv)
		}
	}
	return slices.Equal(paths, []string{"PATH=" + dockerutil.PrivilegedExecPath})
}

func TestExec_PrivilegedUserGetsAbsoluteCommandAndSystemPath(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cfg   provider.ExecConfig
		want0 string
	}{
		{"sidecar uid, bare sh, hostile PATH", provider.ExecConfig{User: "1002:1002", Cmd: []string{"sh", "-c", "curl -sf http://127.0.0.1:9119/health"}, Env: []string{confineHostilePath}}, "/bin/sh"},
		{"sidecar uid, no Env", provider.ExecConfig{User: "1002:1002", Cmd: []string{"sh"}}, "/bin/sh"},
		{"root opt-in", provider.ExecConfig{User: "0:0", AllowPrivileged: true, Cmd: []string{"/bin/sh", "-c", "apt-get install -y jq"}}, "/bin/sh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &execCapture{}
			cfg := tc.cfg
			cfg.ContainerID = "cid"
			res, err := c.provider(t).Exec(context.Background(), cfg)
			if err != nil {
				t.Fatalf("Exec: %v", err)
			}
			_, _ = io.ReadAll(res.Reader)
			req := c.sent(t)
			if target := confinedTarget(t, req.Cmd); len(target) == 0 || target[0] != tc.want0 {
				t.Errorf("Cmd = %q, want it to run %s", req.Cmd, tc.want0)
			}
			if !onlyPinnedPath(req.Env) || !onlyPinnedPath(req.Cmd) {
				t.Errorf("Cmd = %q Env = %q, want exactly PATH=%s so neither the caller's nor the container's PATH applies", req.Cmd, req.Env, dockerutil.PrivilegedExecPath)
			}
			if !slices.Equal(req.Env, dockerutil.PrivilegedExecWrapperEnv()) {
				t.Errorf("Env = %q, want the confined wrapper env", req.Env)
			}
		})
	}
}

func TestExec_AgentUserKeepsContainerPath(t *testing.T) {
	for _, user := range []string{"1001:1001", ""} { // "" resolves to the container's agent user
		c := &execCapture{}
		res, err := c.provider(t).Exec(context.Background(), provider.ExecConfig{ContainerID: "cid", User: user, Cmd: []string{"claude", "-p"}})
		if err != nil {
			t.Fatalf("user %q: %v", user, err)
		}
		_, _ = io.ReadAll(res.Reader)
		req := c.sent(t)
		if !slices.Equal(req.Cmd, []string{"claude", "-p"}) || len(req.Env) != 0 {
			t.Errorf("user %q: Cmd=%q Env=%q, want the agent exec unchanged", user, req.Cmd, req.Env)
		}
	}
}

func TestExec_PrivilegedUnresolvableCommandRefusedBeforeCreate(t *testing.T) {
	c := &execCapture{}
	if _, err := c.provider(t).Exec(context.Background(), provider.ExecConfig{ContainerID: "cid", User: "1002:1002", Cmd: []string{"crewship-sidecar"}}); err == nil {
		t.Fatal("bare name outside the fixed table accepted")
	}
	if _, err := c.provider(t).Exec(context.Background(), provider.ExecConfig{ContainerID: "cid", User: "1002:1002", Cmd: []string{"/home/agent/.local/bin/sh"}}); err == nil {
		t.Fatal("agent-writable absolute path accepted")
	}
	if c.creates != 0 {
		t.Fatalf("exec create reached %d times for a refused command", c.creates)
	}
}

func TestExecInteractive_PrivilegedUserGetsSystemPath(t *testing.T) {
	c := &execCapture{}
	res, err := c.provider(t).ExecInteractive(context.Background(), provider.InteractiveExecConfig{ContainerID: "cid", User: "1002:1002", Cmd: []string{"sh"}, Env: []string{confineHostilePath}})
	if err != nil {
		t.Fatalf("ExecInteractive: %v", err)
	}
	_ = res.Conn.Close()
	req := c.sent(t)
	if target := confinedTarget(t, req.Cmd); target[0] != "/bin/sh" || !onlyPinnedPath(req.Env) || !onlyPinnedPath(req.Cmd) {
		t.Fatalf("Cmd=%q Env=%q, want /bin/sh under env -i with only the system PATH", req.Cmd, req.Env)
	}
}

// Security review 4, finding 8: a presence-only loader variable in the
// container's own env (image or crew containerEnv) turns env(1) into ldd, so
// every confined exec exits 0 without running. Nothing an exec passes can
// unset it, so the provider refuses the privileged exec, naming the variable,
// before creating it; an agent exec is not affected.
func TestExec_PresenceLoaderVarInContainerEnvRefusesPrivilegedExec(t *testing.T) {
	var mu sync.Mutex
	creates := 0
	p := newCovProviderTCP(t, Config{}, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/containers/cid/json") && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "cid", "Config": map[string]any{
				"User": "1001:1001", "Env": []string{confineHostilePath, "LD_TRACE_LOADED_OBJECTS=1"}}})
		case strings.HasSuffix(path, "/containers/cid/exec") && r.Method == http.MethodPost:
			mu.Lock()
			creates++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"e1"}`))
		case strings.Contains(path, "/exec/e1/start"):
			covHijackUpgrade(t, w, r, covStdcopyFrame(1, "ok"))
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	for _, user := range []string{"1002:1002", "0:0"} {
		_, err := p.Exec(context.Background(), provider.ExecConfig{ContainerID: "cid", User: user, AllowPrivileged: true, Cmd: []string{"/bin/sh", "-c", "true"}})
		if !errors.Is(err, dockerutil.ErrPresenceLoaderEnv) || !strings.Contains(err.Error(), "LD_TRACE_LOADED_OBJECTS") {
			t.Fatalf("Exec as %s: err = %v, want ErrPresenceLoaderEnv naming the variable", user, err)
		}
	}
	mu.Lock()
	if creates != 0 {
		t.Fatalf("exec created %d times, want none", creates)
	}
	mu.Unlock()
	res, err := p.Exec(context.Background(), provider.ExecConfig{ContainerID: "cid", User: "1001:1001", Cmd: []string{"true"}})
	if err != nil {
		t.Fatalf("agent exec: %v", err)
	}
	_, _ = io.ReadAll(res.Reader)
}
