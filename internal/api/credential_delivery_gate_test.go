package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
)

// deliveryAuditRows returns the DELIVERY_DECISION metadata written for one
// credential, oldest first.
func deliveryAuditRows(t *testing.T, db *sql.DB, credID string) []map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT COALESCE(metadata_json,'') FROM credential_audit
		WHERE credential_id = ? AND event_type = ? ORDER BY occurred_at, rowid`, credID, string(AuditEventDeliveryDecision))
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatalf("audit metadata %q: %v", raw, err)
			}
		}
		out = append(out, m)
	}
	return out
}

// seedGateCredential inserts one ACTIVE credential with the given metadata and
// plaintext value, returning its id.
func seedGateCredential(t *testing.T, db *sql.DB, wsID, userID, id, name, credType, sensitivity string, handleOnly bool, agentDelivery, value string) {
	t.Helper()
	seedCredentialEnc(t, db, wsID, userID, id, name, value)
	ho := 0
	if handleOnly {
		ho = 1
	}
	if sensitivity == "" {
		sensitivity = "STANDARD"
	}
	execOrFatal(t, db, `UPDATE credentials SET type = ?, sensitivity = ?, handle_only = ?, agent_delivery = ? WHERE id = ?`,
		credType, sensitivity, ho, agentDelivery, id)
}

// TestCredDeliveryGate_RolloutMatrix pins the delivery gate's contract for
// every class of decision, with the delivery-v2 flag off and on:
//
//   - allowed (sidecar)          → delivered, no audit, no refusal
//   - admin exception            → delivered, audited as an exception
//   - no protected path, flag off → delivered (today's behaviour), warned + audited
//   - no protected path, flag on  → not delivered, run refused, audited
//   - SEALED, flag off           → not delivered, run refused (always enforced)
//   - handle_only, flag off      → not delivered, withheld (never fails the run)
func TestCredDeliveryGate_RolloutMatrix(t *testing.T) {
	db := setupTestDB(t)
	ensureEncryptionKey(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	seedGateCredential(t, db, wsID, userID, "g-llm", "g-llm", "API_KEY", "", false, "", "v")
	seedGateCredential(t, db, wsID, userID, "g-exc", "g-exc", "GENERIC_SECRET", "", false, credAgentDeliveryException, "v")
	seedGateCredential(t, db, wsID, userID, "g-plain", "g-plain", "GENERIC_SECRET", "", false, "", "v")
	seedGateCredential(t, db, wsID, userID, "g-sealed", "g-sealed", "GENERIC_SECRET", "SEALED", false, credAgentDeliveryException, "v")
	seedGateCredential(t, db, wsID, userID, "g-handle", "g-handle", "GENERIC_SECRET", "", true, "", "v")

	cases := []struct {
		id        string
		consumer  creddelivery.Consumer
		v2        bool
		deliver   bool
		refuseRun bool
		wantAudit string // outcome recorded, "" = no audit row
	}{
		{"g-llm", creddelivery.ConsumerSidecarProxy, false, true, false, ""},
		{"g-llm", creddelivery.ConsumerSidecarProxy, true, true, false, ""},
		{"g-exc", creddelivery.ConsumerAgentEnv, false, true, false, "exception"},
		{"g-exc", creddelivery.ConsumerAgentEnv, true, true, false, "exception"},
		{"g-plain", creddelivery.ConsumerAgentEnv, false, true, false, "warned"},
		{"g-plain", creddelivery.ConsumerAgentEnv, true, false, true, "refused"},
		{"g-sealed", creddelivery.ConsumerAgentEnv, false, false, true, "refused"},
		{"g-sealed", creddelivery.ConsumerAgentEnv, true, false, true, "refused"},
		{"g-handle", creddelivery.ConsumerAgentEnv, false, false, false, "withheld"},
		{"g-handle", creddelivery.ConsumerAgentEnv, true, false, false, "withheld"},
	}
	for _, tc := range cases {
		name := tc.id + "/" + string(tc.consumer)
		if tc.v2 {
			name += "/v2"
		}
		t.Run(name, func(t *testing.T) {
			execOrFatal(t, db, `DELETE FROM credential_audit WHERE credential_id = ?`, tc.id)
			meta, err := loadCredDeliveryMeta(context.Background(), db, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			g := newCredDeliveryGate(db, newTestLogger(), tc.v2, "", "agent_run")
			got := g.allowDelivery(context.Background(), meta, creddelivery.PartValue, tc.consumer)
			if got != tc.deliver {
				t.Fatalf("allowDelivery = %v, want %v", got, tc.deliver)
			}
			err = g.err()
			if tc.refuseRun {
				var refused *credentialDeliveryRefusedError
				if !errors.As(err, &refused) {
					t.Fatalf("err() = %v, want a credentialDeliveryRefusedError", err)
				}
				if !strings.Contains(err.Error(), tc.id) {
					t.Errorf("refusal %q does not name the credential %s", err.Error(), tc.id)
				}
			} else if err != nil {
				t.Fatalf("err() = %v, want nil", err)
			}
			rows := deliveryAuditRows(t, db, tc.id)
			if tc.wantAudit == "" {
				if len(rows) != 0 {
					t.Fatalf("audit rows = %v, want none", rows)
				}
				return
			}
			if len(rows) != 1 {
				t.Fatalf("audit rows = %v, want exactly one", rows)
			}
			if rows[0]["outcome"] != tc.wantAudit || rows[0]["consumer"] != string(tc.consumer) {
				t.Errorf("audit = %v, want outcome %q consumer %q", rows[0], tc.wantAudit, tc.consumer)
			}
		})
	}
}

// TestCredDeliveryGate_RefusalNeverCarriesTheValue: the run error names the
// credential (id and name) and the reason, never its plaintext.
func TestCredDeliveryGate_RefusalNeverCarriesTheValue(t *testing.T) {
	db := setupTestDB(t)
	ensureEncryptionKey(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	const secret = "sk-gate-value-must-not-leak"
	seedGateCredential(t, db, wsID, userID, "g-leak", "deploy-token", "GENERIC_SECRET", "SEALED", false, "", secret)
	meta, err := loadCredDeliveryMeta(context.Background(), db, "g-leak")
	if err != nil {
		t.Fatal(err)
	}
	g := newCredDeliveryGate(db, newTestLogger(), false, "", "agent_run")
	g.allowDelivery(context.Background(), meta, creddelivery.PartValue, creddelivery.ConsumerAgentEnv)
	msg := g.err().Error()
	if !strings.Contains(msg, "deploy-token") || !strings.Contains(msg, creddelivery.ReasonSealedAgent) {
		t.Errorf("refusal %q must name the credential and the reason", msg)
	}
	if strings.Contains(msg, secret) {
		t.Fatalf("refusal leaks the value: %q", msg)
	}
	for _, r := range deliveryAuditRows(t, db, "g-leak") {
		raw, _ := json.Marshal(r)
		if strings.Contains(string(raw), secret) {
			t.Fatalf("audit leaks the value: %s", raw)
		}
	}
}

// TestCredDeliveryGate_AuditIsDeduplicated: a warning repeated on every run
// start writes one audit row per (credential, consumer, outcome) window, not
// one per resolve.
func TestCredDeliveryGate_AuditIsDeduplicated(t *testing.T) {
	db := setupTestDB(t)
	ensureEncryptionKey(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	seedGateCredential(t, db, wsID, userID, "g-dup", "g-dup", "GENERIC_SECRET", "", false, "", "v")
	meta, err := loadCredDeliveryMeta(context.Background(), db, "g-dup")
	if err != nil {
		t.Fatal(err)
	}
	dedup := newCredDeliveryAuditDedup()
	for i := 0; i < 3; i++ {
		g := newCredDeliveryGate(db, newTestLogger(), false, "", "agent_run")
		g.dedup = dedup
		g.allowDelivery(context.Background(), meta, creddelivery.PartValue, creddelivery.ConsumerAgentEnv)
	}
	if rows := deliveryAuditRows(t, db, "g-dup"); len(rows) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rows))
	}
}

// TestAgentRunConsumer pins how a delivered row is classified: an LLM key the
// sidecar proxy serves is Protected, everything that lands in the agent's
// environment or files is not.
func TestAgentRunConsumer(t *testing.T) {
	cases := []struct {
		d    deliveredCredential
		want creddelivery.Consumer
	}{
		{deliveredCredential{Type: "API_KEY", Provider: "ANTHROPIC", EnvVar: "ANTHROPIC_API_KEY"}, creddelivery.ConsumerSidecarProxy},
		{deliveredCredential{Type: "API_KEY", Provider: "NONE", EnvVar: "OPENAI_API_KEY"}, creddelivery.ConsumerSidecarProxy},
		{deliveredCredential{Type: "API_KEY", Provider: "OPENROUTER", EnvVar: "WHATEVER"}, creddelivery.ConsumerSidecarProxy},
		{deliveredCredential{Type: "API_KEY", Provider: "OPENAI_COMPAT", EnvVar: "OPENAI_API_KEY"}, creddelivery.ConsumerSidecarProxy},
		{deliveredCredential{Type: "API_KEY", Provider: "CURSOR", EnvVar: "CURSOR_API_KEY"}, creddelivery.ConsumerAgentEnv},
		{deliveredCredential{Type: "AI_CLI_TOKEN", Provider: "ANTHROPIC", EnvVar: "CLAUDE_CODE_OAUTH_TOKEN"}, creddelivery.ConsumerAgentEnv},
		{deliveredCredential{Type: "PROVIDER_LOGIN", Provider: "OPENAI", EnvVar: "OPENAI_API_KEY"}, creddelivery.ConsumerAgentFile},
		{deliveredCredential{Type: "GENERIC_SECRET", Provider: "GITHUB", EnvVar: "GH_TOKEN"}, creddelivery.ConsumerAgentEnv},
		{deliveredCredential{Type: "OAUTH2", Provider: "NONE", EnvVar: "GOOGLE_ACCESS_TOKEN"}, creddelivery.ConsumerAgentEnv},
	}
	for _, tc := range cases {
		if got := agentRunConsumer(tc.d, agentRunShape{}); got != tc.want {
			t.Errorf("agentRunConsumer(%s/%s/%s) = %s, want %s", tc.d.Type, tc.d.Provider, tc.d.EnvVar, got, tc.want)
		}
	}
}
