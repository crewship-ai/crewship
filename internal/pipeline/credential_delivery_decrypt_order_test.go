package pipeline

import (
	"context"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// M-01: the routine vault resolver decides BEFORE it decrypts. A refused
// credential's envelope is never handed to Decrypt (observed through
// encryption.ObserveDecryptsForTesting); an allowed one is (positive control).
func TestDecryptOrder_VaultCredentialResolver(t *testing.T) {
	cases := []struct {
		name, set, target string
		v2, want, approve bool
	}{
		{name: "sealed secret template", set: `sensitivity = 'SEALED', agent_delivery = 'exception'`},
		{name: "handle_only secret template", set: `handle_only = 1, agent_delivery = 'exception'`},
		{name: "no protected path with delivery_v2", v2: true},
		{name: "positive: exception", set: `agent_delivery = 'exception'`, v2: true, want: true},
		{name: "sealed http step without an approved destination", set: `sensitivity = 'SEALED'`, target: "api.partner.com"},
		{name: "positive: sealed http step approved by an admin", set: `sensitivity = 'SEALED'`, target: "api.partner.com", v2: true, want: true, approve: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ENCRYPTION_KEY", testEncryptionKey)
			prev := credentialDeliveryV2.Load()
			SetCredentialDeliveryV2(tc.v2)
			t.Cleanup(func() { SetCredentialDeliveryV2(prev) })
			db := openPolicyTestDB(t)
			t.Cleanup(func() { db.Close() })
			seedCredential(t, db, "c1", "ws_test", "", "API_KEY", "ACTIVE", "tok-m01", "2026-01-01T00:00:00Z")
			if _, err := db.Exec(`UPDATE credentials SET name = 'partner-key' WHERE id = 'c1'`); err != nil {
				t.Fatal(err)
			}
			if tc.set != "" {
				if _, err := db.Exec(`UPDATE credentials SET ` + tc.set + ` WHERE id = 'c1'`); err != nil {
					t.Fatal(err)
				}
			}
			var envelope string
			if err := db.QueryRow(`SELECT encrypted_value FROM credentials WHERE id = 'c1'`).Scan(&envelope); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			opened := 0
			t.Cleanup(encryption.ObserveDecryptsForTesting(func(env string) {
				if env == envelope {
					mu.Lock()
					opened++
					mu.Unlock()
				}
			}))
			ctx := context.Background()
			if tc.target != "" {
				var target *credentialTarget
				ctx, target = withCredentialTarget(ctx, tc.target)
				target.pipelineID, target.urlTemplate = "p1", "https://api.partner.com/v1"
			}
			if tc.approve {
				if _, err := db.Exec(`INSERT INTO routine_http_credential_approvals (pipeline_id, workspace_id, credential_type, url_template, approved_by, approved_at)
					VALUES ('p1', 'ws_test', 'api_key', 'https://api.partner.com/v1', 'admin-1', '2026-12-05T00:00:00Z')`); err != nil {
					t.Fatal(err)
				}
			}
			got, err := NewVaultCredentialResolver(db)(ctx, RunScope{WorkspaceID: "ws_test"}, "API_KEY")
			mu.Lock()
			n := opened
			mu.Unlock()
			if tc.want {
				if err != nil || got != "tok-m01" || n == 0 {
					t.Fatalf("got (%q, %v) opened=%d, want the value decrypted", got, err, n)
				}
				return
			}
			assertPipelineRefused(t, got, err)
			if n != 0 {
				t.Fatalf("refused credential decrypted %d time(s); Decide must come first", n)
			}
		})
	}
}
