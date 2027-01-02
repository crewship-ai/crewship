package orchestrator

import (
	"slices"
	"strings"
	"testing"
)

func TestCodexAdapter_RoutesCredentialProviderThroughSidecar(t *testing.T) {
	req := AgentRunRequest{
		CLIAdapter:    "CODEX_CLI",
		LLMProvider:   "OPENROUTER",
		LLMModel:      "openrouter/anthropic/claude-sonnet-4",
		UserMessage:   "hello",
		sidecarActive: true,
		Credentials: []Credential{{
			Provider:   "OPENROUTER",
			EnvVarName: "OPENROUTER_API_KEY",
			PlainValue: "sk-or-v1-secret",
		}},
	}

	cmd := (codexAdapter{}).BuildCommand(req)
	wantArgs := []string{
		`model_provider="crewship"`,
		`model_providers.crewship.name="OpenRouter"`,
		`model_providers.crewship.base_url="http://127.0.0.1:9119/llm/openrouter"`,
		`model_providers.crewship.env_key="OPENAI_API_KEY"`,
		`model_providers.crewship.wire_api="responses"`,
	}
	for _, want := range wantArgs {
		if !slices.Contains(cmd, want) {
			t.Errorf("missing Codex provider override %q in %v", want, cmd)
		}
	}
	modelAt := slices.Index(cmd, "--model")
	if modelAt < 0 || modelAt+1 >= len(cmd) || cmd[modelAt+1] != "anthropic/claude-sonnet-4" {
		t.Errorf("Codex must receive the provider-local model id, got %v", cmd)
	}
}

func TestCodexAdapter_DoesNotRouteWithoutSidecarOrCredential(t *testing.T) {
	base := AgentRunRequest{
		CLIAdapter:  "CODEX_CLI",
		LLMProvider: "OPENROUTER",
		LLMModel:    "openrouter/openai/gpt-5",
		UserMessage: "hello",
	}

	for _, req := range []AgentRunRequest{
		base,
		func() AgentRunRequest {
			r := base
			r.sidecarActive = true
			return r
		}(),
	} {
		cmd := (codexAdapter{}).BuildCommand(req)
		if strings.Contains(strings.Join(cmd, " "), "model_provider") {
			t.Errorf("speculative Codex route emitted without both sidecar and credential: %v", cmd)
		}
		modelAt := slices.Index(cmd, "--model")
		if modelAt < 0 || modelAt+1 >= len(cmd) || cmd[modelAt+1] != base.LLMModel {
			t.Errorf("unrouted Codex model changed: %v", cmd)
		}
	}
}

// The crew container is the boundary for tool-enabled Codex, as for Claude
// Code. No consent, environment override or sidecar state changes that, and
// MINIMAL stays read-only.
func TestCodexAdapterContainerBoundary(t *testing.T) {
	t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "")
	for _, tc := range []struct {
		name, profile, mode string
		active, skip        bool
		want                string
	}{
		{"coding", "CODING", "restricted", true, false, "danger-full-access"},
		{"full", "FULL", "free", true, false, "danger-full-access"},
		{"default profile", "", "", false, false, "danger-full-access"},
		{"no sidecar", "CODING", "restricted", false, true, "danger-full-access"},
		{"minimal", "MINIMAL", "free", true, false, "read-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := (codexAdapter{}).BuildCommand(AgentRunRequest{ToolProfile: tc.profile, NetworkMode: tc.mode,
				runtimeNetworkKnown: true, sidecarActive: tc.active, sidecarHealthy: tc.active, SkipSidecar: tc.skip})
			at := slices.Index(cmd, "--sandbox")
			if at < 0 || cmd[at+1] != tc.want {
				t.Fatalf("sandbox = %v, want %s", cmd, tc.want)
			}
			if !slices.Contains(cmd, "approval_policy=never") {
				t.Fatal("missing non-interactive approval policy")
			}
			for _, arg := range cmd {
				if strings.HasPrefix(arg, "sandbox_workspace_write.") {
					t.Fatalf("nested sandbox option emitted: %v", cmd)
				}
			}
		})
	}
	// The retired global override is no longer consulted either way.
	t.Setenv("CREWSHIP_CODEX_SANDBOX_MODE", "danger-full-access")
	cmd := (codexAdapter{}).BuildCommand(AgentRunRequest{ToolProfile: "MINIMAL"})
	if at := slices.Index(cmd, "--sandbox"); at < 0 || cmd[at+1] != "read-only" {
		t.Fatalf("override changed MINIMAL: %v", cmd)
	}
}

func TestBuildEnvVarsSidecar_CodexCustomProviderKeepsRealKeyOut(t *testing.T) {
	req := AgentRunRequest{
		CLIAdapter:  "CODEX_CLI",
		LLMProvider: "OPENROUTER",
		LLMModel:    "openrouter/openai/gpt-5",
		Credentials: []Credential{{
			Provider:   "OPENROUTER",
			EnvVarName: "OPENROUTER_API_KEY",
			PlainValue: "sk-or-v1-secret",
		}},
	}

	env := BuildEnvVarsSidecar(req, true)
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "sk-or-v1-secret") {
		t.Fatalf("real OpenRouter key entered Codex environment:\n%s", joined)
	}
	if !strings.Contains(joined, "OPENAI_API_KEY=sk-dummy-crewship-sidecar") {
		t.Fatalf("Codex disposable key missing:\n%s", joined)
	}
}

// The apps and plugins of the ChatGPT account behind the sign-in stay out of
// every run, whatever its tool profile.
func TestCodexAdapter_LeavesTheAccountsOwnAppsOut(t *testing.T) {
	for _, profile := range []string{"", "MINIMAL"} {
		cmd := (codexAdapter{}).BuildCommand(AgentRunRequest{CLIAdapter: "CODEX_CLI", UserMessage: "hello", ToolProfile: profile})
		for _, off := range []string{"features.apps=false", "features.remote_plugin=false", "features.plugins=false"} {
			if at := slices.Index(cmd, off); at < 1 || cmd[at-1] != "--config" || at > slices.Index(cmd, "--") {
				t.Errorf("profile %q: %s is missing in %v", profile, off, cmd)
			}
		}
	}
}
