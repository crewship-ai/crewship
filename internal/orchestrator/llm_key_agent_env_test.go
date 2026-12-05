package orchestrator

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
)

// Security review 2026-12-05, finding 2: an LLM key the API tier passes as
// sidecar-held (PROTECTED, SEALED allowed) must not reach the agent env unless
// Decide(agent_env) allows it. Synthetic values only.

const (
	sealedLLMValue = "sk-ant-sealed-synthetic-0001"
	plainLLMValue  = "sk-openai-plain-synthetic-0002"
)

func llmKeyCreds(exception bool) []Credential {
	return []Credential{
		{ID: "cred-sealed", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: sealedLLMValue, Type: "API_KEY", Provider: "ANTHROPIC", Sensitivity: creddelivery.SensitivitySealed, AgentDeliveryException: exception},
		{ID: "cred-plain", EnvVarName: "OPENAI_API_KEY", PlainValue: plainLLMValue, Type: "API_KEY", Provider: "OPENAI", AgentDeliveryException: exception},
	}
}

var llmKeyAdapters = []struct {
	adapter, model string
}{
	{"CLAUDE_CODE", "claude-sonnet-4-5"},
	{"CODEX_CLI", "gpt-5"},
	{"GEMINI_CLI", "gemini-2.5-pro"},
	{"OPENCODE", "anthropic/claude-sonnet-4-5"},
	{"CURSOR_CLI", "auto"},
	{"FACTORY_DROID", "claude-sonnet-4-5"},
}

func envHas(env []string, value string) bool {
	return strings.Contains(strings.Join(env, "\n"), value)
}

// Per adapter, sidecar path and no-sidecar path (peer query, sidecar off): a
// SEALED key never reaches the env; a plain key without an exception reaches
// it only with delivery_v2 off, and only where the CLI reads it from env.
func TestLLMKeyAgentEnv_PerAdapterNoRealKeyWithoutDecision(t *testing.T) {
	for _, a := range llmKeyAdapters {
		for _, v2 := range []bool{false, true} {
			req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: a.adapter, LLMModel: a.model, Credentials: llmKeyCreds(false)}
			req.credDeliveryV2 = v2

			env := BuildEnvVarsSidecar(req, false)
			if envHas(env, sealedLLMValue) {
				t.Errorf("%s v2=%v sidecar path: SEALED key in agent env", a.adapter, v2)
			}
			wantPlain := a.adapter == "OPENCODE" && !v2
			if got := envHas(env, plainLLMValue); got != wantPlain {
				t.Errorf("%s v2=%v sidecar path: plain key in env = %v, want %v", a.adapter, v2, got, wantPlain)
			}

			for _, e := range AgentEnvCredentialExposures(req, false) {
				if e.EnvVarName == "ANTHROPIC_API_KEY" {
					t.Errorf("%s v2=%v: withheld SEALED key reported as exposed", a.adapter, v2)
				}
			}

			refusals := credentialWriteRefusals(req, true, false, nil)
			if a.adapter != "OPENCODE" {
				if len(refusals) != 0 {
					t.Errorf("%s v2=%v: refusals %+v for a sidecar-held key", a.adapter, v2, refusals)
				}
			} else {
				assertLLMKeyRefusals(t, a.adapter+" sidecar", refusals, v2)
			}

			plainEnv := BuildEnvVars(req, nil, false)
			if envHas(plainEnv, sealedLLMValue) {
				t.Errorf("%s v2=%v no-sidecar path: SEALED key in agent env", a.adapter, v2)
			}
			if got := envHas(plainEnv, plainLLMValue); got != !v2 {
				t.Errorf("%s v2=%v no-sidecar path: plain key in env = %v, want %v", a.adapter, v2, got, !v2)
			}
			assertLLMKeyRefusals(t, a.adapter+" no-sidecar", credentialWriteRefusals(req, false, false, nil), v2)
		}
	}
}

func assertLLMKeyRefusals(t *testing.T, label string, refusals []credWriteEvent, v2 bool) {
	t.Helper()
	got := map[string]credWriteEvent{}
	for _, r := range refusals {
		got[r.CredentialID] = r
	}
	if r, ok := got["cred-sealed"]; !ok || !r.Enforced || r.Decision.Reason != creddelivery.ReasonSealedAgent {
		t.Errorf("%s v2=%v: SEALED refusal = %+v (present=%v), want enforced %s", label, v2, r, ok, creddelivery.ReasonSealedAgent)
	}
	if r, ok := got["cred-plain"]; !ok || r.Enforced != v2 || r.Decision.Reason != creddelivery.ReasonNoProtectedPath {
		t.Errorf("%s v2=%v: plain refusal = %+v (present=%v), want enforced=%v %s", label, v2, r, ok, v2, creddelivery.ReasonNoProtectedPath)
	}
	err := credentialWriteRefusedError(refusals, false)
	if err == nil || !strings.Contains(err.Error(), "cred-sealed") {
		t.Errorf("%s v2=%v: run error = %v, want one naming cred-sealed", label, v2, err)
	}
	if err != nil && (strings.Contains(err.Error(), sealedLLMValue) || strings.Contains(err.Error(), plainLLMValue)) {
		t.Fatalf("%s: run error carries a value: %v", label, err)
	}
	if err != nil && strings.Contains(err.Error(), "cred-plain") != v2 {
		t.Errorf("%s v2=%v: run error %q names the plain key = %v, want %v", label, v2, err, !v2, v2)
	}
}

// An admin exception lets a non-SEALED key into the agent env with the flag
// on; SEALED stays out whatever the exception says.
func TestLLMKeyAgentEnv_AdminExceptionDeliversNonSealed(t *testing.T) {
	req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: "OPENCODE", LLMModel: "anthropic/claude-sonnet-4-5", Credentials: llmKeyCreds(true)}
	req.credDeliveryV2 = true
	for name, env := range map[string][]string{"sidecar": BuildEnvVarsSidecar(req, false), "no-sidecar": BuildEnvVars(req, nil, false)} {
		if !envHas(env, plainLLMValue) {
			t.Errorf("%s: excepted plain key withheld", name)
		}
		if envHas(env, sealedLLMValue) {
			t.Errorf("%s: SEALED key delivered on an exception", name)
		}
	}
	for _, r := range credentialWriteRefusals(req, true, false, nil) {
		if r.CredentialID == "cred-plain" {
			t.Errorf("excepted plain key refused: %+v", r)
		}
	}
}

// The no-sidecar path also withholds the active credential BuildEnvVars is
// handed explicitly.
func TestLLMKeyAgentEnv_NoSidecarActiveCredentialWithheld(t *testing.T) {
	creds := llmKeyCreds(false)
	req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: "CLAUDE_CODE", Credentials: creds}
	if env := BuildEnvVars(req, &creds[0], false); envHas(env, sealedLLMValue) {
		t.Fatal("SEALED active credential written to the agent env")
	}
}

// A key OpenCode's run is proxy-routed to stays in the sidecar, SEALED
// included: no refusal, nothing in the env.
func TestLLMKeyAgentEnv_OpenCodeRoutedProviderStaysProtected(t *testing.T) {
	req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: "OPENCODE", LLMModel: "openrouter/anthropic/claude-sonnet-4.5", Credentials: []Credential{
		{ID: "cred-or", EnvVarName: "OPENROUTER_API_KEY", PlainValue: sealedLLMValue, Type: "API_KEY", Provider: "OPENROUTER", Sensitivity: creddelivery.SensitivitySealed},
	}}
	req.credDeliveryV2 = true
	if envHas(BuildEnvVarsSidecar(req, false), sealedLLMValue) {
		t.Fatal("routed SEALED key in the agent env")
	}
	if r := credentialWriteRefusals(req, true, false, nil); len(r) != 0 {
		t.Fatalf("routed key refused: %+v", r)
	}
}

// LLMKeyInAgentEnv is what the API tier classifies the consumer with.
func TestLLMKeyInAgentEnv_PerAdapter(t *testing.T) {
	anthropic := Credential{ID: "a", EnvVarName: "ANTHROPIC_API_KEY", Type: "API_KEY", Provider: "ANTHROPIC"}
	openrouter := Credential{ID: "o", EnvVarName: "OPENROUTER_API_KEY", Type: "API_KEY", Provider: "OPENROUTER"}
	cases := []struct {
		adapter, provider, model string
		cred                     Credential
		want                     bool
	}{
		{"CLAUDE_CODE", "", "claude-sonnet-4-5", anthropic, false},
		{"CODEX_CLI", "", "gpt-5", Credential{EnvVarName: "OPENAI_API_KEY", Type: "API_KEY", Provider: "OPENAI"}, false},
		{"GEMINI_CLI", "", "gemini-2.5-pro", Credential{EnvVarName: "GEMINI_API_KEY", Type: "API_KEY", Provider: "GOOGLE"}, false},
		{"CURSOR_CLI", "", "auto", anthropic, false},
		{"FACTORY_DROID", "", "x", anthropic, false},
		{"OPENCODE", "", "anthropic/claude-sonnet-4-5", anthropic, true},
		{"OPENCODE", "ANTHROPIC", "claude-sonnet-4-5", anthropic, true},
		{"OPENCODE", "", "openrouter/anthropic/claude-sonnet-4.5", openrouter, false},
		{"OPENCODE", "", "openrouter/anthropic/claude-sonnet-4.5", anthropic, true},
		{"OPENCODE", "", "anthropic/claude-sonnet-4-5", openrouter, true},
		{"OPENCODE", "", "anthropic/claude-sonnet-4-5", Credential{EnvVarName: "ANTHROPIC_API_KEY", Type: "API_KEY", Provider: "ANTHROPIC", HandleOnly: true}, false},
	}
	for _, c := range cases {
		if got := LLMKeyInAgentEnv(c.adapter, c.provider, c.model, c.cred); got != c.want {
			t.Errorf("LLMKeyInAgentEnv(%s, %q, %q, %s) = %v, want %v", c.adapter, c.provider, c.model, c.cred.EnvVarName, got, c.want)
		}
	}
}

// ensureSidecar fails the run on an enforced refusal before anything starts
// (here the no-sidecar path a peer query takes, for a Claude Code agent).
func TestEnsureSidecar_FailsRunOnRefusedLLMKey(t *testing.T) {
	state, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	raw, _ := json.Marshal(RunState{ID: "run-one", Status: "running"})
	if err := state.Set(t.Context(), "agent_runs", "run-one", raw); err != nil {
		t.Fatal(err)
	}
	o := &Orchestrator{logger: covQuietLogger(), state: state}
	req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: "CLAUDE_CODE", SkipSidecar: true, Credentials: llmKeyCreds(false)}
	env, err := o.ensureSidecar(t.Context(), &req, nil, "run-one")
	if err == nil || !strings.Contains(err.Error(), "cred-sealed") {
		t.Fatalf("ensureSidecar err = %v, want a refusal naming cred-sealed", err)
	}
	if !strings.Contains(err.Error(), peerQueryProtectedKeyText) {
		t.Fatalf("ensureSidecar err = %q, want it to say an agent-to-agent query cannot use a protected key yet", err)
	}
	if envHas(env, sealedLLMValue) {
		t.Fatal("env returned with the SEALED key")
	}
	data, _ := state.Get(t.Context(), "agent_runs", "run-one")
	var run RunState
	if json.Unmarshal(data, &run) != nil || run.Status != "error" {
		t.Fatalf("run status = %q, want error", run.Status)
	}
}

const peerQueryProtectedKeyText = "an agent-to-agent query cannot use a protected key yet"

// Only a peer query is told that its way of querying is the reason: a run
// whose sidecar is merely switched off gets the plain refusal.
func TestAgentEnvLLMKeyRefusedError_PeerQueryWording(t *testing.T) {
	req := AgentRunRequest{AgentSlug: "fixture", RunID: "run-one", CLIAdapter: "CLAUDE_CODE", Credentials: llmKeyCreds(false)}
	refusals := credentialWriteRefusals(req, false, false, nil)
	peer := credentialWriteRefusedError(refusals, true)
	if peer == nil || !strings.Contains(peer.Error(), peerQueryProtectedKeyText) || !strings.Contains(peer.Error(), "cred-sealed") {
		t.Fatalf("peer query error = %v, want the agent-to-agent wording naming cred-sealed", peer)
	}
	if strings.Contains(peer.Error(), sealedLLMValue) {
		t.Fatalf("peer query error carries a value: %v", peer)
	}
	plain := credentialWriteRefusedError(refusals, false)
	if plain == nil || strings.Contains(plain.Error(), "agent-to-agent") {
		t.Fatalf("non-peer error = %v, want the plain refusal", plain)
	}
}
