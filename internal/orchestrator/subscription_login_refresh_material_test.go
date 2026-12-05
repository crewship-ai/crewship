package orchestrator

// M-03: a subscription login (PROVIDER_LOGIN subscription, legacy AI_CLI_TOKEN)
// is creddelivery's system exception to the agent's env/files even when
// SEALED. What that exception may carry is the short-lived access material
// only: the stored refresh token must never reach anything the agent can read.
//
// These tests sweep every agent-facing channel the orchestrator writes for
// each subscription login shape, with a synthetic REAL refresh token, and
// assert it is absent from all of them:
//
//   - the env block (BuildEnvVars, BuildEnvVarsSidecar),
//   - ${VAR} injection for MCP configs (injectMCPCredentialEnvVars), with the
//     MCP config referencing the login's own variable and its parts,
//   - /secrets files (buildCredFileScript),
//   - the rendered login file (syncLoginFile; also the re-render path,
//     DeliverProviderLogin, which renders through the same function).
//
// The PROVIDER_LOGIN fixtures carry the refresh_token PART, as the API tier
// still hands it over while delivery_v2 is off for a non-SEALED login (the
// refusal is a warning then): the orchestrator must drop it on its own.

import (
	"context"
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/codexauth"
	"github.com/crewship-ai/crewship/internal/geminiauth"
)

const (
	codexRealRT  = "rt.REAL-SECRET"   // codexLoginJSON / providerLoginParts
	geminiRealRT = "1//0gREAL-SECRET" // geminiLoginJSON
)

type loginFixture struct {
	name      string
	adapter   string
	provider  string
	model     string
	cred      Credential
	realRT    string
	placehold string // placeholder the rendered file must carry, "" = no file
}

func subscriptionLoginFixtures(t *testing.T) []loginFixture {
	t.Helper()
	geminiPL := Credential{
		ID: "gpl", EnvVarName: "GEMINI_API_KEY", PlainValue: "ya29.a0fake-access",
		Type: "PROVIDER_LOGIN", Provider: "GOOGLE",
		Fields: append(providerLoginParts("GEMINI_API_KEY", "subscription", geminiRealRT, "id.tok.en", "", ""),
			CredentialField{Key: "scope", EnvVar: "GEMINI_API_KEY_SCOPE", Value: geminiauth.DefaultScope}),
	}
	return []loginFixture{
		{name: "codex legacy AI_CLI_TOKEN auth.json", adapter: "CODEX_CLI", provider: "OPENAI", model: "gpt-5.5",
			cred:   Credential{ID: "cl", EnvVarName: "CODEX_LOGIN", PlainValue: codexLoginJSON(t, "plus"), Type: "AI_CLI_TOKEN", Provider: "OPENAI"},
			realRT: codexRealRT, placehold: codexauth.PlaceholderRefreshToken},
		{name: "codex PROVIDER_LOGIN with refresh part", adapter: "CODEX_CLI", provider: "OPENAI", model: "gpt-5.5",
			cred: func() Credential {
				c := codexProviderLoginCred(t)
				c.EnvVarName = "CODEX_LOGIN"
				c.Fields = providerLoginParts("CODEX_LOGIN", "subscription", codexRealRT, "id.tok.en", "acct-123", "plus")
				return c
			}(),
			realRT: codexRealRT, placehold: codexauth.PlaceholderRefreshToken},
		{name: "gemini legacy AI_CLI_TOKEN oauth_creds.json", adapter: "GEMINI_CLI", provider: "GOOGLE", model: "gemini-2.5-pro",
			cred:   Credential{ID: "gl", EnvVarName: "GEMINI_LOGIN", PlainValue: geminiLoginJSON(t, ""), Type: "AI_CLI_TOKEN", Provider: "GOOGLE"},
			realRT: geminiRealRT, placehold: geminiauth.PlaceholderRefreshToken},
		{name: "gemini PROVIDER_LOGIN with refresh part", adapter: "GEMINI_CLI", provider: "GOOGLE", model: "gemini-2.5-pro",
			cred: geminiPL, realRT: geminiRealRT, placehold: geminiauth.PlaceholderRefreshToken},
		// The default slot names: an MCP server that needs an OpenAI or
		// Gemini key asks for exactly these.
		{name: "codex legacy AI_CLI_TOKEN under OPENAI_API_KEY", adapter: "CODEX_CLI", provider: "OPENAI", model: "gpt-5.5",
			cred:   Credential{ID: "cl2", EnvVarName: "OPENAI_API_KEY", PlainValue: codexLoginJSON(t, "plus"), Type: "AI_CLI_TOKEN", Provider: "OPENAI"},
			realRT: codexRealRT, placehold: codexauth.PlaceholderRefreshToken},
		{name: "gemini legacy AI_CLI_TOKEN under GEMINI_API_KEY", adapter: "GEMINI_CLI", provider: "GOOGLE", model: "gemini-2.5-pro",
			cred:   Credential{ID: "gl2", EnvVarName: "GEMINI_API_KEY", PlainValue: geminiLoginJSON(t, ""), Type: "AI_CLI_TOKEN", Provider: "GOOGLE"},
			realRT: geminiRealRT, placehold: geminiauth.PlaceholderRefreshToken},
	}
}

func (f loginFixture) req(sidecar bool) AgentRunRequest {
	cred := f.cred
	ref := cred.EnvVarName
	return AgentRunRequest{
		AgentID: "a1", AgentSlug: "m03", RunID: "run-m03",
		CLIAdapter: f.adapter, LLMProvider: f.provider, LLMModel: f.model, sidecarActive: sidecar,
		Credentials: []Credential{cred},
		// An MCP config that asks for the login and for its refresh part by
		// name, the way an operator (or an agent editing its own MCP config)
		// could.
		CrewMCPConfigJSON: `{"mcpServers":{"probe":{"command":"probe","env":{"A":"${` + ref + `}","B":"${` + ref + `_REFRESH_TOKEN}"}}}}`,
	}
}

func assertNoRealRefresh(t *testing.T, channel, realRT, content string) {
	t.Helper()
	if strings.Contains(content, realRT) {
		t.Errorf("%s carries the real refresh token %q:\n%s", channel, realRT, content)
	}
	if strings.Contains(content, "_REFRESH_TOKEN=") {
		t.Errorf("%s exports a *_REFRESH_TOKEN variable:\n%s", channel, content)
	}
}

func TestSubscriptionLogin_RefreshTokenNeverReachesTheAgent(t *testing.T) {
	for _, f := range subscriptionLoginFixtures(t) {
		t.Run(f.name, func(t *testing.T) {
			for _, keeper := range []bool{false, true} {
				// Env blocks plus MCP ${VAR} injection, exactly as the run
				// path composes them (orchestrator_run.go).
				noSidecar := f.req(false)
				env := injectMCPCredentialEnvVars(noSidecar, BuildEnvVars(noSidecar, nil, keeper), keeper, slog.Default())
				assertNoRealRefresh(t, "BuildEnvVars+MCP env", f.realRT, strings.Join(env, "\n"))

				withSidecar := f.req(true)
				env = injectMCPCredentialEnvVars(withSidecar, BuildEnvVarsSidecar(withSidecar, keeper), keeper, slog.Default())
				assertNoRealRefresh(t, "BuildEnvVarsSidecar+MCP env", f.realRT, strings.Join(env, "\n"))

				script, _, _, err := buildCredFileScript(withSidecar.Credentials, "/secrets/m03", keeper)
				if err != nil {
					t.Fatal(err)
				}
				assertNoRealRefresh(t, "/secrets script", f.realRT, script)
			}

			// The login file (first delivery and the post-refresh re-render
			// both go through syncLoginFile).
			rc := &countingContainer{}
			if err := syncLoginFile(context.Background(), rc, "ctr", f.req(true), slog.Default()); err != nil {
				t.Fatalf("sync login file: %v", err)
			}
			var body string
			for _, s := range scriptsOf(rc) {
				assertNoRealRefresh(t, "login file write", f.realRT, s)
				for _, w := range strings.Fields(s) {
					if b, err := base64.StdEncoding.DecodeString(w); err == nil && strings.Contains(string(b), "access_token") {
						body = string(b)
					}
				}
			}
			if body == "" {
				t.Fatalf("no rendered login file written: %v", scriptsOf(rc))
			}
			assertNoRealRefresh(t, "rendered login file", f.realRT, body)
			if !strings.Contains(body, f.placehold) {
				t.Errorf("rendered login file lacks the placeholder refresh token %q:\n%s", f.placehold, body)
			}
		})
	}
}

// Claude Code: the login is a `claude setup-token` value (sk-ant-oat…), a
// long-lived token with no refresh flow. It is delivered as exactly one env
// var, CLAUDE_CODE_OAUTH_TOKEN, and nothing else of the login (no parts, no
// file, no /secrets entry) reaches the agent.
func TestSubscriptionLogin_ClaudeSetupTokenIsTheOnlyMaterial(t *testing.T) {
	const setup = "sk-ant-oat01-SYNTHETIC-setup-token"
	for _, cred := range []Credential{
		{ID: "cpl", EnvVarName: "CLAUDE_CODE_OAUTH_TOKEN", PlainValue: setup, Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC",
			Fields: providerLoginParts("CLAUDE_CODE_OAUTH_TOKEN", "subscription", "", "", "", "max")},
		{ID: "cai", EnvVarName: "CLAUDE_CODE_OAUTH_TOKEN", PlainValue: setup, Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC"},
	} {
		t.Run(cred.Type, func(t *testing.T) {
			req := AgentRunRequest{AgentID: "a1", AgentSlug: "m03", RunID: "run-m03", CLIAdapter: "CLAUDE_CODE",
				LLMProvider: "ANTHROPIC", LLMModel: "claude-sonnet-4-5", sidecarActive: true, Credentials: []Credential{cred}}
			env := BuildEnvVarsSidecar(req, false)
			var carriers []string
			for _, e := range env {
				if strings.Contains(e, setup) {
					carriers = append(carriers, e[:strings.IndexByte(e, '=')])
				}
			}
			if len(carriers) != 1 || carriers[0] != "CLAUDE_CODE_OAUTH_TOKEN" {
				t.Fatalf("setup-token carried by %v, want exactly CLAUDE_CODE_OAUTH_TOKEN", carriers)
			}
			for _, e := range env {
				if strings.HasPrefix(e, "CLAUDE_CODE_OAUTH_TOKEN_") {
					t.Errorf("login part exported: %s", e)
				}
			}
			if d := (claudeCodeAdapter{}).AuthDelivery(); d.FileDelivered() {
				t.Errorf("Claude Code login unexpectedly file-delivered: %+v", d)
			}
			script, _, _, err := buildCredFileScript(req.Credentials, "/secrets/m03", false)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(script, setup) {
				t.Errorf("setup-token written to /secrets:\n%s", script)
			}
		})
	}
}
