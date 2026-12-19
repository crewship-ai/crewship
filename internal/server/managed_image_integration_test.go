//go:build managed_image

package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/managedipc"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
)

// Runs as a second process inside the running release image. The revision DB
// is a fixture. The server files, resolver, daemon, runtime and CLI are real.
func TestManagedServerImage(t *testing.T) {
	image := os.Getenv("FIXTURE_IMAGE")
	if image == "" {
		t.Fatal("requires the isolated PR image fixture")
	}
	if os.Geteuid() != 1003 || os.Getenv("DOCKER_HOST") != "tcp://docker-socket-proxy:2375" {
		t.Fatal("wrong server identity or proxy")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	root := os.Getenv("CREWSHIP_STORAGE_BASE_PATH")
	const bin = "/usr/local/bin/"
	launcher, err := os.ReadFile(bin + "crewship-sidecar")
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(root, ".runtime", fmt.Sprintf("crewship-sidecar-%x", sha256.Sum256(launcher)))
	if info, err := os.Lstat(staged); err != nil || info.Mode() != 0555 {
		t.Fatal("server did not stage immutable launcher", err)
	}
	p, err := dockerprovider.New(ctx, dockerprovider.Config{
		InstanceID: fmt.Sprintf("%x", sha256.Sum256([]byte(image))), Network: "crewship-agents", ContainerPrefix: "managed-smoke",
		SidecarBinaryPath: bin + "crewship-sidecar", EntrypointPath: bin + "entrypoint.sh", OutputBasePath: root,
		RequireAgentCLI: true, AgentCLIBinaryPath: bin + "crewship-agent-cli", ExpectedAgentCLICommit: os.Getenv("FIXTURE_COMMIT"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	crew := provider.CrewConfig{ID: "crew-1", Slug: "fixture", CachedImage: image, MemoryMB: 1024, CPUs: 1}
	retain := false
	defer func() {
		if !retain {
			p.RemoveCrewVolumes(context.Background(), crew.ID, crew.Slug)
		}
	}()
	id, err := p.EnsureCrewRuntime(ctx, crew)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !retain {
			p.RemoveCrewRuntime(context.Background(), id)
		}
	}()
	execute := func(t *testing.T, args, env []string) string {
		t.Helper()
		r, err := p.Exec(ctx, provider.ExecConfig{ContainerID: id, User: "1001:1001", WorkingDir: "/", Cmd: args, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		b, readErr := io.ReadAll(io.LimitReader(r.Reader, 1<<20))
		r.Reader.Close()
		running, code, err := p.ExecInspect(ctx, r.ExecID)
		if readErr != nil || err != nil || running || code != 0 {
			t.Fatalf("exec failed code=%d running=%t read=%v inspect=%v output=%s", code, running, readErr, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	inspection, err := p.DockerClient().ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	networks := inspection.Container.NetworkSettings
	if networks == nil || len(networks.Networks) != 1 || networks.Networks["crewship-agents"] == nil {
		t.Fatal("crew must be attached only to crewship-agents")
	}
	// The production crew-only boot sends the public root and scoped
	// synthetic telemetry authority. This is separate from the model fixture.
	identity, err := managedipc.Load("/data")
	if err != nil {
		t.Fatal(err)
	}
	ipcID := managedipc.Fingerprint(identity.Trust())
	t.Run("ipc", func(t *testing.T) {
		if os.Getenv("FIXTURE_ADDRESS") != managedipc.IP || os.Getenv("CREWSHIP_PORT") != "" {
			t.Fatal("unexpected server address or port override")
		}
		orch := orchestrator.New(p, nil, slog.Default())
		orch.SetSidecarEnabled(true)
		master := os.Getenv("CREWSHIP_INTERNAL_TOKEN")
		if !strings.HasPrefix(master, "managed-fixture-") {
			t.Fatal("ephemeral fixture token required")
		}
		orch.SetManagedIPC(identity.Trust(), master)
		spec := orchestrator.CrewSidecarSpec{ContainerID: id, CrewID: crew.ID, WorkspaceID: "ws-1", NetworkMode: "restricted"}
		for range 2 {
			if err := orch.EnsureCrewSidecar(ctx, spec); err != nil {
				t.Fatal(err)
			}
		}
		// Only the derived test-crew authority travels over stdin. The
		// server master and CA signing key stay outside the crew.
		boot, err := json.Marshal(orchestrator.SidecarIPCConfig{BaseURL: managedipc.Origin, InstallationRoot: identity.Trust(), Token: internaltoken.DeriveCrewToken(master, spec.WorkspaceID, spec.CrewID)})
		if err != nil {
			t.Fatal(err)
		}
		check, err := p.Exec(ctx, provider.ExecConfig{
			ContainerID: id, User: "1002:1002", WorkingDir: "/",
			Cmd: []string{"/usr/local/bin/ipc-test", "-test.v", "-test.run", "^TestManagedIPCRunStatus$", "-test.timeout=20s"},
			Env: []string{"FIXTURE_RUN_STATUS=1"}, Stdin: bytes.NewReader(boot)})
		if err != nil {
			t.Fatal(err)
		}
		out, readErr := io.ReadAll(io.LimitReader(check.Reader, 8192))
		check.Reader.Close()
		running, code, err := p.ExecInspect(ctx, check.ExecID)
		if readErr != nil || err != nil || running || code != 0 || !bytes.Contains(out, []byte("--- PASS: TestManagedIPCRunStatus ")) {
			t.Fatalf("crew-scoped run status failed code=%d read=%v inspect=%v output=%s", code, readErr, err, out)
		}
		t.Log("verified run status over TLS: unauthenticated 403, crew-scoped 200 with matching run ID and active=false")
		t.Logf("verified IPC over %s, crew network=crewship-agents, identity=%s", managedipc.Origin, ipcID)
	})
	const native = "/opt/native/codex"
	if got := execute(t, []string{native, "--version"}, nil); got != "codex-cli 0.177.4" {
		t.Fatalf("unexpected CLI %q", got)
	}
	f, err := os.Open("/tmp/fixture-codex")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	artifact, err := managedlaunch.CaptureFile(native, f)
	if err != nil {
		t.Fatal(err)
	}
	db, _, _ := storedCodexRevision(t, image, "/tmp/codex-v5.lock", artifact)
	d, err := managedLaunchResolver(db)(ctx, "ws-1", crew.ID, "CODEX_CLI")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("CREWSHIP_MANAGED_LAUNCH_CREWS") != crew.ID {
		t.Fatal("pilot selector missing")
	}
	if _, err := db.Exec("ALTER TABLE crews ADD COLUMN allow_codex_outer_sandbox INTEGER DEFAULT 0"); err != nil {
		t.Fatal(err)
	}
	policy := codexSandboxPolicyResolver(db)
	if initial, err := policy(ctx, "ws-1", crew.ID); err != nil || initial.Enabled || initial.Launch != nil {
		t.Fatal("pilot selection must not imply outer consent", err)
	}
	if _, err := db.Exec("UPDATE crews SET allow_codex_outer_sandbox=1 WHERE id=?", crew.ID); err != nil {
		t.Fatal(err)
	}
	selected, err := policy(ctx, "ws-1", crew.ID)
	if err != nil || !selected.Enabled || selected.Launch == nil || selected.Launch.SHA256 != d.SHA256 {
		t.Fatal("stored consent and matching revision required", err)
	}
	d = selected.Launch
	d.OuterSandbox = true
	if err := p.AttestCodexOuterSandbox(ctx, id, crew.ID, *d); err != nil {
		t.Fatal(err)
	}
	marker := rand.Text()
	execute(t, []string{"mkdir", "-p", "/tmp/proof", "/tmp/home/codex"}, nil)
	execute(t, []string{"touch", "/tmp/proof/" + marker}, nil)
	expected := execute(t, []string{"sh", "-c", "command -v ls"}, []string{"PATH=" + managedlaunch.OuterToolPath})
	if !strings.HasPrefix(expected, "/") {
		t.Fatal("missing ls")
	}
	for _, tc := range []struct{ name, command, want string }{{"listing", "ls -1 /tmp/proof", marker}, {"lookup", "command -v ls", expected}} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", net.JoinHostPort(os.Getenv("FIXTURE_ADDRESS"), "0"))
			if err != nil {
				t.Fatal(err)
			}
			var proof atomic.Bool
			fixture := httptest.NewUnstartedServer(imageResponses(tc.command, tc.want, &proof))
			fixture.Listener.Close()
			fixture.Listener = listener
			fixture.Start()
			defer fixture.Close()
			d.RunID = "image-" + tc.name
			env, keys, err := managedlaunch.Environment([]string{"HOME=/tmp/home", "CODEX_HOME=/tmp/home/codex", "SHELL=/bin/bash"})
			if err != nil {
				t.Fatal(err)
			}
			d.EnvKeys = keys
			raw, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{managedlaunch.LauncherPath, "--managed-launch", base64.RawURLEncoding.EncodeToString(raw),
				"--config", `model_provider="fixture"`, "--config", `model_providers.fixture.name="Fixture"`, "--config", fmt.Sprintf("model_providers.fixture.base_url=%q", fixture.URL),
				"--config", `model_providers.fixture.wire_api="responses"`, "--config", "model_providers.fixture.requires_openai_auth=false",
				"exec", "--json", "--skip-git-repo-check", "--config", "check_for_update_on_startup=false", "--sandbox", "danger-full-access", "--config", "approval_policy=never", "--model", "gpt-5-mini", "Execute the fixture shell tool once."}
			output := execute(t, args, env)
			if !proof.Load() || !imageShellCompleted(output, tc.command, tc.want) {
				t.Fatalf("missing shell proof: %s", output)
			}
			t.Logf("managed image shell verified uid=%d crew=%s image=%s version=%s sha256=%s command=%q result=%q", os.Geteuid(), id, image, d.Version, d.SHA256, tc.command, tc.want)
		})
	}
	if !t.Failed() && os.Getenv("FIXTURE_RESTART") == "1" {
		// Only the disposable runner continues this test after server replacement.
		t.Logf("restart_fixture=%s,%s", id, ipcID)
		retain = true
	}

}

func imageShellCompleted(output, command, want string) bool {
	done, ok := false, false
	for _, line := range strings.Split(output, "\n") {
		var event struct {
			Type string
			Item struct {
				Type, Status, Command string
				Exit                  *int   `json:"exit_code"`
				Output                string `json:"aggregated_output"`
			}
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		switch event.Type {
		case "turn.failed", "error":
			return false
		case "turn.completed":
			done = true
		case "item.completed":
			if event.Item.Type == "command_execution" {
				if ok || done || event.Item.Status != "completed" || event.Item.Exit == nil || *event.Item.Exit != 0 || strings.TrimSpace(event.Item.Output) != want {
					return false
				}
				// Accept the literal fixture command or its exact login shell wrapper.
				switch event.Item.Command {
				case command, "/bin/bash -lc '" + command + "'", "/bin/bash -lc " + command, "/bin/bash -lc " + fmt.Sprintf("%q", command):
					ok = true
				default:
					return false
				}
			}
		}
	}
	return done && ok
}

func imageResponses(command, want string, proof *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Type   string
				Output json.RawMessage
			}
		}
		if json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body) != nil {
			w.WriteHeader(400)
			return
		}
		args, _ := json.Marshal(map[string]any{"cmd": command, "yield_time_ms": 1000, "max_output_tokens": 200})
		item := map[string]any{"type": "function_call", "id": "fixture-call", "call_id": "fixture-tool", "name": "exec_command", "arguments": string(args), "status": "completed"}
		for _, in := range body.Input {
			if in.Type == "function_call_output" {
				proof.Store(bytes.Contains(in.Output, []byte(want)))
				item = map[string]any{"type": "message", "id": "fixture-final", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "DONE", "annotations": []any{}}}}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []map[string]any{
			{"type": "response.output_item.done", "output_index": 0, "item": item},
			{"type": "response.completed", "response": map[string]any{"id": "fixture-response", "status": "completed", "model": "gpt-5-mini", "output": []any{item}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 10, "total_tokens": 20}}},
		} {
			raw, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event["type"], raw)
		}
	}
}

func TestImageShellProof(t *testing.T) {
	const result = `{"type":"item.completed","item":{"type":"command_execution","command":"ls","status":"completed","aggregated_output":"proof\n","exit_code":0}}`
	const done = "\n" + `{"type":"turn.completed"}`
	if !imageShellCompleted(result+done, "ls", "proof") {
		t.Fatal("valid shell proof rejected")
	}
	for _, bad := range []string{result, done,
		result + "\n" + result + done,
		strings.Replace(result, "ls", "ls && true", 1) + done,
		strings.Replace(result, `,"exit_code":0`, "", 1) + done, strings.Replace(result, ":0", ":null", 1) + done, result + "\n" + strings.Replace(result, ":0", ":1", 1) + done, result + done + "\n" + `{"type":"turn.failed"}`, strings.Replace(result, "proof", "other", 1) + done} {
		if imageShellCompleted(bad, "ls", "proof") {
			t.Fatalf("false shell proof: %s", bad)
		}
	}
}
