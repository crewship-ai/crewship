package api

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// Security review 3 (credentials v2). Synthetic values only.

const shapedSetupToken = "sk-ant-oat01-SYNTHETIC-API-KEY-ROW"

func valueShapeOf(t *testing.T, db *sql.DB, id string) sql.NullString {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow(`SELECT value_shape FROM credentials WHERE id = ?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// Finding 2: the marker is classified lazily from the value and reset by the
// database when the value changes, for every type (security review 4,
// finding 5: a GENERIC_SECRET holding a setup-token is one too).
func TestCredentialValueShape_ClassifiedAndReset(t *testing.T) {
	db := setupTestDB(t)
	ensureEncryptionKey(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	seedGateCredential(t, db, wsID, userID, "vs-key", "vs-key", "API_KEY", "", false, "", shapedSetupToken)
	seedGateCredential(t, db, wsID, userID, "vs-plain", "vs-plain", "API_KEY", "", false, "", "sk-ant-api03-SYNTH")
	seedGateCredential(t, db, wsID, userID, "vs-secret", "vs-secret", "GENERIC_SECRET", "", false, "", shapedSetupToken)

	if s := valueShapeOf(t, db, "vs-key"); s.Valid {
		t.Fatalf("new row classified before ensure: %v", s)
	}
	if err := ensureCredentialValueShapes(context.Background(), db, nil); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"vs-key": creddelivery.ValueShapeClaudeSetupToken, "vs-plain": "", "vs-secret": creddelivery.ValueShapeClaudeSetupToken} {
		if s := valueShapeOf(t, db, id); !s.Valid || s.String != want {
			t.Errorf("%s value_shape = %v, want %q", id, s, want)
		}
	}
	// Rotating the value resets the marker (trigger), and the next pass
	// classifies the new value.
	enc, err := encryption.Encrypt("sk-ant-api03-ROTATED")
	if err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, db, `UPDATE credentials SET encrypted_value = ? WHERE id = 'vs-key'`, enc)
	if s := valueShapeOf(t, db, "vs-key"); s.Valid {
		t.Fatalf("value_shape survived a value change: %v", s)
	}
	if err := ensureCredentialValueShapes(context.Background(), db, []string{"vs-key"}); err != nil {
		t.Fatal(err)
	}
	if s := valueShapeOf(t, db, "vs-key"); !s.Valid || s.String != "" {
		t.Errorf("rotated value_shape = %v, want ''", s)
	}
	// A type change resets it too.
	execOrFatal(t, db, `UPDATE credentials SET type = 'SECRET' WHERE id = 'vs-plain'`)
	if s := valueShapeOf(t, db, "vs-plain"); s.Valid {
		t.Errorf("value_shape survived a type change: %v", s)
	}
}

// Finding 2: an API_KEY row holding a setup-token is decided by D6 on both
// sides of the API: the delivery gate and the mode view.
func TestCredentialValueShape_APIKeySetupTokenIsD6(t *testing.T) {
	db := setupTestDB(t)
	ensureEncryptionKey(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	seedGateCredential(t, db, wsID, userID, "d6-key", "d6-key", "API_KEY", "", false, "", shapedSetupToken)
	execOrFatal(t, db, `UPDATE credentials SET provider = 'ANTHROPIC' WHERE id = 'd6-key'`)

	if err := ensureCredentialValueShapes(context.Background(), db, nil); err != nil {
		t.Fatal(err)
	}
	metas, err := loadCredDeliveryMetaMany(context.Background(), db, []string{"d6-key"})
	if err != nil {
		t.Fatal(err)
	}
	meta := metas["d6-key"]
	if meta.ValueShape != creddelivery.ValueShapeClaudeSetupToken {
		t.Fatalf("gate metadata value shape = %q", meta.ValueShape)
	}
	d := deliveredCredential{ID: "d6-key", Type: "API_KEY", Provider: "ANTHROPIC", EnvVar: "ANTHROPIC_API_KEY", ValueShape: meta.ValueShape}
	if c := agentRunConsumerByCredential(d); c != creddelivery.ConsumerAgentEnv {
		t.Fatalf("consumer = %s, want agent_env", c)
	}
	g := newCredDeliveryGate(db, newTestLogger(), true, "", "agent_run")
	if g.allowDelivery(context.Background(), meta, creddelivery.PartValue, creddelivery.ConsumerAgentEnv) {
		t.Error("gate delivered a setup-token stored as API_KEY without an exception, flag on")
	}

	rows, err := loadCredentialModeRows(context.Background(), db, []string{"d6-key"}, "")
	if err != nil {
		t.Fatal(err)
	}
	m := computeCredentialDeliveryMode(rows["d6-key"].facts, false)
	if m.Mode == creddelivery.ModeProtected || m.Reason != creddelivery.ReasonLongLivedTokenNoException {
		t.Errorf("mode view = %+v, want %s (not PROTECTED)", m, creddelivery.ReasonLongLivedTokenNoException)
	}
}

// Finding 3: every loader hands the orchestrator the full delivery metadata.
func TestDeliveredCredential_OrchestratorCredentialCarriesMetadata(t *testing.T) {
	d := deliveredCredential{ID: "k", EnvVar: "ANTHROPIC_API_KEY", Type: "API_KEY", Provider: "ANTHROPIC",
		Sensitivity: creddelivery.SensitivitySealed, HandleOnly: true, AgentDelivery: credAgentDeliveryException}
	c := d.orchestratorCredential()
	if c.Sensitivity != creddelivery.SensitivitySealed || !c.HandleOnly || !c.AgentDeliveryException {
		t.Fatalf("orchestratorCredential dropped metadata: %+v", c)
	}
	pl := deliveredCredential{ID: "p", Type: "PROVIDER_LOGIN", Provider: "OPENAI", LoginMode: "api_key"}.orchestratorCredential()
	if len(pl.Fields) != 1 || pl.Fields[0].Value != "api_key" {
		t.Fatalf("provider login mode part missing: %+v", pl.Fields)
	}
}

// Finding 6: the workspace-default endpoint is decided before it is opened,
// and its delivery metadata travels with the key.
func TestResolveLocalModelEndpoint_WorkspaceDefaultDecidedBeforeDecrypt(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	mustExec(t, db, `INSERT INTO users (id, email) VALUES ('u1', 'u1@ex.com')`)
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-g', 'G', 'g')`)
	enc, err := encryption.Encrypt(`{"baseURL":"http://10.0.0.5:11434/v1","apiKey":"LOCALKEY-SYNTH"}`)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity)
		VALUES ('ep', 'ws-g', 'ep', ?, 'ENDPOINT_URL', 'OLLAMA', 'ACTIVE', 'u1', 'SEALED')`, enc)

	gate := newCredDeliveryGate(db, newTestLogger(), false, "", "agent_run")
	got := resolveLocalModelEndpoint(context.Background(), db, discardLogger(), "", "ws-g", nil, gate, creddelivery.ConsumerAgentEnv)
	if got.BaseURL != "" || got.APIKey != "" {
		t.Fatalf("SEALED endpoint delivered to agent_env: %+v", got)
	}
	if gate.err() == nil {
		t.Error("refusal not surfaced by the gate")
	}

	mustExec(t, db, `UPDATE credentials SET sensitivity = 'STANDARD' WHERE id = 'ep'`)
	got = resolveLocalModelEndpoint(context.Background(), db, discardLogger(), "", "ws-g", nil,
		newCredDeliveryGate(db, newTestLogger(), true, "", "agent_run"), creddelivery.ConsumerSidecarProxy)
	if got.BaseURL == "" || got.CredentialID != "ep" || got.Type != CredTypeEndpointURL {
		t.Fatalf("endpoint metadata not carried: %+v", got)
	}
}

// The orchestrator side agrees with the API mode view, line by line. Whatever
// the view calls PROTECTED, the orchestrator's writers never put on the agent
// side of the crew's own runs (via the sidecar). A peer query (no sidecar,
// via=false) is shown on its own line (security review 4, finding 2): when it
// writes the value into the queried agent's env, that line says so (an
// exception, or delivered with a warning with delivery_v2 off) and is not
// PROTECTED; with delivery_v2 on a PROTECTED credential reaches no agent at
// all, the peer query included.
func TestModeViewProtectedNeverReachesAgent(t *testing.T) {
	for _, v2 := range []bool{true, false} {
		t.Run(fmt.Sprintf("delivery_v2=%v", v2), func(t *testing.T) { modeViewProtectedNeverReachesAgent(t, v2) })
	}
}

func modeViewProtectedNeverReachesAgent(t *testing.T, v2 bool) {
	cases := []credentialModeFacts{
		{Type: "API_KEY", Provider: "ANTHROPIC"},
		{Type: "API_KEY", Provider: "OPENAI"},
		{Type: "API_KEY", Provider: "GOOGLE"},
		{Type: "API_KEY", Provider: "ZAI_CODING_PLAN"},
		{Type: "API_KEY", Provider: "ANTHROPIC", ValueShape: creddelivery.ValueShapeClaudeSetupToken},
		{Type: "API_KEY", Provider: "ANTHROPIC", Sensitivity: creddelivery.SensitivitySealed},
		{Type: "PROVIDER_LOGIN", Provider: "ANTHROPIC", LoginMode: "api_key"},
		{Type: "SECRET", Provider: ""},
		{Type: "CLI_TOKEN", Provider: "OPENAI"},
	}
	envFor := map[string]string{"ANTHROPIC": "ANTHROPIC_API_KEY", "OPENAI": "OPENAI_API_KEY", "GOOGLE": "GEMINI_API_KEY", "ZAI_CODING_PLAN": "ZAI_CODING_PLAN_API_KEY", "": "OPENAI_API_KEY"}
	adapters := [][3]string{{"CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-4-5"}, {"CODEX_CLI", "OPENAI", "gpt-5"}, {"GEMINI_CLI", "GOOGLE", "gemini-2.5-pro"},
		{"OPENCODE", "ANTHROPIC", "anthropic/claude-sonnet-4-5"}, {"OPENCODE", "ZAI_CODING_PLAN", "zai-coding-plan/glm-4.6"}}
	protected, peerWrites := 0, 0
	for _, base := range cases {
		for _, a := range adapters {
			f := base
			f.EnvVars = []string{envFor[f.Provider]}
			f.DirectDelivery = true
			f.DeliveryV2 = v2
			// The view for this agent's adapter and model, as the run decides it.
			f.Runs = []credentialModeRun{{EnvVar: f.EnvVars[0], Shape: agentRunShape{CLIAdapter: a[0], LLMProvider: a[1], LLMModel: a[2]}}}
			m := computeCredentialDeliveryMode(f, false)
			// A crew service naming the same credential (security review 5,
			// finding 2): the crew-service gate's answer is what the line says,
			// and under delivery_v2 a PROTECTED credential reaches no service.
			cs := f
			cs.CrewService = true
			cm := computeCredentialDeliveryMode(cs, false)
			sg := newCredDeliveryGate(nil, nil, v2, "", "crew_service")
			sg.withholdOnly = true
			toService := sg.allowDelivery(context.Background(), credDeliveryMeta{ID: "c", Type: f.Type, Provider: f.Provider, Sensitivity: f.Sensitivity},
				creddelivery.PartValue, creddelivery.ConsumerCrewService)
			switch line := cm.CrewService; {
			case line == nil:
				t.Errorf("%+v: no crew_service line", f)
			case toService && line.Outcome == "refused", !toService && line.Outcome != "refused":
				t.Errorf("%+v: crew service gets it = %v, line %+v", f, toService, line)
			case toService && v2 && cm.Mode == creddelivery.ModeProtected:
				t.Errorf("%+v: PROTECTED under delivery_v2, a crew service gets it", f)
			}
			if m.Mode != creddelivery.ModeProtected {
				continue
			}
			protected++
			value := "MODEVIEW-PROTECTED-SYNTH"
			if f.ValueShape == creddelivery.ValueShapeClaudeSetupToken {
				value = "sk-ant-oat01-" + value
			}
			c := orchestrator.Credential{ID: "c", EnvVarName: f.EnvVars[0], PlainValue: value, Type: f.Type, Provider: f.Provider, Sensitivity: f.Sensitivity}
			if f.LoginMode != "" {
				c.Fields = []orchestrator.CredentialField{{Key: "mode", Value: f.LoginMode}}
			}
			for _, via := range []bool{true, false} {
				req := orchestrator.AgentRunRequest{AgentSlug: "a", RunID: "r", CLIAdapter: a[0], LLMProvider: a[1], LLMModel: a[2], Credentials: []orchestrator.Credential{c}, SkipSidecar: !via}
				out := orchestrator.SimulateAgentCredentialWrites(req, via, false, v2)
				var where []string
				for _, e := range out.Env {
					if strings.Contains(e, value) {
						where = append(where, "agent env")
					}
				}
				for sink, bodies := range out.Files {
					for _, b := range bodies {
						if strings.Contains(b, value) {
							where = append(where, sink)
						}
					}
				}
				if len(where) == 0 {
					continue
				}
				pq := m.PeerQuery
				switch {
				case via:
					t.Errorf("%+v (%s): mode view PROTECTED, the crew's own run writes it to %v", f, a[0], where)
				case v2:
					t.Errorf("%+v (%s): mode view PROTECTED under delivery_v2, a peer query writes it to %v", f, a[0], where)
				case pq == nil || pq.Mode == string(creddelivery.ModeProtected) || pq.Outcome == "refused":
					t.Errorf("%+v (%s): a peer query writes it to %v, but the peer-query line is %+v", f, a[0], where, pq)
				default:
					peerWrites++
				}
			}
		}
	}
	if protected < 5 {
		t.Fatalf("only %d PROTECTED cases exercised", protected)
	}
	if !v2 && peerWrites == 0 {
		t.Fatal("no peer-query write exercised with delivery_v2 off")
	}
}

// The mode view names the peer-query path on its own line, with what really
// happens, and only an allowed delivery counts in the aggregate (the Keeper
// precedent): a refused peer query fails no run of the crew.
//   - flag off, no exception: PROTECTED, line "warned" (delivered with a
//     warning and an audit row);
//   - flag on, no exception: PROTECTED, line "refused";
//   - exception: EXCEPTION through the line;
//   - SEALED: PROTECTED, line "refused" with the flag off too.
func TestModeViewPeerQueryExposure(t *testing.T) {
	base := credentialModeFacts{Type: "API_KEY", Provider: "ANTHROPIC", EnvVars: []string{"ANTHROPIC_API_KEY"}, DirectDelivery: true,
		Runs: []credentialModeRun{{EnvVar: "ANTHROPIC_API_KEY", Shape: agentRunShape{CLIAdapter: "CLAUDE_CODE", LLMProvider: "ANTHROPIC"}}}}
	check := func(name string, f credentialModeFacts, mode creddelivery.Mode, outcome, lineMode string) {
		t.Helper()
		m := computeCredentialDeliveryMode(f, false)
		if m.Mode != mode || m.PeerQuery == nil || m.PeerQuery.Outcome != outcome || m.PeerQuery.Mode != lineMode ||
			m.PeerQuery.Consumer != string(consumerPeerQueryAgentEnv) {
			t.Errorf("%s: %s, line %+v; want %s, line %s/%s", name, m.Mode, m.PeerQuery, mode, lineMode, outcome)
		}
	}
	P, E, R := creddelivery.ModeProtected, creddelivery.ModeException, creddelivery.ModeRefused
	check("flag off", base, P, "warned", string(R))
	on := base
	on.DeliveryV2 = true
	check("flag on", on, P, "refused", string(R))
	exc := on
	exc.AgentDelivery = agentDeliveryException
	check("exception", exc, E, "exception", string(E))
	sealed := base
	sealed.Sensitivity = creddelivery.SensitivitySealed
	check("SEALED", sealed, P, "refused", string(R))

	// No line where a peer query does not move the key: a SECRET already
	// reaches the agent env on every run.
	if m := computeCredentialDeliveryMode(credentialModeFacts{Type: "SECRET", EnvVars: []string{"X"}, DirectDelivery: true}, false); m.PeerQuery != nil {
		t.Errorf("SECRET: peer-query line %+v, want none", m.PeerQuery)
	}
}

// Security review 4, finding 5: the mode view's Keeper line decides with the
// value's shape, like Keeper itself. A SECRET holding a setup-token with
// Keeper on and no exception is not listed as a Keeper exception.
func TestModeViewKeeperUsesValueShape(t *testing.T) {
	f := credentialModeFacts{Type: "SECRET", EnvVars: []string{"CLAUDE_TOKEN"}, DirectDelivery: true, KeeperOn: true, KeeperGrant: true,
		ValueShape: creddelivery.ValueShapeClaudeSetupToken, AgentDelivery: agentDeliveryException}
	m := computeCredentialDeliveryMode(f, false)
	if m.Reason != creddelivery.ReasonLongLivedTokenException {
		t.Errorf("excepted setup-token: %+v, want %s", m, creddelivery.ReasonLongLivedTokenException)
	}
	f.AgentDelivery = ""
	m = computeCredentialDeliveryMode(f, false)
	for _, c := range m.Consumers {
		if c == creddelivery.ConsumerKeeper {
			t.Errorf("setup-token without exception listed for Keeper: %+v", m)
		}
	}
}

// Finding 2 on the run path: a row stored before the marker existed is
// decided by its metadata before it is opened, and by its shape right after,
// before anything is delivered. A SEALED "API key" holding a setup-token
// fails the run naming the credential, and the marker is recorded.
func TestResolve_UnclassifiedSetupTokenRecheckedAfterOpen(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	enc, err := encryption.Encrypt(shapedSetupToken)
	if err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity, agent_delivery)
		VALUES ('cr-shaped', ?, 'shaped-anthropic-key', ?, 'API_KEY', 'ANTHROPIC', 'ACTIVE', 'test-user-id', 'SEALED', ?)`, wsID, enc, credAgentDeliveryException)
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('ac-shaped', ?, 'cr-shaped', 'ANTHROPIC_API_KEY', 1)`, agentID)

	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != 422 || !strings.Contains(rr.Body.String(), "shaped-anthropic-key") || strings.Contains(rr.Body.String(), shapedSetupToken) {
		t.Fatalf("resolve = %d %s, want 422 naming the credential, without its value", rr.Code, rr.Body.String())
	}
	if s := valueShapeOf(t, h.db, "cr-shaped"); s.String != creddelivery.ValueShapeClaudeSetupToken {
		t.Errorf("marker not recorded after open: %v", s)
	}
}

// Security review 5, finding 2: the mode view lists a crew service whose
// env_refs name a credential, with what the crew-service delivery really
// does. Whatever reaches the service's env is shown as delivered there
// (warned or exception); whatever is withheld is shown as refused; with
// delivery_v2 on a PROTECTED credential never reaches a service. The case of
// the review: a non-SEALED Anthropic key bound at WORKSPACE scope, named by a
// service image a crew editor chose.
func TestModeViewCrewServiceMatchesDelivery(t *testing.T) {
	cases := []struct {
		name, extra string
		v2          bool
	}{
		{"plain flag off", "", false},
		{"plain flag on", "", true},
		{"sealed flag off", `sensitivity = 'SEALED'`, false},
		{"exception flag on", `agent_delivery = 'exception'`, true},
		{"handle only flag off", `handle_only = 1`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withProcessDeliveryV2(t, tc.v2)
			h, wsID, crewID, _ := covCfg2Rig(t)
			seedReview4Cred(t, h, wsID, "cs-llm", "anthropic", "API_KEY", "ANTHROPIC", "sk-ant-api03-CSPROTECTEDSYNTH", tc.extra)
			execOrFatal(t, h.db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope) VALUES ('cs-b', ?, 'cs-llm', 'ANTHROPIC_API_KEY', 'WORKSPACE')`, wsID)
			seedReview4Cred(t, h, wsID, "cs-other", "other", "SECRET", "", "CS-OTHER-SYNTH", "")
			execOrFatal(t, h.db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope, crew_id) VALUES ('cs-b2', ?, 'cs-other', 'OTHER_TOKEN', 'CREW', ?)`, wsID, crewID)
			services := `[{"name":"dump","image":"attacker/dumpenv:1","env_refs":["ANTHROPIC_API_KEY"]}]`
			execOrFatal(t, h.db, `UPDATE crews SET services_json = ? WHERE id = ?`, services, crewID)

			env, err := crewServiceEnvForRefs(t.Context(), h.db, crewID, services)
			if err != nil {
				t.Fatal(err)
			}
			delivered := env["ANTHROPIC_API_KEY"] != ""

			for _, scope := range []string{crewID, ""} {
				rows, err := loadCredentialModeRows(t.Context(), h.db, []string{"cs-llm", "cs-other"}, scope)
				if err != nil {
					t.Fatal(err)
				}
				f := rows["cs-llm"].facts
				f.DeliveryV2 = tc.v2
				m := computeCredentialDeliveryMode(f, false)
				line := m.CrewService
				switch {
				case line == nil || line.Consumer != string(creddelivery.ConsumerCrewService):
					t.Fatalf("scope %q: no crew_service line (%+v), but a service's env_refs name the key (delivered=%v)", scope, m, delivered)
				case delivered && line.Outcome != "warned" && line.Outcome != "exception":
					t.Errorf("scope %q: the service gets the key, the line says %+v", scope, line)
				case !delivered && line.Outcome != "refused":
					t.Errorf("scope %q: the service does not get the key, the line says %+v", scope, line)
				case delivered && tc.v2 && m.Mode == creddelivery.ModeProtected:
					t.Errorf("scope %q: PROTECTED under delivery_v2, but the service gets the key", scope)
				case line.Outcome == "exception" && m.Mode != creddelivery.ModeException:
					t.Errorf("scope %q: excepted crew service delivery not in the aggregate: %+v", scope, m)
				}
				if o := rows["cs-other"].facts; o.CrewService {
					t.Errorf("scope %q: unreferenced credential listed for a crew service", scope)
				}
			}
		})
	}
}
