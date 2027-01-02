package orchestrator

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credpolicy"
	"github.com/crewship-ai/crewship/internal/providerlogin"
)

// Security review 3 (credentials v2): every write of credential material to
// the agent side passes the credential write gate. Synthetic values only.

// dryRunOutputs is every agent-side output of a dry run, keyed by the sink
// group a gate event must name for a value found there.
func dryRunOutputs(run credWriteDryRun) map[string]string {
	out := map[string]string{"env": strings.Join(run.env, "\n")}
	for sink, bodies := range run.files {
		out[string(sink)] = strings.Join(bodies, "\n")
	}
	return out
}

// sinkGroup is the output a sink writes to.
func sinkGroup(s credWriteSink) string {
	switch s {
	case sinkAgentEnv, sinkMCPEnvReference, sinkOpenCodeConfig:
		return "env"
	}
	return string(s)
}

// written reports whether the dry run's gate let cred's value into output.
func gateWrote(run credWriteDryRun, credID, output string) bool {
	for _, e := range run.events {
		if e.CredentialID == credID && e.written() && sinkGroup(e.Sink) == output {
			return true
		}
	}
	return false
}

// --- Finding 1: Codex / Gemini logins never land in an OpenCode env --------

func TestWriteGate_LoginNeverInOpenCodeEnv(t *testing.T) {
	cases := []Credential{
		{ID: "legacy", EnvVarName: "OPENAI_API_KEY", PlainValue: `{"OPENAI_API_KEY":null,"tokens":{"id_token":"x","access_token":"AT-LEGACY","refresh_token":"REALREFRESH","account_id":"a"}}`, Type: "AI_CLI_TOKEN", Provider: "OPENAI", Sensitivity: creddelivery.SensitivitySealed},
		{ID: "plogin", EnvVarName: "OPENAI_API_KEY", PlainValue: "ACCESSTOKENSEALED", Type: "PROVIDER_LOGIN", Provider: "OPENAI", Sensitivity: creddelivery.SensitivitySealed, Fields: []CredentialField{{Key: "mode", Value: "subscription"}}},
		{ID: "gem", EnvVarName: "GEMINI_API_KEY", PlainValue: `{"access_token":"AT-GEM","refresh_token":"GEMREFRESH","expiry_date":1}`, Type: "AI_CLI_TOKEN", Provider: "GOOGLE", Sensitivity: creddelivery.SensitivitySealed},
		{ID: "gem-plain", EnvVarName: "GOOGLE_API_KEY", PlainValue: `{"access_token":"AT-GEM2","refresh_token":"GEMREFRESH2","expiry_date":1}`, Type: "AI_CLI_TOKEN", Provider: "GOOGLE"},
	}
	for _, c := range cases {
		for _, v2 := range []bool{false, true} {
			for _, via := range []bool{true, false} {
				req := AgentRunRequest{CLIAdapter: "OPENCODE", AgentSlug: "a", RunID: "r", LLMProvider: "ANTHROPIC", LLMModel: "anthropic/claude-sonnet-4", Credentials: []Credential{c},
					CrewMCPConfigJSON: `{"mcpServers":{"x":{"type":"stdio","command":"x","env":{"K":"${` + c.EnvVarName + `}"}}}}`}
				req.credDeliveryV2 = v2
				run := dryRunCredentialWrites(req, via, false, &req.Credentials[0])
				for name, body := range dryRunOutputs(run) {
					for _, needle := range []string{"REFRESH", "SEALED", "AT-LEGACY", "AT-GEM", c.PlainValue} {
						if strings.Contains(body, needle) {
							t.Errorf("%s v2=%v via=%v: login material %q in %s", c.ID, v2, via, needle, name)
						}
					}
				}
			}
		}
	}
	// The gate itself refuses a file login anywhere but the login file, always.
	d := decideCredentialWrite(cases[0], creddelivery.ConsumerAgentEnv, sinkAgentEnv)
	if d.Allow || d.Reason != creddelivery.ReasonLoginFileOnly || !d.Enforced(false) {
		t.Fatalf("legacy Codex login to agent env: %+v, want an always-enforced %s", d, creddelivery.ReasonLoginFileOnly)
	}
	if d := decideCredentialWrite(cases[0], creddelivery.ConsumerAgentFile, sinkLoginFile); !d.Allow {
		t.Fatalf("SEALED Codex login to its login file refused: %+v", d)
	}
}

// --- Finding 2: an API_KEY holding a Claude setup-token ----------------------

const setupTokenValue = "sk-ant-oat01-SYNTHETIC-SETUPTOKEN"

func TestWriteGate_APIKeyShapedSetupToken(t *testing.T) {
	for _, adapter := range []string{"CLAUDE_CODE", "OPENCODE", "CODEX_CLI", "GEMINI_CLI"} {
		for _, via := range []bool{true, false} {
			base := Credential{ID: "c1", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: setupTokenValue, Type: "API_KEY", Provider: "ANTHROPIC"}
			mk := func(sens string, exception, v2 bool) AgentRunRequest {
				c := base
				c.Sensitivity, c.AgentDeliveryException = sens, exception
				req := AgentRunRequest{CLIAdapter: adapter, AgentSlug: "a", RunID: "r", LLMProvider: "ANTHROPIC", LLMModel: "claude-sonnet-4", Credentials: []Credential{c}}
				req.credDeliveryV2 = v2
				return req
			}
			label := fmt.Sprintf("%s via=%v", adapter, via)

			// SEALED: never, with the flag on or off, and the run fails naming it.
			for _, v2 := range []bool{false, true} {
				req := mk(creddelivery.SensitivitySealed, true, v2)
				run := dryRunCredentialWrites(req, via, false, &req.Credentials[0])
				if envHas(run.env, setupTokenValue) {
					t.Errorf("%s v2=%v: SEALED setup-token stored as API_KEY in the agent env", label, v2)
				}
				err := credentialWriteRefusedError(credentialWriteRefusals(req, via, false, &req.Credentials[0]), false)
				if err == nil || !strings.Contains(err.Error(), "c1") || !strings.Contains(err.Error(), creddelivery.ReasonSealedLongLivedToken) {
					t.Errorf("%s v2=%v: run error = %v, want %s naming c1", label, v2, err, creddelivery.ReasonSealedLongLivedToken)
				}
			}
			// Not SEALED, no exception: warned with the flag off, refused on.
			off := mk("", false, false)
			if r := credentialWriteRefusals(off, via, false, &off.Credentials[0]); len(r) == 0 || r[0].Enforced || r[0].Decision.Reason != creddelivery.ReasonLongLivedTokenNoException {
				t.Errorf("%s flag off: refusals = %+v, want a %s warning", label, r, creddelivery.ReasonLongLivedTokenNoException)
			}
			on := mk("", false, true)
			if envHas(BuildEnvVarsSidecar(on, false), setupTokenValue) || envHas(BuildEnvVars(on, nil, false), setupTokenValue) {
				t.Errorf("%s flag on: setup-token without an exception in the agent env", label)
			}
			// An admin exception delivers it.
			ex := mk("", true, true)
			if r := credentialWriteRefusals(ex, via, false, &ex.Credentials[0]); len(r) != 0 {
				t.Errorf("%s exception: refusals = %+v, want none", label, r)
			}
		}
	}
}

// --- Finding 3: the gate decides on the metadata the loaders now carry ------

func TestWriteGate_PeerQuerySealedKeyWithheld(t *testing.T) {
	for _, v2 := range []bool{false, true} {
		req := AgentRunRequest{CLIAdapter: "CLAUDE_CODE", AgentSlug: "a", RunID: "r", SkipSidecar: true, LLMProvider: "ANTHROPIC", LLMModel: "claude-sonnet-4",
			Credentials: []Credential{{ID: "k", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: "sk-ant-api03-PEERSECRET", Type: "API_KEY", Provider: "ANTHROPIC", Sensitivity: creddelivery.SensitivitySealed}}}
		req.credDeliveryV2 = v2
		if envHas(BuildEnvVars(req, nil, true), "PEERSECRET") {
			t.Errorf("v2=%v: SEALED key in the queried agent's env", v2)
		}
		err := credentialWriteRefusedError(credentialWriteRefusals(req, false, true, nil), true)
		if err == nil || !strings.Contains(err.Error(), "k (ANTHROPIC_API_KEY)") || !strings.Contains(err.Error(), peerQueryProtectedKeyText) {
			t.Errorf("v2=%v: peer query error = %v, want a refusal naming k", v2, err)
		}
	}
}

// --- Finding 4: OpenCode auth.json ------------------------------------------

func TestWriteGate_OpenCodeAuthFileDecided(t *testing.T) {
	z := Credential{ID: "z", EnvVarName: "ZAI_CODING_PLAN_API_KEY", PlainValue: "ZAISEALED", Type: "API_KEY", Provider: "ZAI_CODING_PLAN", Sensitivity: creddelivery.SensitivitySealed}
	o := Credential{ID: "o", EnvVarName: "OPENAI_API_KEY", PlainValue: "OAISEALED", Type: "API_KEY", Provider: "OPENAI", Sensitivity: creddelivery.SensitivitySealed}
	ex := Credential{ID: "a", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: "ANT-EXCEPTED", Type: "API_KEY", Provider: "ANTHROPIC", AgentDeliveryException: true}
	for _, c := range []Credential{z, o} {
		for _, v2 := range []bool{false, true} {
			req := AgentRunRequest{CLIAdapter: "OPENCODE", AgentSlug: "a", LLMProvider: "ANTHROPIC", LLMModel: "anthropic/claude-sonnet-4", Credentials: []Credential{c, ex}}
			req.credDeliveryV2 = v2
			req.sidecarActive = true
			body, err := renderOpenCodeAuth(req)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), c.PlainValue) {
				t.Errorf("%s v2=%v: SEALED key in auth.json: %s", c.ID, v2, body)
			}
			if !strings.Contains(string(body), "ANT-EXCEPTED") {
				t.Errorf("%s v2=%v: excepted key missing from auth.json: %s", c.ID, v2, body)
			}
			err = credentialWriteRefusedError(credentialWriteRefusals(req, true, false, nil), false)
			if err == nil || !strings.Contains(err.Error(), c.ID+" ("+c.EnvVarName+")") {
				t.Errorf("%s v2=%v: run error = %v, want one naming %s", c.ID, v2, err, c.ID)
			}
		}
	}
	// The API tier classifies from the same table: a key OpenCode gets in
	// auth.json is the agent's.
	if !LLMKeyInAgentEnv("OPENCODE", "ANTHROPIC", "anthropic/claude-sonnet-4", Credential{ID: "z", Type: "API_KEY", Provider: "ZAI_CODING_PLAN", EnvVarName: "ZAI_CODING_PLAN_API_KEY"}) {
		t.Error("LLMKeyInAgentEnv misses the auth.json-only ZAI_CODING_PLAN_API_KEY slot")
	}
	if _, inEnv := apiKeyEnvVarsForAdapter("OPENCODE")["ZAI_CODING_PLAN_API_KEY"]; inEnv {
		t.Error("ZAI_CODING_PLAN_API_KEY joined OpenCode's env allowlist; OpenCode reads it only from auth.json")
	}
}

// --- Finding 6: the local-model key inlined into OPENCODE_CONFIG_CONTENT ----

func TestWriteGate_LocalModelKeyDecided(t *testing.T) {
	mk := func(meta *Credential, v2 bool) AgentRunRequest {
		req := AgentRunRequest{CLIAdapter: "OPENCODE", AgentSlug: "a", LLMModel: "ollama/llama3", LocalModelBaseURL: "http://10.0.0.5:11434/v1",
			LocalModelAPIKey: "LOCALKEY-SYNTH", LocalModelHeaders: map[string]string{"X-Auth": "LOCALHDR-SYNTH"}, LocalModelCredential: meta}
		req.credDeliveryV2 = v2
		return req
	}
	sealed := &Credential{ID: "ep", Type: "ENDPOINT_URL", Sensitivity: creddelivery.SensitivitySealed}
	for _, v2 := range []bool{false, true} {
		req := mk(sealed, v2)
		env := BuildEnvVars(req, nil, false)
		if envHas(env, "LOCALKEY-SYNTH") || envHas(env, "LOCALHDR-SYNTH") {
			t.Errorf("v2=%v: SEALED endpoint auth inlined into OPENCODE_CONFIG_CONTENT", v2)
		}
		if !envHas(env, "10.0.0.5") {
			t.Errorf("v2=%v: endpoint URL dropped with its auth", v2)
		}
		err := credentialWriteRefusedError(credentialWriteRefusals(req, false, false, nil), false)
		if err == nil || !strings.Contains(err.Error(), "ep (OPENCODE_CONFIG_CONTENT)") {
			t.Errorf("v2=%v: run error = %v, want one naming ep", v2, err)
		}
	}
	excepted := &Credential{ID: "ep", Type: "ENDPOINT_URL", AgentDeliveryException: true}
	if env := BuildEnvVars(mk(excepted, true), nil, false); !envHas(env, "LOCALKEY-SYNTH") {
		t.Error("excepted endpoint key withheld")
	}
	if env := BuildEnvVars(mk(nil, false), nil, false); !envHas(env, "LOCALKEY-SYNTH") {
		t.Error("legacy request without metadata, flag off: key withheld (want a warning)")
	}
	if env := BuildEnvVars(mk(nil, true), nil, false); envHas(env, "LOCALKEY-SYNTH") {
		t.Error("legacy request without metadata, flag on: key delivered without an exception")
	}
}

// --- Every value read is a gated write or listed ----------------------------

// TestEveryCredentialValueReadIsGatedOrListed enumerates every function of
// this package that reads credential material (Credential.PlainValue,
// MCPCredential.PlainValue, the local-model key and headers, a grace token)
// and requires it either to pass the write gate itself ("gated:") or to say
// why its reads never become an agent-side write ("exempt:"). A new writer
// that skips the gate fails here until it is gated or justified.
func TestEveryCredentialValueReadIsGatedOrListed(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for _, d := range af.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			reads, gated := false, false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if credentialMaterialFields[x.Sel.Name] {
						reads = true
					}
					if writeGateCalls[x.Sel.Name] {
						gated = true
					}
				case *ast.Ident:
					if writeGateCalls[x.Name] {
						gated = true
					}
				}
				return true
			})
			if reads {
				found[f+"#"+fn.Name.Name] = gated
			}
		}
	}
	var problems []string
	for key, gated := range found {
		note, ok := credentialValueReaders[key]
		switch {
		case !ok:
			problems = append(problems, "unlisted reader of credential material "+key+": pass the value through allowCredentialWrite before writing it to the agent side, then list it here")
		case strings.HasPrefix(note, "gated:") && !gated:
			problems = append(problems, key+" is listed as gated but no longer calls the write gate")
		case !strings.HasPrefix(note, "gated:") && !strings.HasPrefix(note, "exempt:"):
			problems = append(problems, key+": note must start with gated: or exempt:")
		}
	}
	for key := range credentialValueReaders {
		if _, ok := found[key]; !ok {
			problems = append(problems, "stale entry "+key)
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}

var credentialMaterialFields = map[string]bool{"PlainValue": true, "LocalModelAPIKey": true, "LocalModelHeaders": true, "GraceToken": true, "brokeredValue": true}

var writeGateCalls = map[string]bool{
	"allowCredentialWrite": true, "gateCredentialWrite": true, "mcpEnvRefRefusal": true,
	"localModelAuthAllowed": true, "gatedSecretFileCredentials": true, "gatedMCPServers": true, "gatedMCPOAuthTokenCredentials": true,
}

var credentialValueReaders = map[string]string{
	"github_broker.go#brokersGitHub":                                  "exempt: only asks whether there is a value",
	"github_broker.go#brokerGitHubTokens":                             "exempt: replaces the value with a placeholder before any writer sees it",
	"github_broker.go#brokersAnyGitHub":                               "exempt: only asks whether there is a value",
	"github_broker.go#githubBrokerEnv":                                "exempt: only asks whether there is a value; writes addresses of the broker",
	"github_broker.go#crewGitHubCredentials":                          "exempt: collects credentials for the sidecar's boot payload",
	"mcp_codex_env.go#mcpEnvRefDelivered":                             "exempt: only asks whether the value is empty, for a warning",
	"mcp_launch_diagnostics.go#undeliveredMCPBindings":                "exempt: only asks whether the value is empty, for a warning",
	"auth_delivery.go#loginCredentialFor":                             "exempt: selects the run's login; renderRunLoginFile gates it before rendering",
	"auth_delivery.go#loginPlanLabel":                                 "exempt: reads the plan claim for billing labels, never written",
	"auth_delivery.go#renderRunLoginFile":                             "gated: the CLI login file (login_file)",
	"codex_auth_file.go#codexFileFor":                                 "exempt: parses a login renderRunLoginFile already gated",
	"credential_delivery_audit.go#recordNativeCredentialDeliveries":   "exempt: audit of native deliveries; records ids, never values",
	"credential_native_oauth.go#oauthSnapshotMaterialInEnv":           "exempt: checks the finished env for a lapsed OAuth token",
	"credential_native_oauth.go#primaryOAuthMaterial":                 "exempt: presence check; BuildEnvVarsSidecar gates the write",
	"credential_native_oauth.go#validateNativeOAuthSlots":             "exempt: validates the finished env",
	"credential_write_gate.go#decideCredentialWrite":                  "exempt: the gate's decision (value shape only)",
	"credential_write_gate.go#dryRunCredentialWrites":                 "exempt: dry run of the gated writers; nothing is written",
	"credential_write_gate.go#gatedMCPOAuthTokenCredentials":          "gated: MCP OAuth tokens.json (mcp_oauth_tokens)",
	"credential_write_gate.go#gatedMCPServers":                        "gated: MCP config / stdio server env (mcp_config)",
	"credential_write_gate.go#gatedSecretFileCredentials":             "gated: /secrets files (secrets_file)",
	"credential_write_gate.go#localModelAuthAllowed":                  "gated: local-model auth in OPENCODE_CONFIG_CONTENT (opencode_config_content)",
	"exec_env.go#AgentEnvCredentialExposures":                         "exempt: posture report of names, never values",
	"exec_env.go#BuildEnvVars":                                        "gated: agent env, no-sidecar path (agent_env)",
	"exec_env.go#BuildEnvVarsSidecar":                                 "gated: agent env, sidecar path (agent_env)",
	"exec_env.go#appendCredentialFileEnv":                             "exempt: path aliases of the gated /secrets list",
	"exec_env.go#credentialOAuthKind":                                 "exempt: classifies by value shape",
	"exec_env.go#credentialRoutesTo":                                  "exempt: routing decision, no write",
	"exec_env.go#injectMCPCredentialEnvVars":                          "gated: MCP ${VAR} references in the agent env (mcp_env_reference, via mcpEnvRefRefusal)",
	"exec_env.go#localModelConfigEnv":                                 "gated: OPENCODE_CONFIG_CONTENT (opencode_config_content)",
	"exec_env.go#resolveRoutedProvider":                               "exempt: routing decision, no write",
	"exec_mcp.go#injectMCPOAuthTokens":                                "exempt: writes only the list gatedMCPOAuthTokenCredentials returns (injectMCPOAuthTokensForRun)",
	"exec_mcp_build.go#buildMCPConfig":                                "exempt: renders servers already gated by gatedMCPServers (ensureSidecar)",
	"exec_sidecar.go#buildCredFilePlan":                               "exempt: plans the files of the list gatedSecretFileCredentials returns (preparePreflightDirs)",
	"exec_sidecar.go#buildSidecarCreds":                               "exempt: sidecar CredStore boot payload (SIDECAR_PROXY, UID 1002), not the agent side",
	"exec_sidecar.go#sidecarConfigFingerprint":                        "exempt: hashes the sidecar credential set",
	"exec_sidecar.go#startSidecarWithOptions":                         "exempt: sidecar boot (SIDECAR_PROXY), not the agent side",
	"llm_key_agent_env.go#LLMKeyInAgentEnv":                           "exempt: value-less classification for the API tier",
	"llm_key_agent_env.go#adapterEnvKeyCandidate":                     "exempt: selector; BuildEnvVarsSidecar gates the write",
	"mcp_gateway_v1.go#classifyStdioMCPCredentials":                   "exempt: stdio MCP decision (Decide), no write",
	"model_credential_readiness.go#ModelCredentialReadiness":          "exempt: readiness verdict, no write",
	"model_credential_readiness.go#validateManagedOpenCodeCredential": "exempt: readiness verdict, no write",
	"opencode_auth_file.go#renderOpenCodeAuth":                        "gated: OpenCode auth.json (opencode_auth_json)",
	"orchestrator_run.go#collectSecretValues":                         "exempt: scrubber input, removes values from output",
	"orchestrator_run.go#ensureSidecar":                               "gated: runs the dry run and fails the run on an enforced refusal",
	"secrets_cleanup.go#hasFileMountedCreds":                          "exempt: presence check for cleanup",
}

// --- The matrix: type × provider × login mode × sensitivity × adapter -------

type matrixCred struct {
	cred    Credential
	needles []string // values that may reach the agent only through the gate
	refresh []string // refresh material: never on the agent side
}

func writeGateMatrixCreds(t *testing.T) []matrixCred {
	t.Helper()
	var out []matrixCred
	n := 0
	add := func(c Credential, needles, refresh []string) {
		n++
		c.ID = fmt.Sprintf("m%03d", n)
		out = append(out, matrixCred{cred: c, needles: needles, refresh: refresh})
	}
	envNames := []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "ZAI_CODING_PLAN_API_KEY", "CURSOR_API_KEY", "MY_TOOL_TOKEN"}
	for _, env := range envNames {
		for _, prov := range []string{"ANTHROPIC", "OPENAI", "GOOGLE", "ZAI_CODING_PLAN", "CURSOR", ""} {
			v := fmt.Sprintf("KEY-%s-%s-SYNTH", env, prov)
			add(Credential{Type: "API_KEY", Provider: prov, EnvVarName: env, PlainValue: v}, []string{v}, nil)
		}
		st := "sk-ant-oat01-SHAPED-" + env
		add(Credential{Type: "API_KEY", Provider: "ANTHROPIC", EnvVarName: env, PlainValue: st}, []string{st}, nil)
		for _, typ := range []string{"SECRET", "CLI_TOKEN", "GENERIC_SECRET"} {
			v := "VAL-" + typ + "-" + env
			add(Credential{Type: typ, Provider: "OPENAI", EnvVarName: env, PlainValue: v}, []string{v}, nil)
		}
		at := "sk-ant-oat01-LOGIN-" + env
		add(Credential{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", EnvVarName: env, PlainValue: at}, []string{at}, nil)
		add(Credential{Type: "AI_CLI_TOKEN", Provider: "OPENAI", EnvVarName: env, PlainValue: codexLoginJSON(t, "plus")},
			[]string{codexAccessFromJSON(t)}, []string{"rt.REAL-SECRET"})
		add(Credential{Type: "AI_CLI_TOKEN", Provider: "GOOGLE", EnvVarName: env, PlainValue: geminiLoginJSON(t, "")},
			[]string{"ya29.a0fake-access"}, []string{"1//0gREAL-SECRET"})
		for _, mode := range []string{providerlogin.ModeSubscription, providerlogin.ModeAPIKey} {
			v := "PLOGIN-ANT-" + mode + "-" + env
			if mode == providerlogin.ModeSubscription {
				v = "sk-ant-oat01-PLOGIN-" + env
			}
			add(Credential{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", EnvVarName: env, PlainValue: v,
				Fields: []CredentialField{{Key: "mode", Value: mode}}}, []string{v}, nil)
			ov := "PLOGIN-OAI-" + mode + "-" + env
			add(Credential{Type: "PROVIDER_LOGIN", Provider: "OPENAI", EnvVarName: env, PlainValue: ov,
				Fields: []CredentialField{{Key: "mode", Value: mode}, {Key: "id_token", Value: "id.tok.en", IsSecret: true}, {Key: "account_id", Value: "acct-1"},
					{Key: "refresh_token", EnvVar: env + "_REFRESH_TOKEN", Value: "PLOGIN-REFRESH-" + env, IsSecret: true}}},
				[]string{ov}, []string{"PLOGIN-REFRESH-" + env})
		}
	}
	oa := "OAUTH-ACCESS-SYNTH"
	add(Credential{Type: "OAUTH2", Provider: "GITHUB", EnvVarName: "GH_TOKEN", PlainValue: oa, OAuthPrimary: true}, []string{oa}, nil)
	return out
}

// codexAccessFromJSON is the access token codexLoginJSON embeds.
func codexAccessFromJSON(t *testing.T) string {
	t.Helper()
	s := codexLoginJSON(t, "plus")
	i := strings.Index(s, `"access_token":"`) + len(`"access_token":"`)
	return s[i : i+strings.Index(s[i:], `"`)]
}

var writeGateMatrixAdapters = []struct{ adapter, provider, model string }{
	{"CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-4-5"},
	{"CODEX_CLI", "OPENAI", "gpt-5"},
	{"GEMINI_CLI", "GOOGLE", "gemini-2.5-pro"},
	{"OPENCODE", "ANTHROPIC", "anthropic/claude-sonnet-4-5"},
	{"OPENCODE", "ZAI_CODING_PLAN", "zai-coding-plan/glm-4.6"},
	{"CURSOR_CLI", "", "auto"},
	{"FACTORY_DROID", "", "claude-sonnet-4-5"},
}

// TestCredentialWriteGate_Matrix runs every writer over the matrix and checks,
// for each credential:
//   - seam: a value found in any agent-side output got there through a gate
//     decision that let it into exactly that output;
//   - SEALED: the value reaches nothing on the agent side but a Codex/Gemini
//     CLI login file;
//   - refresh material reaches nothing on the agent side;
//   - delivery_v2 on, no admin exception: the value reaches nothing on the
//     agent side but a Codex/Gemini login file (no protected path, no
//     exception means refused for every agent-side consumer).
func TestCredentialWriteGate_Matrix(t *testing.T) {
	creds := writeGateMatrixCreds(t)
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	runs := 0
	hits := map[string]int{}
	for _, mc := range creds {
		for _, sens := range []string{"", creddelivery.SensitivitySealed} {
			for _, exception := range []bool{false, true} {
				for _, a := range writeGateMatrixAdapters {
					for _, via := range []bool{true, false} {
						for _, v2 := range []bool{false, true} {
							for _, keeper := range []bool{false, true} {
								if keeper && !credpolicy.IsKeeperGated(mc.cred.Type) {
									continue
								}
								c := mc.cred
								c.Sensitivity, c.AgentDeliveryException = sens, exception
								req := AgentRunRequest{AgentSlug: "agent", RunID: "run", CLIAdapter: a.adapter, LLMProvider: a.provider, LLMModel: a.model,
									Credentials: []Credential{c}, SkipSidecar: !via,
									CrewMCPConfigJSON: `{"mcpServers":{"tool":{"type":"stdio","command":"tool","env":{"T":"${` + c.EnvVarName + `}"}}}}`}
								req.credDeliveryV2 = v2
								run := dryRunCredentialWrites(req, via, keeper, &req.Credentials[0])
								runs++
								label := fmt.Sprintf("%s %s/%s/%s sens=%q exc=%v %s/%s via=%v v2=%v keeper=%v",
									c.ID, c.Type, c.Provider, c.EnvVarName, sens, exception, a.adapter, a.model, via, v2, keeper)
								loginFile := credentialOAuthKind(c).fileDelivered()
								for output, body := range dryRunOutputs(run) {
									for _, r := range mc.refresh {
										if strings.Contains(body, r) {
											t.Errorf("%s: refresh material in %s", label, output)
										}
									}
									for _, needle := range mc.needles {
										if !strings.Contains(body, needle) {
											continue
										}
										hits[output]++
										if !gateWrote(run, c.ID, output) {
											t.Errorf("%s: value in %s without a gate decision allowing it there", label, output)
										}
										if output == string(sinkLoginFile) && loginFile {
											continue
										}
										if sens == creddelivery.SensitivitySealed {
											t.Errorf("%s: SEALED value in %s", label, output)
										}
										if v2 && !exception {
											t.Errorf("%s: value without an exception in %s with delivery_v2 on", label, output)
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("%d credentials, %d dry runs, values found per output: %v", len(creds), runs, hits)
	// The matrix must exercise every agent-side output, or the seam proves
	// nothing about it.
	for _, output := range []string{"env", string(sinkSecretsFile), string(sinkLoginFile), string(sinkOpenCodeAuth)} {
		if hits[output] == 0 {
			t.Errorf("matrix never wrote a value to %s", output)
		}
	}
}
