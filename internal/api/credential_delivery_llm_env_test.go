package api

import (
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// Security review 2026-12-05, finding 2: the consumer of an LLM key depends on
// the CLI that runs. OpenCode reads the real key from its env for every
// provider its model is not proxy-routed to, so the gate and the mode view
// must call that key the agent env's, not the sidecar's. Synthetic values only.

func TestAgentRunConsumer_AdapterAware(t *testing.T) {
	anthropic := deliveredCredential{ID: "a", Type: "API_KEY", Provider: "ANTHROPIC", EnvVar: "ANTHROPIC_API_KEY"}
	openai := deliveredCredential{ID: "o", Type: "API_KEY", Provider: "OPENAI", EnvVar: "OPENAI_API_KEY"}
	google := deliveredCredential{ID: "g", Type: "API_KEY", Provider: "GOOGLE", EnvVar: "GEMINI_API_KEY"}
	openrouter := deliveredCredential{ID: "r", Type: "API_KEY", Provider: "OPENROUTER", EnvVar: "OPENROUTER_API_KEY"}
	cursor := deliveredCredential{ID: "c", Type: "API_KEY", Provider: "CURSOR", EnvVar: "CURSOR_API_KEY"}
	factory := deliveredCredential{ID: "f", Type: "API_KEY", Provider: "FACTORY", EnvVar: "FACTORY_API_KEY"}
	const (
		proxy = creddelivery.ConsumerSidecarProxy
		env   = creddelivery.ConsumerAgentEnv
	)
	cases := []struct {
		name string
		d    deliveredCredential
		run  agentRunShape
		want creddelivery.Consumer
	}{
		{"claude code anthropic", anthropic, agentRunShape{CLIAdapter: "CLAUDE_CODE", LLMModel: "claude-sonnet-4-5"}, proxy},
		{"codex openai", openai, agentRunShape{CLIAdapter: "CODEX_CLI", LLMModel: "gpt-5"}, proxy},
		{"gemini google", google, agentRunShape{CLIAdapter: "GEMINI_CLI", LLMModel: "gemini-2.5-pro"}, proxy},
		{"cursor with an anthropic key", anthropic, agentRunShape{CLIAdapter: "CURSOR_CLI"}, proxy},
		{"cursor key", cursor, agentRunShape{CLIAdapter: "CURSOR_CLI"}, env},
		{"factory key", factory, agentRunShape{CLIAdapter: "FACTORY_DROID"}, env},
		{"opencode unrouted anthropic", anthropic, agentRunShape{CLIAdapter: "OPENCODE", LLMModel: "anthropic/claude-sonnet-4-5"}, env},
		{"opencode provider column model", anthropic, agentRunShape{CLIAdapter: "OPENCODE", LLMProvider: "ANTHROPIC", LLMModel: "claude-sonnet-4-5"}, env},
		{"opencode other provider's key", openai, agentRunShape{CLIAdapter: "OPENCODE", LLMModel: "openrouter/anthropic/claude-sonnet-4.5"}, env},
		{"opencode routed openrouter", openrouter, agentRunShape{CLIAdapter: "OPENCODE", LLMModel: "openrouter/anthropic/claude-sonnet-4.5"}, proxy},
		{"no run shape keeps the credential's own answer", anthropic, agentRunShape{}, proxy},
	}
	for _, c := range cases {
		if got := agentRunConsumer(c.d, c.run); got != c.want {
			t.Errorf("%s: consumer = %s, want %s", c.name, got, c.want)
		}
	}
}

func setAgentShape(t *testing.T, h *InternalHandler, agentID, adapter, model string) {
	t.Helper()
	execOrFatal(t, h.db, `UPDATE agents SET cli_adapter = ?, llm_model = ? WHERE id = ?`, adapter, model, agentID)
}

// A SEALED Anthropic key for an OpenCode agent whose model is not routed is
// refused before decryption, flag off: it would land in the agent env.
func TestResolveDeliveryGate_OpenCodeSealedLLMKeyRefused(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	setAgentShape(t, h, agentID, "OPENCODE", "anthropic/claude-sonnet-4-5")
	seedRunCredential(t, h, wsID, agentID, "cr-llm", "anthropic-sealed", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "SEALED", false, "")
	rr := covCfg2Resolve(t, h, agentID)
	assertRunRefused(t, rr.Code, rr.Body.String(), "anthropic-sealed")
	rows := deliveryAuditRows(t, h.db, "cr-llm")
	if len(rows) != 1 || rows[0]["consumer"] != string(creddelivery.ConsumerAgentEnv) || rows[0]["reason"] != creddelivery.ReasonSealedAgent {
		t.Errorf("audit = %v, want one refused agent_env/%s row", rows, creddelivery.ReasonSealedAgent)
	}
}

// A plain key: flag off delivers with a warning naming the agent env; flag on
// refuses; an admin exception is delivered and audited as one.
func TestResolveDeliveryGate_OpenCodePlainLLMKeyNeedsException(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	setAgentShape(t, h, agentID, "OPENCODE", "anthropic/claude-sonnet-4-5")
	seedRunCredential(t, h, wsID, agentID, "cr-llm", "anthropic-plain", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "", false, "")
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("flag off: status = %d; body=%s", rr.Code, rr.Body.String())
	}
	rows := deliveryAuditRows(t, h.db, "cr-llm")
	if len(rows) != 1 || rows[0]["outcome"] != "warned" || rows[0]["consumer"] != string(creddelivery.ConsumerAgentEnv) {
		t.Errorf("flag off audit = %v, want one warned agent_env row", rows)
	}

	h.SetCredentialDeliveryV2(true)
	rr = covCfg2Resolve(t, h, agentID)
	assertRunRefused(t, rr.Code, rr.Body.String(), "anthropic-plain")

	execOrFatal(t, h.db, `UPDATE credentials SET agent_delivery = ? WHERE id = 'cr-llm'`, credAgentDeliveryException)
	rr = covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("exception: status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if v, _ := credValueFor(t, rr.Body.Bytes(), "ANTHROPIC_API_KEY"); v != gateRunPlaintext {
		t.Fatalf("ANTHROPIC_API_KEY = %q, want the exception delivered", v)
	}
}

// The OpenCode key of the provider the run is routed to stays protected.
func TestResolveDeliveryGate_OpenCodeRoutedKeyProtected(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	h.SetCredentialDeliveryV2(true)
	setAgentShape(t, h, agentID, "OPENCODE", "openrouter/anthropic/claude-sonnet-4.5")
	seedRunCredential(t, h, wsID, agentID, "cr-or", "openrouter-sealed", "OPENROUTER_API_KEY", "API_KEY", "OPENROUTER", "SEALED", false, "")
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if rows := deliveryAuditRows(t, h.db, "cr-or"); len(rows) != 0 {
		t.Errorf("audit = %v, want none for a protected delivery", rows)
	}
}

// The mode view says what the run does: PROTECTED for Claude Code, the agent
// env (REFUSED without an exception) for an unrouted OpenCode run.
func TestCredentialDeliveryMode_AdapterAwareLLMKey(t *testing.T) {
	claude := credentialModeRun{EnvVar: "ANTHROPIC_API_KEY", Shape: agentRunShape{CLIAdapter: "CLAUDE_CODE"}}
	opencode := credentialModeRun{EnvVar: "ANTHROPIC_API_KEY", Shape: agentRunShape{CLIAdapter: "OPENCODE", LLMModel: "anthropic/claude-sonnet-4-5"}}
	// delivery_v2 on: run paths; flag off: TestModeViewPeerQueryExposure.
	base := credentialModeFacts{Type: "API_KEY", Provider: "ANTHROPIC", EnvVars: []string{"ANTHROPIC_API_KEY"}, DirectDelivery: true, DeliveryV2: true}
	cases := []struct {
		name     string
		mut      func(*credentialModeFacts)
		mode     creddelivery.Mode
		reason   string
		consumer creddelivery.Consumer
	}{
		{"claude code", func(f *credentialModeFacts) { f.Runs = []credentialModeRun{claude} }, creddelivery.ModeProtected, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"sealed on claude code", func(f *credentialModeFacts) { f.Runs = []credentialModeRun{claude}; f.Sensitivity = "SEALED" }, creddelivery.ModeProtected, creddelivery.ReasonSidecar, creddelivery.ConsumerSidecarProxy},
		{"opencode", func(f *credentialModeFacts) { f.Runs = []credentialModeRun{opencode} }, creddelivery.ModeRefused, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerAgentEnv},
		{"sealed on opencode", func(f *credentialModeFacts) { f.Runs = []credentialModeRun{opencode}; f.Sensitivity = "SEALED" }, creddelivery.ModeRefused, creddelivery.ReasonSealedAgent, creddelivery.ConsumerAgentEnv},
		{"opencode with exception", func(f *credentialModeFacts) { f.Runs = []credentialModeRun{opencode}; f.AgentDelivery = "exception" }, creddelivery.ModeException, creddelivery.ReasonAdminException, creddelivery.ConsumerAgentEnv},
		{"both adapters: the worse one wins", func(f *credentialModeFacts) { f.Runs = []credentialModeRun{claude, opencode} }, creddelivery.ModeRefused, creddelivery.ReasonNoProtectedPath, creddelivery.ConsumerAgentEnv},
	}
	for _, c := range cases {
		f := base
		c.mut(&f)
		m := computeCredentialDeliveryMode(f, false)
		if m.Mode != c.mode || m.Reason != c.reason || m.Consumer != c.consumer {
			t.Errorf("%s: %s/%s via %s, want %s/%s via %s", c.name, m.Mode, m.Reason, m.Consumer, c.mode, c.reason, c.consumer)
		}
	}
}

// End to end through the stored rows: switching the granted agent to an
// unrouted OpenCode model flips the credential and crew views.
func TestCredentialDeliveryMode_OpenCodeAgentFlipsLLMKey(t *testing.T) {
	rig := seedModeRig(t)
	var one credentialResponse
	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/credentials/c-llm", &one); code != 200 || one.DeliveryMode != "PROTECTED" {
		t.Fatalf("claude code agent: %d %s", code, one.DeliveryMode)
	}
	execOrFatal(t, rig.r.db, `UPDATE agents SET cli_adapter = 'OPENCODE', llm_model = 'anthropic/claude-sonnet-4-5' WHERE id = 'mode-agent'`)
	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/credentials/c-llm", &one); code != 200 {
		t.Fatalf("get: %d", code)
	}
	if one.DeliveryMode != "REFUSED" || one.DeliveryReason != creddelivery.ReasonNoProtectedPath ||
		len(one.DeliveryConsumers) != 1 || one.DeliveryConsumers[0] != string(creddelivery.ConsumerAgentEnv) {
		t.Fatalf("opencode agent: %s/%s %v, want REFUSED/no_protected_path via agent_env", one.DeliveryMode, one.DeliveryReason, one.DeliveryConsumers)
	}
	var crew crewCredentialModesResponse
	if code := modeGet(t, rig, rig.ownerTok, "/api/v1/crews/mode-crew/credential-modes", &crew); code != 200 {
		t.Fatalf("crew view: %d", code)
	}
	for _, it := range crew.Credentials {
		if it.CredentialID == "c-llm" && it.DeliveryMode != "REFUSED" {
			t.Fatalf("crew view c-llm = %s, want REFUSED", it.DeliveryMode)
		}
	}
}

// Stream docs8, item 5: one OpenCode agent holds two LLM keys. The key of the
// provider its model is proxy-routed to stays in the sidecar (PROTECTED via the
// LLM proxy, no exception needed); the other provider's key is written into
// the agent env, so the crew view shows it as needing an admin exception
// (REFUSED without one, EXCEPTION with one, via agent_env).
func TestCredentialDeliveryMode_OpenCodeEnvKeyVersusSidecarKey(t *testing.T) {
	rig := seedModeRig(t)
	execOrFatal(t, rig.r.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, sensitivity, handle_only, created_by, created_at, updated_at)
		VALUES ('c-or', ?, 'OPENROUTER_KEY', 'enc', 'API_KEY', 'OPENROUTER', 'WORKSPACE', 'ACTIVE', 'STANDARD', 0,
			(SELECT created_by FROM credentials WHERE id = 'c-llm'), datetime('now'), datetime('now'))`, rig.wsID)
	execOrFatal(t, rig.r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority, created_at)
		VALUES ('ac-or','mode-agent','c-or','OPENROUTER_API_KEY',0,datetime('now'))`)
	execOrFatal(t, rig.r.db, `UPDATE agents SET cli_adapter = 'OPENCODE', llm_model = 'openrouter/anthropic/claude-sonnet-4.5' WHERE id = 'mode-agent'`)

	crewModes := func() map[string]crewCredentialModeItem {
		t.Helper()
		var crew crewCredentialModesResponse
		if code := modeGet(t, rig, rig.ownerTok, "/api/v1/crews/mode-crew/credential-modes", &crew); code != 200 {
			t.Fatalf("crew view: %d", code)
		}
		out := map[string]crewCredentialModeItem{}
		for _, it := range crew.Credentials {
			out[it.CredentialID] = it
		}
		return out
	}
	want := func(items map[string]crewCredentialModeItem, id, mode, reason, consumer string) {
		t.Helper()
		it, ok := items[id]
		if !ok {
			t.Fatalf("%s missing from the crew view", id)
		}
		if it.DeliveryMode != mode || it.DeliveryReason != reason || len(it.DeliveryConsumers) != 1 || it.DeliveryConsumers[0] != consumer {
			t.Fatalf("%s = %s/%s via %v, want %s/%s via %s", id, it.DeliveryMode, it.DeliveryReason, it.DeliveryConsumers, mode, reason, consumer)
		}
	}

	items := crewModes()
	want(items, "c-or", "PROTECTED", creddelivery.ReasonSidecar, string(creddelivery.ConsumerSidecarProxy))
	want(items, "c-llm", "REFUSED", creddelivery.ReasonNoProtectedPath, string(creddelivery.ConsumerAgentEnv))

	execOrFatal(t, rig.r.db, `UPDATE credentials SET agent_delivery='exception', agent_delivery_reason='opencode reads it from env', agent_delivery_at='2026-12-05T10:00:00Z' WHERE id='c-llm'`)
	items = crewModes()
	want(items, "c-llm", "EXCEPTION", creddelivery.ReasonAdminException, string(creddelivery.ConsumerAgentEnv))
	want(items, "c-or", "PROTECTED", creddelivery.ReasonSidecar, string(creddelivery.ConsumerSidecarProxy))
}
