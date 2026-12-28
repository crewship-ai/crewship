package server

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// The Keeper cache is filled once at start. A value replaced or revoked since
// then must not be served from it.
func TestKeeperSecretsAdapterDoesNotServeReplacedValue(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	db := testutil.MigratedSQLDB(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	seal := func(v string) string {
		t.Helper()
		enc, err := encryption.Encrypt(v)
		if err != nil {
			t.Fatal(err)
		}
		return enc
	}
	exec(`INSERT INTO users (id, email, full_name) VALUES ('u1', 'u1@x', 'U')`)
	exec(`INSERT INTO workspaces (id, name, slug) VALUES ('w1', 'W', 'w')`)
	exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, created_by, created_at, updated_at)
		VALUES ('c1', 'w1', 'K', ?, 'SECRET', 'NONE', 'WORKSPACE', 'ACTIVE', 'u1', datetime('now'), datetime('now'))`, seal("first"))

	a := newSecretsAdapter(context.Background(), db, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if a == nil {
		t.Fatal("adapter not built")
	}
	if v, ok := a.Get("c1"); !ok || v != "first" {
		t.Fatalf("unchanged value: got (%q, %v)", v, ok)
	}
	exec(`UPDATE credentials SET encrypted_value = ? WHERE id = 'c1'`, seal("second"))
	if v, ok := a.Get("c1"); ok && v != "second" {
		t.Fatalf("served a replaced value")
	}
	exec(`UPDATE credentials SET status = 'REVOKED' WHERE id = 'c1'`)
	if _, ok := a.Get("c1"); ok {
		t.Fatal("served a revoked credential")
	}
}
