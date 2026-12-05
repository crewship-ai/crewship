package api

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// credential_fields.encrypted_value holds the secret parts of multi-part
// credentials (PRD-CREDENTIALS-V2 §2.2). It must be in the envelope inventory
// or a master-key rotation leaves them on the retired key, and removing that
// key afterwards makes every such part undecryptable.
//
// The table has no `id` column: its key is (credential_id, key). The
// converter addresses rows by SQLite rowid, which a composite-PK table
// without WITHOUT ROWID still has; this test proves the conversion targets
// exactly the right row and leaves cleartext parts (is_secret = 0, value set,
// encrypted_value NULL) alone.
func TestReencrypt_RotatesCredentialFieldSecretParts(t *testing.T) {
	found := false
	for _, c := range encryption.EnvelopeColumns {
		if c.Table == "credential_fields" && c.Column == "encrypted_value" {
			found = true
		}
	}
	if !found {
		t.Fatalf("credential_fields.encrypted_value missing from encryption.EnvelopeColumns")
	}

	reencSetV1(t)
	db := setupTestDB(t)
	seedReencryptFixtures(t, db)
	reencExec(t, db, `INSERT INTO credential_fields (credential_id, key, encrypted_value, is_secret, ordinal) VALUES ('c1', 'secret_access_key', ?, 1, 0)`,
		reencMustEncrypt(t, "part-secret-A"))
	reencExec(t, db, `INSERT INTO credential_fields (credential_id, key, encrypted_value, is_secret, ordinal) VALUES ('c3', 'secret_access_key', ?, 1, 0)`,
		reencMustEncrypt(t, "part-secret-B"))
	reencExec(t, db, `INSERT INTO credential_fields (credential_id, key, value, is_secret, ordinal) VALUES ('c1', 'region', 'eu-central-1', 0, 1)`)

	reencRotateToV2(t)
	rec, out := callReencrypt(t, db, "OWNER")
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// 9 from the shared fixtures + the two secret parts.
	if out.Reencrypted != 11 || out.Failed != 1 {
		t.Fatalf("reencrypted = %d failed = %d, want 11 / 1 (%s)", out.Reencrypted, out.Failed, rec.Body.String())
	}
	for cred, want := range map[string]string{"c1": "part-secret-A", "c3": "part-secret-B"} {
		var stored string
		if err := db.QueryRow(`SELECT encrypted_value FROM credential_fields WHERE credential_id = ? AND key = 'secret_access_key'`, cred).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(stored, "v2:") {
			t.Fatalf("%s part not rotated: %q", cred, stored[:min(12, len(stored))])
		}
		if plain, err := encryption.Decrypt(stored); err != nil || plain != want {
			t.Fatalf("%s part round-trip = (%q, %v), want %q", cred, plain, err, want)
		}
	}
	var v string
	var enc *string
	if err := db.QueryRow(`SELECT value, encrypted_value FROM credential_fields WHERE credential_id = 'c1' AND key = 'region'`).Scan(&v, &enc); err != nil {
		t.Fatal(err)
	}
	if v != "eu-central-1" || enc != nil {
		t.Fatalf("cleartext part changed: value=%q encrypted_value=%v", v, enc)
	}
}
