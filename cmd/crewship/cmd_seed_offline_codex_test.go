package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
	"github.com/crewship-ai/crewship/internal/llm"
)

func TestSeedOfflineCodexFlags(t *testing.T) {
	for _, name := range []string{"offline-demo", "offline-codex", "codex-auth-file", "dataset", "password", "with-evals"} {
		if !strings.Contains(seedCmd.UsageString(), "--"+name) {
			t.Fatalf("missing --%s", name)
		}
	}
	for _, mode := range []string{"online", "login", "env", "full", "tour"} {
		t.Run(mode, func(t *testing.T) {
			s := covSeedStub(t)
			covSetupRunSeed(t, s)
			t.Setenv(seedCodexAuthFileEnv, "")
			covSetFlag(t, seedCmd, "offline-codex", "true")
			if mode != "online" {
				covSetFlag(t, seedCmd, "offline-demo", "true")
			}
			switch mode {
			case "login":
				covSetFlag(t, seedCmd, "codex-auth-file", "invalid")
			case "env":
				t.Setenv(seedCodexAuthFileEnv, "invalid")
			case "full":
				covSetFlag(t, seedCmd, "dataset", "full")
			case "tour":
				covSetFlag(t, seedCmd, "ui-tour", "true")
			}
			err := runSeed(seedCmd, nil)
			if err == nil || len(s.Calls()) != 0 {
				t.Fatalf("expected rejection before requests, got %v", err)
			}
			if (mode == "login" || mode == "env") && !strings.Contains(err.Error(), "cannot be combined with a Codex login") {
				t.Fatal(err)
			}
		})
	}
}

func TestSeedOfflineCodexFresh(t *testing.T) {
	for _, mode := range []string{"default", "codex", "conflict", "default-conflict"} {
		t.Run(mode, func(t *testing.T) {
			s := covSeedStub(t)
			covSetupRunSeed(t, s)
			t.Setenv(seedCodexAuthFileEnv, "")
			t.Setenv("SEED_ANTHROPIC_API_KEY", "")
			covSetFlag(t, seedCmd, "offline-demo", "true")
			covSetFlag(t, seedCmd, "with-evals", "true")
			codex := mode == "codex" || mode == "conflict"
			if codex {
				covSetFlag(t, seedCmd, "offline-codex", "true")
			}
			path := "/api/v1/workspaces/" + covSeedWSID + "/pipelines/save"
			if strings.Contains(mode, "conflict") {
				s.OnPost(path, clitest.JSONResponse(409, map[string]string{"error": "exists"}))
			}
			_, err := covCaptureStdout(t, func() error { return runSeed(seedCmd, nil) })
			if mode == "conflict" {
				if err == nil || !strings.Contains(err.Error(), "existing starter routines") {
					t.Fatalf("conflict: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(s.CallsFor("POST", "/api/v1/bootstrap")) != 1 {
				t.Fatal("expected fresh bootstrap")
			}
			for _, c := range s.Calls() {
				if c.Method == "POST" && (strings.HasSuffix(c.Path, "/provision") || strings.HasSuffix(c.Path, "/run") || (strings.HasPrefix(c.Path, "/api/v1/agents/") && strings.HasSuffix(c.Path, "/credentials"))) {
					t.Fatalf("unexpected %s", c.Path)
				}
				if c.Method == "POST" && c.Path == "/api/v1/credentials" {
					var entry struct{ Provider, Type string }
					if err := json.Unmarshal(c.Body, &entry); err != nil {
						t.Fatal(err)
					}
					if entry.Type == "PROVIDER_LOGIN" || entry.Provider == "ANTHROPIC" || entry.Provider == "OPENAI" {
						t.Fatal("unexpected model credential")
					}
				}
				if strings.Contains(c.Path, "/pipelines/") && c.Method != "GET" && !strings.HasSuffix(c.Path, "/appearance") && (c.Method != "POST" || c.Path != path) {
					t.Fatal("rewrote a pipeline")
				}
			}
			routines := s.CallsFor("POST", path)
			if len(routines) == 0 {
				t.Fatal("no routines")
			}
			sawProvider, sawOverride := false, false
			for _, c := range routines {
				body := string(c.Body)
				if codex && (strings.Contains(body, `"provider":"ANTHROPIC"`) || strings.Contains(body, `"model_override":"claude-`)) {
					t.Fatal("Claude requirement in Codex routine")
				}
				sawProvider = sawProvider || strings.Contains(body, `"provider":"OPENAI"`)
				sawOverride = sawOverride || strings.Contains(body, `"model_override":"codex:`)
			}
			if codex && (!sawProvider || !sawOverride) {
				t.Fatal("missing Codex routine configuration")
			}
			if !codex && sawOverride {
				t.Fatal("changed default routines")
			}
			agents := map[string]map[string]any{}
			for _, c := range s.CallsFor("POST", "/api/v1/agents") {
				var a map[string]any
				if err := json.Unmarshal(c.Body, &a); err != nil {
					t.Fatal(err)
				}
				agents[a["slug"].(string)] = a
			}
			for _, f := range seeddata.ActiveAgents() {
				a := agents[f.Slug]
				adapter, provider, model := f.CLIAdapter, f.LLMProvider, f.LLMModel
				if codex && adapter == "CLAUDE_CODE" {
					adapter, provider, model = "CODEX_CLI", "OPENAI", llm.AdapterDefaultModel("CODEX_CLI")
				}
				if a["cli_adapter"] != adapter || a["llm_provider"] != provider || a["llm_model"] != model {
					t.Fatalf("unexpected model for %s", f.Slug)
				}
			}
			if mode == "codex" {
				checkOfflineCodexFullModel(t, agents)
			}
		})
	}
}

// Feed the actual offline creation payloads to the full dataset model gate.
func checkOfflineCodexFullModel(t *testing.T, agents map[string]map[string]any) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"auth_mode":"chatgpt","tokens":{"id_token":"id","access_token":"access","refresh_token":"fixture","account_id":"account"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(seedCodexAuthFileEnv, path)
	for _, mode := range []string{"match", "owner", "adapter"} {
		t.Run(mode, func(t *testing.T) {
			s := clitest.NewStubServer()
			defer s.Close()
			login := map[string]any{"id": "login", "name": "CODEX_DEMO_LOGIN", "provider": "OPENAI", "type": "PROVIDER_LOGIN", "scope": "WORKSPACE", "created_by_actor_type": "user", "created_by_actor_id": "owner", "login": map[string]string{"owner_user_id": "owner", "mode": "subscription"}}
			s.OnGet("/api/v1/credentials", clitest.JSONResponse(200, []any{login}))
			s.OnGet("/api/v1/credentials/login", clitest.JSONResponse(200, login))
			var list []map[string]string
			for _, f := range seeddata.ActiveAgents() {
				if f.CLIAdapter != "CLAUDE_CODE" {
					continue
				}
				id := "agent-" + f.Slug
				list = append(list, map[string]string{"id": id, "slug": f.Slug})
				a := agents[f.Slug]
				row := map[string]any{"id": id, "slug": f.Slug, "workspace_id": covWS, "created_by_user_id": "owner", "crew": map[string]string{"slug": f.CrewSlug}, "cli_adapter": a["cli_adapter"], "llm_provider": a["llm_provider"], "pays_with": map[string]string{"credential_id": "login"}}
				if mode == "owner" {
					row["created_by_user_id"] = "other"
				}
				if mode == "adapter" {
					row["cli_adapter"] = "CLAUDE_CODE"
				}
				s.OnGet("/api/v1/agents/"+id, clitest.JSONResponse(200, row))
			}
			if len(list) == 0 {
				t.Fatal("no model agents")
			}
			s.OnGet("/api/v1/agents", clitest.JSONResponse(200, list))
			changed, err := seedDatasetModel(newSeedClient(s), "owner")
			if changed || (mode == "match") != (err == nil) || (err != nil && !strings.Contains(err.Error(), "identity or model differs")) {
				t.Fatalf("changed=%v error=%v", changed, err)
			}
		})
	}
}

func TestSeedOfflineCodexBinaryHelp(t *testing.T) {
	binary := buildCrewshipBinary(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, binary, "seed", "--help")
	c.Dir = t.TempDir()
	c.Env = []string{"HOME=" + c.Dir, "NO_COLOR=1"}
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"offline-demo", "offline-codex", "password-stdin", "server", "dataset", "codex-auth-file", "password", "with-evals"} {
		if !strings.Contains(string(out), "--"+name) {
			t.Fatalf("missing --%s in binary help", name)
		}
	}
}
