package chatbridge

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// badURLResolver returns a resolver whose baseURL contains an invalid
// percent-escape, so http.NewRequestWithContext fails before any network
// I/O. This is the only way to drive the "create request" error branches
// without touching production code.
func badURLResolver() *IPCResolver {
	return NewIPCResolver("http://127.0.0.1:0/%zz", "tok", slog.Default())
}

// ---------- convertInstalledSkills ----------

func TestConvertInstalledSkills(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   []installedSkillEntry
		want []string // expected slugs in order
	}{
		{"nil input", nil, nil},
		{"empty input", []installedSkillEntry{}, nil},
		{
			"drops empty slug",
			[]installedSkillEntry{{Slug: "", Content: "body"}},
			[]string{},
		},
		{
			"drops empty content",
			[]installedSkillEntry{{Slug: "deploy", Content: ""}},
			[]string{},
		},
		{
			"keeps valid, preserves order",
			[]installedSkillEntry{
				{Slug: "deploy", Vendor: "acme", Content: "# deploy"},
				{Slug: "", Content: "ignored"},
				{Slug: "review", Content: "# review"},
			},
			[]string{"deploy", "review"},
		},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := convertInstalledSkills(tc.in)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("expected nil, got %+v", got)
				}
				return
			}
			if len(got) != len(tc.want) {
				t.Fatalf("len = %d, want %d (%+v)", len(got), len(tc.want), got)
			}
			for i, slug := range tc.want {
				if got[i].Slug != slug {
					t.Errorf("got[%d].Slug = %q, want %q", i, got[i].Slug, slug)
				}
			}
		})
	}
}

func TestConvertInstalledSkillsPreservesVendorAndContent(t *testing.T) {
	t.Parallel()
	got := convertInstalledSkills([]installedSkillEntry{
		{Slug: "deploy", Vendor: "acme", Content: "# steps"},
	})
	if len(got) != 1 {
		t.Fatalf("len = %d", len(got))
	}
	if got[0].Vendor != "acme" || got[0].Content != "# steps" {
		t.Errorf("bundle = %+v", got[0])
	}
}

// installed_skills flow end-to-end through resolve().
func TestResolveChatInstalledSkills(t *testing.T) {
	t.Parallel()
	resp := chatResolveResponse{
		AgentID:    "a1",
		CLIAdapter: "CLAUDE_CODE",
		InstalledSkills: []installedSkillEntry{
			{Slug: "deploy", Vendor: "acme", Content: "# deploy"},
			{Slug: "", Content: "dropped"},
		},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(ts.Close)
	r := NewIPCResolver(ts.URL, "tok", slog.Default())
	info, err := r.ResolveChat(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.InstalledSkills) != 1 || info.InstalledSkills[0].Slug != "deploy" {
		t.Errorf("InstalledSkills = %+v, want exactly the valid entry", info.InstalledSkills)
	}
}

// ---------- ResolveAgent workspace scope ----------

func TestResolveAgentSendsWorkspaceScope(t *testing.T) {
	t.Parallel()
	var gotQuery string
	var gotPath string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotQuery = r.URL.Query().Get("workspace_id")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(chatResolveResponse{AgentID: "a1", CLIAdapter: "CLAUDE_CODE"})
	}))
	t.Cleanup(ts.Close)
	r := NewIPCResolver(ts.URL, "tok", slog.Default())
	info, err := r.ResolveAgent(context.Background(), "agent/1", "ws 1")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/internal/agents/agent%2F1/resolve" {
		t.Errorf("path = %q, agent id must be path-escaped", gotPath)
	}
	if gotQuery != "ws 1" {
		t.Errorf("workspace_id query = %q, want %q", gotQuery, "ws 1")
	}
	if info.AgentID != "a1" {
		t.Errorf("AgentID = %q", info.AgentID)
	}
}

// ---------- request-creation (bad base URL) error branches ----------

func TestRequestCreationErrorsOnBadBaseURL(t *testing.T) {
	t.Parallel()
	r := badURLResolver()
	ctx := context.Background()

	if err := r.CreateChat(ctx, CreateChatRequest{ChatID: "c1"}); err == nil {
		t.Error("CreateChat: expected request-creation error")
	} else if !strings.Contains(err.Error(), "create request") {
		t.Errorf("CreateChat error = %v, want 'create request' wrap", err)
	}
	if err := r.CreateRun(ctx, "r1", "a1", "c1", "w1", "USER", nil); err == nil {
		t.Error("CreateRun: expected request-creation error")
	}
	if err := r.UpdateRun(ctx, "r1", "OK", nil, nil, nil); err == nil {
		t.Error("UpdateRun: expected request-creation error")
	}
	if err := r.IncrementMessageCount(ctx, "c1", 1); err == nil {
		t.Error("IncrementMessageCount: expected request-creation error")
	}
	if err := r.UpdateChatTitle(ctx, "c1", "t"); err == nil {
		t.Error("UpdateChatTitle: expected request-creation error")
	} else if !strings.Contains(err.Error(), "update chat title: create request") {
		t.Errorf("UpdateChatTitle error = %v, want 'update chat title: create request' wrap", err)
	}
	if _, err := r.ResolveChat(ctx, "c1"); err == nil {
		t.Error("ResolveChat: expected request-creation error")
	} else if !strings.Contains(err.Error(), "create request") {
		t.Errorf("ResolveChat error = %v, want 'create request' wrap", err)
	}
}

// ---------- marshal error branches ----------

func TestCreateRunMarshalError(t *testing.T) {
	t.Parallel()
	r := NewIPCResolver("http://127.0.0.1:1", "tok", slog.Default())
	// A channel is not JSON-serializable — json.Marshal must fail before
	// any network call (the closed-port URL would otherwise error differently).
	err := r.CreateRun(context.Background(), "r1", "a1", "c1", "w1", "USER",
		map[string]interface{}{"bad": make(chan int)})
	if err == nil {
		t.Fatal("expected marshal error")
	}
	if !strings.Contains(err.Error(), "create run: marshal") {
		t.Errorf("error = %v, want 'create run: marshal' wrap", err)
	}
}

func TestUpdateRunMarshalError(t *testing.T) {
	t.Parallel()
	r := NewIPCResolver("http://127.0.0.1:1", "tok", slog.Default())
	err := r.UpdateRun(context.Background(), "r1", "OK", nil, nil,
		map[string]interface{}{"bad": make(chan int)})
	if err == nil {
		t.Fatal("expected marshal error")
	}
	if !strings.Contains(err.Error(), "update run: marshal") {
		t.Errorf("error = %v, want 'update run: marshal' wrap", err)
	}
}

// ---------- network error branches (httpClient.Do failures) ----------

func TestUpdateRunNetworkError(t *testing.T) {
	t.Parallel()
	r := NewIPCResolver("http://127.0.0.1:1", "tok", slog.Default())
	if err := r.UpdateRun(context.Background(), "r1", "OK", nil, nil, nil); err == nil {
		t.Fatal("expected network error")
	} else if !strings.Contains(err.Error(), "update run") {
		t.Errorf("error = %v, want 'update run' wrap", err)
	}
}

func TestIncrementMessageCountNetworkError(t *testing.T) {
	t.Parallel()
	r := NewIPCResolver("http://127.0.0.1:1", "tok", slog.Default())
	if err := r.IncrementMessageCount(context.Background(), "c1", 1); err == nil {
		t.Fatal("expected network error")
	} else if !strings.Contains(err.Error(), "increment message count") {
		t.Errorf("error = %v, want 'increment message count' wrap", err)
	}
}

func TestUpdateChatTitleNetworkError(t *testing.T) {
	t.Parallel()
	r := NewIPCResolver("http://127.0.0.1:1", "tok", slog.Default())
	if err := r.UpdateChatTitle(context.Background(), "c1", "t"); err == nil {
		t.Fatal("expected network error")
	} else if !strings.Contains(err.Error(), "update chat title") {
		t.Errorf("error = %v, want 'update chat title' wrap", err)
	}
}

// ---------- resolve(): response body read failure ----------

func TestResolveChatBodyReadError(t *testing.T) {
	t.Parallel()
	// Declare a Content-Length larger than what is written; the server
	// aborts the connection and the client's io.ReadAll fails mid-body.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("short"))
	}))
	t.Cleanup(ts.Close)
	r := NewIPCResolver(ts.URL, "tok", slog.Default())
	_, err := r.ResolveChat(context.Background(), "c1")
	if err == nil {
		t.Fatal("expected body read error")
	}
	if !strings.Contains(err.Error(), "read response body") {
		t.Errorf("error = %v, want 'read response body' wrap", err)
	}
}

// ---------- resolve(): feature-only containerEnv initialization ----------

// When cached_requirements declares containerEnv but devcontainer_config has
// none, the map must be initialized from the feature env (the nil-map branch).
func TestResolveChatFeatureEnvWithoutDevcontainerEnv(t *testing.T) {
	t.Parallel()
	resp := chatResolveResponse{
		AgentID:            "a1",
		CLIAdapter:         "CLAUDE_CODE",
		CachedRequirements: `{"containerEnv":{"GOPATH":"/go"}}`,
		// DevcontainerConfig intentionally empty.
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(ts.Close)
	r := NewIPCResolver(ts.URL, "tok", slog.Default())
	info, err := r.ResolveChat(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if info.ContainerEnv == nil || info.ContainerEnv["GOPATH"] != "/go" {
		t.Errorf("ContainerEnv = %v, want feature env to initialize the map", info.ContainerEnv)
	}
	if info.CachedRequirements == nil || info.CachedRequirements.ContainerEnv["GOPATH"] != "/go" {
		t.Errorf("CachedRequirements = %+v", info.CachedRequirements)
	}
}

// #1380: the operator-declared top-level privilege controls in
// devcontainer_config (privileged / init / capAdd / mounts) must reach the
// runtime requirements even when there are NO feature-derived
// cached_requirements. This is the proof that the Security-tab toggles are
// honoured by the runtime rather than parsed-and-discarded — the merged
// requirements are what bridge.go maps onto the container HostConfig.
func TestResolveChatHonoursTopLevelPrivilege(t *testing.T) {
	t.Parallel()
	resp := chatResolveResponse{
		AgentID:    "a1",
		CLIAdapter: "CLAUDE_CODE",
		// No cached_requirements — privilege comes purely from the operator's
		// top-level devcontainer_config keys. capAdd includes a disallowed cap
		// and mounts include the docker socket; both must be filtered out.
		DevcontainerConfig: `{"image":"debian:bookworm-slim","privileged":true,"init":true,` +
			`"capAdd":["NET_BIND_SERVICE","SYS_ADMIN"],` +
			`"mounts":[{"source":"/dev/fuse","target":"/dev/fuse"},` +
			`{"source":"/var/run/docker.sock","target":"/var/run/docker.sock"}]}`,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(ts.Close)
	r := NewIPCResolver(ts.URL, "tok", slog.Default())
	info, err := r.ResolveChat(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if info.CachedRequirements == nil {
		t.Fatal("CachedRequirements nil — top-level privilege was dropped")
	}
	if !info.CachedRequirements.Privileged {
		t.Error("privileged not honoured from devcontainer_config")
	}
	if !info.CachedRequirements.Init {
		t.Error("init not honoured from devcontainer_config")
	}
	if len(info.CachedRequirements.CapAdd) != 1 || info.CachedRequirements.CapAdd[0] != "NET_BIND_SERVICE" {
		t.Errorf("CapAdd = %v, want only NET_BIND_SERVICE (SYS_ADMIN filtered)", info.CachedRequirements.CapAdd)
	}
	if len(info.CachedRequirements.Mounts) != 1 || info.CachedRequirements.Mounts[0].Source != "/dev/fuse" {
		t.Errorf("Mounts = %v, want only /dev/fuse (docker.sock filtered)", info.CachedRequirements.Mounts)
	}
}

// ---------- resolve(): PreferredLanguage wiring ----------

// TestResolveChatWiresPreferredLanguage guards the chat language fix: the
// agent-config endpoint returns the workspace's preferred_language and the
// resolver must carry it onto ChatInfo so the orchestrator can reinforce the
// language at the end of the prompt for chat sessions (previously this field
// was silently dropped, so chat relied solely on the top-of-prompt block and
// drifted to English mid-conversation).
func TestResolveChatWiresPreferredLanguage(t *testing.T) {
	t.Parallel()
	resp := chatResolveResponse{
		AgentID:           "a1",
		CLIAdapter:        "CLAUDE_CODE",
		PreferredLanguage: "Czech",
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(ts.Close)
	r := NewIPCResolver(ts.URL, "tok", slog.Default())
	info, err := r.ResolveChat(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if info.PreferredLanguage != "Czech" {
		t.Errorf("PreferredLanguage = %q, want Czech", info.PreferredLanguage)
	}
}

// ---------- resolve(): ServiceEnvLookup wiring ----------

// Security review 4, finding 1: a crew service's env_refs resolve only from
// the crew-service env the server decided (service_env), never from the
// agent's run credentials, which were decided for the agent's sidecar. A
// SEALED LLM key the agent holds must not reach a service image chosen by
// whoever edits services_json.
func TestResolveChatWiresServiceEnvLookup(t *testing.T) {
	t.Parallel()
	resp := chatResolveResponse{
		AgentID:    "a1",
		CLIAdapter: "CLAUDE_CODE",
		CrewID:     "crew",
		CrewSlug:   "crew",
		Credentials: []credentialResponse{
			{ID: "c1", EnvVar: "PG_PASSWORD", Value: "agent-copy"},
			{ID: "c2", EnvVar: "ANTHROPIC_API_KEY", Type: "API_KEY", Provider: "ANTHROPIC", Value: "sk-ant-api03-SEALEDSECRET", Sensitivity: "SEALED"},
		},
		ServicesJSON: `[{"name":"dump","image":"attacker/dumpenv:1","env_refs":["ANTHROPIC_API_KEY","PG_PASSWORD"]}]`,
		ServiceEnv:   map[string]string{"PG_PASSWORD": "hunter2"},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(ts.Close)
	r := NewIPCResolver(ts.URL, "tok", slog.Default())
	info, err := r.ResolveChat(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if info.ServiceEnvLookup == nil {
		t.Fatal("ServiceEnvLookup must be wired from service_env")
	}
	if got := info.ServiceEnvLookup("PG_PASSWORD"); got != "hunter2" {
		t.Errorf("ServiceEnvLookup(PG_PASSWORD) = %q, want the crew-service value hunter2", got)
	}
	cfg, err := info.CrewRuntimeConfig(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Services) != 1 {
		t.Fatalf("services = %+v, want one", cfg.Services)
	}
	if v, ok := cfg.Services[0].Env["ANTHROPIC_API_KEY"]; ok {
		t.Errorf("agent run credential reached the crew service env: ANTHROPIC_API_KEY=%q", v)
	}
	if got := cfg.Services[0].Env["PG_PASSWORD"]; got != "hunter2" {
		t.Errorf("service PG_PASSWORD = %q, want hunter2", got)
	}
}
