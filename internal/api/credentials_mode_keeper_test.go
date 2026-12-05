package api

import (
	"context"
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// Third security review, #7: with Keeper on, an agent holding a grant can have
// /keeper/execute inject the value into a command in its container. The mode
// view must say so instead of showing only the run's own path.
func TestCredentialDeliveryMode_KeeperListedWhenEnabled(t *testing.T) {
	keeper := func(f credentialModeFacts) credentialModeFacts {
		f.KeeperOn, f.KeeperGrant, f.DirectDelivery = true, true, true
		return f
	}
	cases := []struct {
		name       string
		facts      credentialModeFacts
		wantMode   creddelivery.Mode
		wantReason string
		wantKeeper bool
	}{
		{"protected llm key reaches keeper", keeper(credentialModeFacts{Type: "API_KEY", Provider: "ANTHROPIC"}),
			creddelivery.ModeException, creddelivery.ReasonKeeperHandleOnly, true},
		{"sealed llm key: keeper refuses, still protected", keeper(credentialModeFacts{Type: "API_KEY", Provider: "ANTHROPIC", Sensitivity: "SEALED"}),
			creddelivery.ModeProtected, creddelivery.ReasonSidecar, false},
		{"claude setup-token with exception", keeper(credentialModeFacts{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", AgentDelivery: "exception"}),
			creddelivery.ModeException, creddelivery.ReasonLongLivedTokenException, true},
		{"claude setup-token without exception stays refused", keeper(credentialModeFacts{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC"}),
			creddelivery.ModeRefused, creddelivery.ReasonLongLivedTokenNoException, false},
		{"keeper off", credentialModeFacts{Type: "API_KEY", Provider: "ANTHROPIC", KeeperGrant: true},
			creddelivery.ModeProtected, creddelivery.ReasonSidecar, false},
		{"no agent grant", credentialModeFacts{Type: "API_KEY", Provider: "ANTHROPIC", KeeperOn: true},
			creddelivery.ModeProtected, creddelivery.ReasonSidecar, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.facts
			f.DeliveryV2 = true // run paths; flag off: TestModeViewPeerQueryExposure
			got := computeCredentialDeliveryMode(f, false)
			if got.Mode != tc.wantMode || got.Reason != tc.wantReason {
				t.Fatalf("got %s/%s via %s (%v), want %s/%s", got.Mode, got.Reason, got.Consumer, got.Consumers, tc.wantMode, tc.wantReason)
			}
			if has := slices.Contains(got.Consumers, creddelivery.ConsumerKeeper); has != tc.wantKeeper {
				t.Fatalf("consumers = %v, keeper listed %v, want %v", got.Consumers, has, tc.wantKeeper)
			}
		})
	}
}

// The handler reads Keeper's instance setting and the agent grant.
func TestCredentialDeliveryMode_HandlerFollowsKeeperSetting(t *testing.T) {
	withProcessDeliveryV2(t, true) // run paths; flag off: TestModeViewPeerQueryExposure
	db := setupTestDB(t)
	ownerID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, ownerID)
	seedCrew(t, db, "kc", wsID, "K", "k")
	seedAgent(t, db, "ka", wsID, "kc", "K", "k")
	execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, created_by, created_at, updated_at)
		VALUES ('kcred', ?, 'ANTHROPIC_KEY', 'enc', 'API_KEY', 'ANTHROPIC', 'WORKSPACE', 'ACTIVE', ?, datetime('now'), datetime('now'))`, wsID, ownerID)
	execOrFatal(t, db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('kac', 'ka', 'kcred', 'ANTHROPIC_API_KEY')`)
	rows, err := loadCredentialModeRows(context.Background(), db, []string{"kcred"}, "")
	if err != nil {
		t.Fatal(err)
	}
	on := false
	h := &CredentialHandler{db: db, keeperEnabled: func() bool { return on }}
	if m := h.deliveryMode(rows["kcred"].facts); m.Mode != creddelivery.ModeProtected {
		t.Fatalf("keeper off: %s via %v, want PROTECTED", m.Mode, m.Consumers)
	}
	on = true
	if m := h.deliveryMode(rows["kcred"].facts); m.Mode != creddelivery.ModeException || m.Consumer != creddelivery.ConsumerKeeper {
		t.Fatalf("keeper on: %s via %s, want EXCEPTION via keeper", m.Mode, m.Consumer)
	}
}
