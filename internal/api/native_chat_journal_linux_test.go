//go:build native_chat && artifact_project_browser

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Run the whole topology on loopback. Only the test executable and the pinned
// CLI enter the container. No Docker socket, checkout, host HOME or API keys.
func TestNativeChatJournalDocker(t *testing.T) {
	// The isolated server must not impersonate the unsupported Compose host.
	// The synthetic runtime still checks agent 1001 and sidecar 1002.
	const marker = "verified signed chat, CLI tool result, private draft and journal"
	if os.Getenv("NATIVE_CHAT_CHILD") == "1" {
		if _, err := os.Stat("/.dockerenv"); err != nil || os.Getuid() != 1003 {
			t.Fatal("requires isolated Docker child")
		}
		checkSidecarOnly(t)
		runNativeChat(t)
		t.Log(marker)
		return
	}
	native := os.Getenv("CREWSHIP_TEST_CODEX_NATIVE")
	if !filepath.IsAbs(native) {
		t.Fatal("missing absolute CREWSHIP_TEST_CODEX_NATIVE")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := "native-chat-" + generateCUID()
	ctx, cancel := context.WithTimeout(t.Context(), 145*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--name", name, "--network=none", "--user=1003:1003", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--read-only", "--tmpfs", "/tmp:rw,mode=1777", "-w", "/tmp",
		"--tmpfs", "/crew:rw,mode=1777", "--tmpfs", "/workspace:rw,mode=1777",
		"--tmpfs", "/output:rw,mode=1777", "--tmpfs", "/secrets:rw,mode=1777",
		"--mount", "type=bind,src="+binary+",dst=/fixture,readonly",
		"--mount", "type=bind,src="+native+",dst=/opt/native/codex,readonly",
		"-e", "NATIVE_CHAT_CHILD=1", "alpine:3", "/fixture", "-test.run=^TestNativeChatJournalDocker$", "-test.v", "-test.timeout=130s")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if e := exec.CommandContext(cleanup, "docker", "rm", "-f", name).Run(); e != nil {
			t.Errorf("cleanup %s: %v", name, e)
		}
	}
	if err != nil || !bytes.Contains(out, []byte(marker)) || !bytes.Contains(out, []byte("--- PASS: TestNativeChatJournalDocker")) {
		t.Fatalf("Docker child: %v\n%s", err, out)
	}
	if bytes.Contains(out, []byte("native chat: replaced provider selections=1\n")) {
		t.Log("replaced one adapter provider selection before invoking the local model")
	}
	t.Log(marker)
}

// Mirror the server's narrow journal adapter. Trace identity must be supplied
// by the real chat context, never by the fixture.
type chatJournal struct{ w *journal.Writer }

func (a chatJournal) Emit(ctx context.Context, e orchestrator.JournalEntry) (string, error) {
	if e.ActorType == "" {
		e.ActorType = string(journal.ActorOrchestrator)
	}
	if e.Severity == "" {
		e.Severity = string(journal.SeverityInfo)
	}
	return a.w.Emit(ctx, journal.Entry{WorkspaceID: e.WorkspaceID, CrewID: e.CrewID, AgentID: e.AgentID, MissionID: e.MissionID, Type: journal.EntryType(e.Type), Severity: journal.Severity(e.Severity), ActorType: journal.ActorType(e.ActorType), ActorID: e.ActorID, Summary: e.Summary, Payload: e.Payload, Refs: e.Refs})
}

// A healthy sidecar alone cannot satisfy the agent proof, and a failed
// listener must not produce the orchestrator's readiness acknowledgement.
func checkSidecarOnly(t *testing.T) {
	t.Helper()
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/health" {
				http.NotFound(w, r)
				return
			}
			w.WriteHeader(status)
			fmt.Fprint(w, `{"status":"ok"}`)
		}))
		defer srv.Close()
		runtime := &artifactSyntheticRuntime{startProxy: func() (string, error) { return srv.URL + "/mcp/routines", nil }, nativeExec: func(context.Context, provider.ExecConfig, string) (*provider.ExecResult, error) {
			t.Fatal("sidecar command reached agent executor")
			return nil, nil
		}}
		cfg := provider.ExecConfig{User: "1002:1002", Cmd: []string{"/bin/sh"}, Env: []string{"PATH=/bin"}, Stdin: strings.NewReader("launch")}
		result, err := runtime.Exec(t.Context(), cfg)
		if result != nil {
			result.Reader.Close()
		}
		if (status == 200) != (err == nil) || runtime.starts.Load() != 0 || (status == 200) != (runtime.sidecarURL != "") {
			t.Fatalf("sidecar-only status=%d starts=%d error=%v", status, runtime.starts.Load(), err)
		}
	}
}

// Credential-backed Codex adds its own --config model_provider after exec.
// Replace that entire block before adding the local provider. Never inspect
// or modify user prompt arguments after the option terminator.
func localChatArgs(argv []string, endpoint string) ([]string, int, error) {
	end := slices.Index(argv, "--")
	if end < 0 || end != len(argv)-2 {
		return nil, 0, fmt.Errorf("unexpected Codex prompt boundary")
	}
	args := []string{"--config", `model_provider="fixture"`, "--config", `model_providers.fixture.name="Fixture"`, "--config", fmt.Sprintf("model_providers.fixture.base_url=%q", endpoint), "--config", `model_providers.fixture.wire_api="responses"`, "--config", "model_providers.fixture.requires_openai_auth=false"}
	replaced := 0
	for i := 0; i < end; i++ {
		if argv[i] == "--config" && i+1 < end {
			setting := argv[i+1]
			if strings.HasPrefix(setting, "model_provider=") || strings.HasPrefix(setting, "model_providers.") {
				if strings.HasPrefix(setting, "model_provider=") {
					replaced++
				}
				i++
				continue
			}
		}
		args = append(args, argv[i])
	}
	return append(args, argv[end:]...), replaced, nil
}

// Never expose CLI output, prompt text or environment in a failure report.
func nativeChatFailure(err error) string {
	e, ok := err.(*exec.ExitError)
	if !ok {
		return "no-exit-diagnostic"
	}
	diagnostic := strings.ToLower(string(e.Stderr))
	for _, category := range []string{"missing environment variable", "api key", "unauthorized", "permission denied", "read-only file system", "no such file", "connection refused", "invalid configuration", "error loading config", "failed to initialize", "sandbox", "unexpected status", "stream disconnected", "timed out"} {
		if strings.Contains(diagnostic, category) {
			return category
		}
	}
	return "unclassified"
}

func runNativeChat(t *testing.T) {
	proof, nonce := generateCUID(), generateCUID()
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/proof" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, proof)
	}))
	defer upstream.Close()
	endpoint, _ := url.Parse(upstream.URL)
	var verified atomic.Bool
	var calls atomic.Int32
	model := nativeChatModel(t, nonce, proof, &verified, &calls)
	defer model.Close()
	file, err := os.Open("/opt/native/codex")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	artifact, err := managedlaunch.CaptureFile(file.Name(), file)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	runtime := &artifactSyntheticRuntime{}
	runtime.nativeExec = func(ctx context.Context, cfg provider.ExecConfig, mcp string) (*provider.ExecResult, error) {
		if len(cfg.Cmd) < 4 || cfg.Cmd[0] != managedlaunch.LauncherPath || cfg.Cmd[1] != "--managed-launch" || cfg.ExpectedStartedAt != chatStart || !strings.Contains(cfg.Cmd[len(cfg.Cmd)-1], nonce) {
			return nil, fmt.Errorf("missing managed Codex chat command")
		}
		d, err := managedlaunch.DecodeDescriptor(cfg.Cmd[2])
		if err != nil || !d.OuterSandbox || d.Artifact != *artifact || d.ImageID != chatImage || !runtime.probed.Load() {
			return nil, fmt.Errorf("missing offline or artifact evidence")
		}
		selected, err := managedlaunch.SelectedEnvironment(d, cfg.Env)
		if err != nil {
			return nil, err
		}
		argv := cfg.Cmd[3:]
		sandbox := slices.Index(argv, "--sandbox")
		if sandbox < 0 || sandbox+1 >= len(argv) || argv[sandbox+1] != "danger-full-access" {
			return nil, fmt.Errorf("unexpected Codex profile")
		}
		argv, replaced, err := localChatArgs(argv, model.URL)
		if err != nil {
			return nil, err
		}
		t.Logf("native chat: replaced provider selections=%d", replaced)
		cmd := exec.CommandContext(ctx, d.Path, argv...)
		cmd.Dir = cfg.WorkingDir
		codexHome := filepath.Join(home, "codex")
		if err := os.MkdirAll(codexHome, 0700); err != nil {
			return nil, err
		}
		cmd.Env = []string{"HOME=" + home, "CODEX_HOME=" + codexHome, "PATH=/bin:/usr/bin", "SHELL=/bin/sh", "CREWSHIP_ARTIFACT_SYNTHETIC_MCP=" + mcp}
		signed := 0
		for _, v := range selected {
			if token, ok := strings.CutPrefix(v, "CREWSHIP_AGENT_TOKEN="); ok && strings.HasPrefix(token, "agtv2.") {
				signed++
				cmd.Env = append(cmd.Env, "FIXTURE_AUTH="+token)
			}
		}
		if signed != 1 {
			return nil, fmt.Errorf("expected exactly one signed agent token")
		}
		out, err := cmd.Output()
		if err != nil || !verified.Load() || !bytes.Contains(out, []byte("DRAFT_CONFIRMED")) {
			exit := -1
			if cmd.ProcessState != nil {
				exit = cmd.ProcessState.ExitCode()
			}
			t.Errorf("native chat: exit=%d category=%s model_requests=%d upstream_requests=%d verified=%t", exit, nativeChatFailure(err), calls.Load(), hits.Load(), verified.Load())
			return nil, fmt.Errorf("native chat failed")
		}
		return &provider.ExecResult{ExecID: "native-chat", Reader: io.NopCloser(bytes.NewReader(out))}, nil
	}
	exerciseArtifactAgent(t, &nativeChatHooks{runtime: runtime, configure: func(o *orchestrator.Orchestrator, w *journal.Writer, f *artifactPrincipalFixture) {
		mustExec(t, f.rig.db, "UPDATE crews SET allow_codex_outer_sandbox=1 WHERE id=?", f.a.CrewID)
		o.SetJournal(chatJournal{w})
		o.SetAuditLog(chatAudit{f, w})
		o.SetCodexSandboxPolicyResolver(func(ctx context.Context, ws, crew string) (orchestrator.CodexSandboxPolicy, error) {
			p := orchestrator.CodexSandboxPolicy{Launch: &managedlaunch.Descriptor{Artifact: *artifact, ImageID: chatImage, RevisionID: "fixture", LockSHA256: artifact.SHA256, Binary: "codex", Version: "0.177.4"}}
			err := f.rig.db.QueryRowContext(ctx, "SELECT allow_codex_outer_sandbox FROM crews WHERE workspace_id=? AND id=?", ws, crew).Scan(&p.Enabled)
			return p, err
		})
	}, proxyTransport: proxyAuditFixtureTransport{endpoint}, exercise: func(f *artifactPrincipalFixture, host, cookie string) {
		messageID := exerciseNativeSocket(t, f, host, cookie, nonce)
		if hits.Load() != 1 || runtime.starts.Load() != 1 || !verified.Load() {
			t.Fatalf("upstream=%d launches=%d verified=%t", hits.Load(), runtime.starts.Load(), verified.Load())
		}
		verifyNativeDraft(t, f, host, cookie, proof, messageID)
	}})
}

// Only the model is scripted. Its second turn requires evidence unavailable
// in the prompt or command: the fresh nonce returned by the allowed upstream.
func nativeChatModel(t *testing.T, nonce, proof string, verified *atomic.Bool, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Input []struct {
				Type    string
				Output  json.RawMessage
				Content json.RawMessage
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Log("native chat: model rejected request encoding")
			w.WriteHeader(400)
			return
		}
		var prompt, follow bool
		for _, in := range body.Input {
			prompt = prompt || bytes.Contains(in.Content, []byte(nonce))
			if in.Type == "function_call_output" {
				if !bytes.Contains(in.Output, []byte("saved-"+proof)) {
					for _, step := range []string{"shell-started", "signed-env", "sidecar-connected", "allowed-200", "denied-403", "signed-run", "draft-saved"} {
						if bytes.Contains(in.Output, []byte(step)) {
							t.Log("native tool reached", step)
						}
					}
					w.WriteHeader(422)
					return
				}
				follow = true
			}
		}
		if !prompt && !follow {
			t.Log("native chat: model did not receive expected prompt")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		args, _ := json.Marshal(map[string]any{"cmd": "/fixture -test.run=^TestNativeChatTool$ -test.v", "yield_time_ms": 30000, "max_output_tokens": 400})
		item := map[string]any{"type": "function_call", "id": "chat-call", "call_id": "chat-tool", "name": "exec_command", "arguments": string(args), "status": "completed"}
		if follow {
			verified.Store(true)
			item = map[string]any{"type": "message", "id": "chat-final", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": "DRAFT_CONFIRMED", "annotations": []any{}}}}
		}
		response := map[string]any{"id": "chat-response", "status": "completed", "model": "gpt-5-mini", "output": []any{item}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 10, "total_tokens": 20}}
		for _, e := range []map[string]any{{"type": "response.output_item.done", "output_index": 0, "item": item}, {"type": "response.completed", "response": response}} {
			raw, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], raw)
		}
	}))
}

// This subprocess is launched exclusively by the native CLI shell tool.
func TestNativeChatTool(t *testing.T) {
	fmt.Println("shell-started")
	if !strings.HasPrefix(os.Getenv("FIXTURE_AUTH"), "agtv2.") {
		t.Fatal("missing signed environment")
	}
	fmt.Println("signed-env")
	mcp := os.Getenv("CREWSHIP_ARTIFACT_SYNTHETIC_MCP")
	proxy, err := url.Parse(mcp)
	if err != nil || proxy.Hostname() != "127.0.0.1" {
		t.Fatal("missing loopback sidecar")
	}
	fmt.Println("sidecar-connected")
	proxy.Path = ""
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	request := func(addr string, status int) string {
		resp, e := client.Get(addr)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		data, e := io.ReadAll(resp.Body)
		if e != nil || resp.StatusCode != status {
			t.Fatalf("GET %s: %d %v", addr, resp.StatusCode, e)
		}
		return string(data)
	}
	proof := request("http://allowed.test/proof", 200)
	fmt.Println("allowed-200")
	request("http://denied.test/blocked", 403)
	fmt.Println("denied-403")
	t.Setenv("CREWSHIP_AGENT_TOKEN", os.Getenv("FIXTURE_AUTH"))
	call := artifactAgentMCP(t)
	fmt.Println("signed-run")
	call("artifact_create", map[string]any{"slug": "native-draft", "name": "Native draft", "entrypoint": "index.html", "files": []map[string]string{{"path": "index.html", "media_type": "text/html", "content": "<main>" + proof + "</main>"}}, "message": "Create private draft"})
	fmt.Println("draft-saved", "saved-"+proof)
}

func nativeOwnerGet(t *testing.T, addr, cookie string, out any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: "authjs.session-token", Value: cookie})
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("owner GET %s: %d", addr, resp.StatusCode)
	}
	if err = json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

func exerciseNativeSocket(t *testing.T, f *artifactPrincipalFixture, host, cookie, nonce string) string {
	var ticket struct{ Token string }
	nativeOwnerGet(t, host+"/api/v1/ws-token?workspace_id="+f.a.WorkspaceID, cookie, &ticket)
	conn, _, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(host, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err = conn.SetReadDeadline(time.Now().Add(90 * time.Second)); err != nil {
		t.Fatal(err)
	}
	send := func(frame map[string]any) {
		if err := conn.WriteJSON(frame); err != nil {
			t.Fatal(err)
		}
	}
	send(map[string]any{"type": "auth", "token": ticket.Token})
	send(map[string]any{"type": "ping"})
	sent := false
	for {
		var frame struct {
			Type    string
			Payload json.RawMessage
		}
		if err = conn.ReadJSON(&frame); err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Type     string
			Metadata struct {
				MessageID string `json:"message_id"`
			}
		}
		_ = json.Unmarshal(frame.Payload, &payload)
		if frame.Type == "error" || payload.Type == "error" {
			t.Fatal("chat returned error")
		}
		if frame.Type == "pong" && !sent {
			sent = true
			send(map[string]any{"type": "subscribe", "channel": "session:" + f.a.ChatID})
			send(map[string]any{"type": "send_message", "payload": map[string]any{"session_id": f.a.ChatID, "content": "Create a private HTML project using artifact_create. Check both network routes. " + nonce, "metadata": map[string]any{"artifact_project_intent": map[string]string{"submission_id": "native-" + nonce}}}})
		}
		if sent && payload.Type == "done" {
			if payload.Metadata.MessageID == "" {
				t.Fatal("terminal chat event has no assistant message ID")
			}
			return payload.Metadata.MessageID
		}
	}
}

func verifyNativeDraft(t *testing.T, f *artifactPrincipalFixture, host, cookie, proof, messageID string) {
	var draft struct {
		PageID   string `json:"page_id"`
		Latest   int    `json:"latest_version"`
		Shared   *int   `json:"shared_version"`
		Manifest struct{ Files []artifactProjectFile }
	}
	nativeOwnerGet(t, host+"/api/v1/pages/native-draft/artifact?workspace_id="+f.a.WorkspaceID, cookie, &draft)
	if draft.Latest != 1 || draft.Shared == nil || *draft.Shared != 0 || len(draft.Manifest.Files) != 1 || draft.Manifest.Files[0].Path != "index.html" || draft.Manifest.Files[0].Content != "<main>"+proof+"</main>" {
		t.Fatal("owner did not read exactly the unshared draft with upstream evidence")
	}
	var run string
	err := f.rig.db.QueryRow(`SELECT i.run_id FROM artifact_project_message_intents i
 JOIN artifact_project_run_consents c ON c.run_id=i.run_id AND c.source_kind='chat'
 JOIN artifact_run_principals p ON p.run_id=i.run_id AND p.message_id=i.message_id
 JOIN conversation_messages m ON m.id=i.message_id AND m.author_user_id=p.human_user_id
 JOIN pages pg ON pg.id=c.result_page_id AND pg.owner_user_id=p.human_user_id AND pg.private_audience=1
 JOIN artifact_versions v ON v.page_id=pg.id AND v.version=1 AND v.actor='agent:'||?||':'||i.run_id
 WHERE i.chat_id=? AND p.human_user_id=? AND pg.id=?`, f.a.AgentID, f.a.ChatID, f.a.HumanUserID, draft.PageID).Scan(&run)
	if err != nil {
		t.Fatal("admitted chat run did not create owner draft", err)
	}
	// The bridge may send done after an unsuccessful status update. Check
	// the committed assistant message and journal projection independently.
	var reply string
	err = f.rig.db.QueryRow(`SELECT content FROM conversation_messages
 WHERE id=? AND session_id=? AND run_id=? AND agent_id=? AND role='assistant'`,
		messageID, f.a.ChatID, run, f.a.AgentID).Scan(&reply)
	if err != nil || reply != "DRAFT_CONFIRMED" {
		t.Fatalf("missing or incorrect persisted assistant response for the admitted run: %v", err)
	}
	// Egress is attributed to the crew and agent, not a per-run trace. The
	// fresh database and single CLI invocation isolate the two requests.
	deadline := time.Now().Add(8 * time.Second)
	for {
		var start, end, allowed, denied int
		err = f.rig.db.QueryRow(`SELECT
 count(*) FILTER(WHERE entry_type='exec.command' AND trace_id=? AND json_extract(payload,'$.adapter')='CODEX_CLI' AND json_extract(payload,'$.phase')='start'),
 count(*) FILTER(WHERE entry_type='exec.command' AND trace_id=? AND json_extract(payload,'$.phase')='end' AND json_extract(payload,'$.exit_code')=0),
 count(*) FILTER(WHERE entry_type='network.egress' AND actor_type='sidecar' AND json_extract(payload,'$.host')='allowed.test' AND json_extract(payload,'$.status_code')=200 AND json_extract(payload,'$.denied') IS NULL),
 count(*) FILTER(WHERE entry_type='network.egress' AND actor_type='sidecar' AND json_extract(payload,'$.host')='denied.test' AND json_extract(payload,'$.status_code')=403 AND json_extract(payload,'$.denied')=1)
 FROM journal_entries WHERE workspace_id=? AND crew_id=? AND agent_id=?`, run, run, f.a.WorkspaceID, f.a.CrewID, f.a.AgentID).Scan(&start, &end, &allowed, &denied)
		if err != nil {
			t.Fatal(err)
		}
		record, err := journal.GetRunByID(t.Context(), f.rig.db, f.a.WorkspaceID, run)
		if err != nil {
			t.Fatal(err)
		}
		completed := record != nil && record.ID == run && record.AgentID == f.a.AgentID && record.ChatID == f.a.ChatID && record.Status == journal.RunStatusCompleted
		if completed && start == 1 && end == 1 && allowed == 1 && denied == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("journal completed=%t start=%d end=%d allowed=%d denied=%d", completed, start, end, allowed, denied)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The networkless UID 1003 child models the image, lock and launcher attestation.
// The offline shell uses a fresh directory in this same disposable container.
// It runs the shell and read-only native ELF, not the UID 1001 kernel launcher.
// TestCodexOuterActualNativeDocker covers that separate Linux boundary.
const chatStart = "2026-01-01T00:00:00Z"

var chatImage = "sha256:" + strings.Repeat("a", 64)

type chatAudit struct {
	f *artifactPrincipalFixture
	w *journal.Writer
}

func (chatAudit) RecordAudit(context.Context, string, string, string, string, string, map[string]any) {
}
func (a chatAudit) RecordCodexSandboxPreflight(ctx context.Context, e provider.CodexSandboxEvidence) error {
	return RecordCodexSandboxPreflight(ctx, a.f.rig.db, a.w, e)
}
func (*artifactSyntheticRuntime) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{State: "running", ID: id, Uptime: chatStart, ImageID: chatImage}, nil
}
func (*artifactSyntheticRuntime) AttestCodexOuterSandbox(_ context.Context, id, crew string, d managedlaunch.Descriptor) error {
	if id != "mock-container" || crew == "" || !d.OuterSandbox || d.ImageID != chatImage || d.Path != "/opt/native/codex" {
		return provider.ErrSandboxDenied
	}
	return d.Validate()
}
func (*artifactSyntheticRuntime) SandboxCapabilities() provider.SandboxCapabilities {
	return provider.SandboxCapabilities{Offline: true, MaxLifetime: time.Minute}
}
func (*artifactSyntheticRuntime) CreateSandbox(_ context.Context, s provider.SandboxSpec) (provider.SandboxRef, error) {
	if s.ImageID != chatImage || len(s.Mounts) != 0 {
		return provider.SandboxRef{}, provider.ErrSandboxDenied
	}
	dir, err := os.MkdirTemp("", "offline-")
	return provider.SandboxRef{ID: s.ID, ImageID: s.ImageID, RuntimeID: dir}, err
}
func (*artifactSyntheticRuntime) InspectSandbox(_ context.Context, r provider.SandboxRef) (provider.SandboxState, error) {
	return provider.SandboxState{Running: true, ImageID: r.ImageID}, nil
}
func (p *artifactSyntheticRuntime) ExecSandbox(ctx context.Context, r provider.SandboxRef, s provider.SandboxExec) (provider.SandboxExecResult, error) {
	if !slices.Equal(s.Command, []string{"/bin/sh", "-c", "printf crewship-codex-shell-ok"}) {
		return provider.SandboxExecResult{}, provider.ErrSandboxDenied
	}
	cmd := exec.CommandContext(ctx, s.Command[0], s.Command[1:]...)
	cmd.Dir = r.RuntimeID
	cmd.Env = []string{"HOME=" + cmd.Dir, "PATH=" + managedlaunch.SafePath}
	out, err := cmd.Output()
	p.probed.Store(err == nil)
	return provider.SandboxExecResult{Output: string(out)}, err
}
func (*artifactSyntheticRuntime) RemoveSandbox(_ context.Context, r provider.SandboxRef) error {
	return os.Remove(r.RuntimeID)
}
