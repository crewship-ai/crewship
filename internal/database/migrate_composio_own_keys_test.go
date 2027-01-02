package database

import (
	"bytes"
	"database/sql"
	"log/slog"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

type composioKeys struct {
	*testing.T
	db  *sql.DB
	log *bytes.Buffer
}

func newComposioKeys(t *testing.T) composioKeys {
	t.Helper()
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("0123456789abcdef", 4))
	t.Setenv("COMPOSIO_API_KEY", "")
	k := composioKeys{t, openBeforeMigration(t, composioOwnKeysVersion).DB, &bytes.Buffer{}}
	k.exec(`INSERT INTO users (id, email) VALUES ('u', 'u@example.test')`)
	return k
}

func (k composioKeys) logger() *slog.Logger { return slog.New(slog.NewTextHandler(k.log, nil)) }

func (k composioKeys) exec(q string, args ...any) {
	k.Helper()
	if _, err := k.db.ExecContext(k.Context(), q, args...); err != nil {
		k.Fatalf("%s: %v", q, err)
	}
}

func (k composioKeys) text(q string, args ...any) string {
	k.Helper()
	var s sql.NullString
	if err := k.db.QueryRowContext(k.Context(), q, args...).Scan(&s); err != nil {
		k.Fatalf("%s: %v", q, err)
	}
	return s.String
}

func (k composioKeys) seal(key string) string {
	k.Helper()
	enc, err := encryption.Encrypt(key)
	if err != nil {
		k.Fatal(err)
	}
	return enc
}

// workspace has one agent with one Composio app, whose credential is named name
// and holds bound; "" stands for no credential. It was connected a day after
// settings saves a key.
func (k composioKeys) workspace(ws, name, bound string) {
	k.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?1, ?1, ?1)`, ws)
	k.exec(`INSERT INTO agents (id, workspace_id, name, slug) VALUES ('a-' || ?1, ?1, 'A', 'a')`, ws)
	k.exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, endpoint, icon, created_at) VALUES ('s-' || ?1, ?1, 'composio-a-' || ?1 || '-gmail', 'Composio: gmail', 'https://mcp.example.test', 'composio', '2026-01-02T00:00:00Z')`, ws)
	if bound != "" {
		k.credential("c-"+ws, ws, name, bound)
		k.exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, credential_approved_by, created_at)
			VALUES ('b-' || ?1, 'a-' || ?1, 's-' || ?1, 'workspace', 'c-' || ?1, 'u', '2026-01-02T00:00:00Z')`, ws)
	}
}

func (k composioKeys) credential(id, ws, name, key string) {
	k.exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, created_by) VALUES (?, ?, ?, ?, 'API_KEY', 'CUSTOM', 'WORKSPACE', 'u')`,
		id, ws, name, k.seal(key))
}

func (k composioKeys) entered(id string) {
	k.exec(`INSERT INTO credential_audit (id, credential_id, event_type) VALUES ('e-' || ?1, ?1, 'CREATED')`, id)
}

// settings with a nil label are what the default connector wrote.
func (k composioKeys) settings(ws, key string, label any) {
	k.exec(`INSERT INTO composio_settings (workspace_id, encrypted_api_key, label, default_user_id, default_mcp_server_id, updated_at) VALUES (?, ?, ?, 'person', 'srv', '2026-01-01T00:00:00Z')`,
		ws, k.seal(key), label)
}

func (k composioKeys) migrate() {
	k.Helper()
	if err := Migrate(k.Context(), k.db, k.logger()); err != nil {
		k.Fatal(err)
	}
}

// app is "works", or "suspended" when nothing of the app can be used: it is
// listed, off, and its credential is gone.
func (k composioKeys) app(ws string) string {
	k.Helper()
	return k.text(`SELECT CASE
		WHEN b.enabled = 1 AND s.enabled = 1 AND c.encrypted_value <> '' AND c.deleted_at IS NULL THEN 'works'
		WHEN b.enabled = 0 AND s.enabled = 0 AND b.credential_id IS NULL AND b.credential_approved_by IS NULL THEN 'suspended'
		ELSE 'neither' END
		FROM agent_mcp_bindings b JOIN workspace_mcp_servers s ON s.id = b.mcp_server_id
		LEFT JOIN credentials c ON c.id = b.credential_id WHERE b.id = 'b-' || ?`, ws)
}

// key is what became of the app's stored key: "kept" or "suspended".
func (k composioKeys) key(ws string) string {
	k.Helper()
	return k.text(`SELECT CASE
		WHEN encrypted_value <> '' AND deleted_at IS NULL AND status = 'REVOKED' AND last_error = ?2 THEN 'suspended'
		WHEN encrypted_value <> '' AND status = 'ACTIVE' THEN 'kept' ELSE 'neither' END
		FROM credentials WHERE id = 'c-' || ?1`, ws, ComposioKeyOriginUnknown)
}

// Whatever an app was connected with, the upgrade switches it off and keeps every
// value; it differs only in which stored keys can still be used.
func TestComposioOwnKeys_Upgrade(t *testing.T) {
	const managed = "composio-managed-key"
	for _, tc := range []struct {
		name  string
		setup func(composioKeys)
		key   string
		own   string // workspaces that keep a key of their own
	}{
		{"connected with the workspace's own key", func(k composioKeys) {
			k.workspace("w", managed, "ak_own")
			k.settings("w", "ak_own", "")
		}, "kept", "1"},
		{"the same, credential renamed", func(k composioKeys) {
			k.workspace("w", "Mail", "ak_own")
			k.settings("w", "ak_own", "Project")
		}, "kept", "1"},
		{"own key saved over the default connector's copy, old connection left", func(k composioKeys) {
			k.workspace("w", managed, "ak_own")
			k.settings("w", "ak_server", nil)
			k.exec(`UPDATE composio_settings SET encrypted_api_key = ?, label = '', updated_at = '2026-01-03T00:00:00Z'`, k.seal("ak_own"))
		}, "kept", "1"},
		// Older versions took the server's key when the workspace's own could not
		// be read; the connection is newer than the key.
		{"own key saved, app connected later with the server's", func(k composioKeys) {
			k.workspace("w", managed, "ak_server")
			k.settings("w", "ak_own", "")
		}, "suspended", "1"},
		{"server key, still set", func(k composioKeys) {
			k.Setenv("COMPOSIO_API_KEY", "ak_server")
			k.workspace("w", managed, "ak_server")
		}, "suspended", "0"},
		{"server key, changed since", func(k composioKeys) {
			k.Setenv("COMPOSIO_API_KEY", "ak_new_server")
			k.workspace("w", managed, "ak_server")
		}, "suspended", "0"},
		{"server key, removed since", func(k composioKeys) {
			k.workspace("w", managed, "ak_server")
		}, "suspended", "0"},
		{"server key through the default connector", func(k composioKeys) {
			k.workspace("w", managed, "ak_server")
			k.settings("w", "ak_server", nil)
		}, "suspended", "0"},
		{"server key a person saved as the workspace's own", func(k composioKeys) {
			k.Setenv("COMPOSIO_API_KEY", "ak_server")
			k.workspace("w", managed, "ak_server")
			k.settings("w", "ak_server", "Ours")
		}, "suspended", "0"},
		{"server key, credential renamed", func(k composioKeys) {
			k.workspace("w", "Mail", "ak_server")
		}, "suspended", "0"},
		{"reserved name, created by a person", func(k composioKeys) {
			k.workspace("w", managed, "ak_typed")
			k.entered("c-w")
		}, "suspended", "0"},
		{"a person's credential on the app", func(k composioKeys) {
			k.workspace("w", "Mail", "ak_typed")
			k.entered("c-w")
		}, "kept", "0"},
		{"own key that cannot be read", func(k composioKeys) {
			k.workspace("w", managed, "ak_own")
			k.settings("w", "ak_own", "")
			k.exec(`UPDATE composio_settings SET encrypted_api_key = 'broken'`)
		}, "suspended", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newComposioKeys(t)
			tc.setup(k)
			const values = `SELECT (SELECT group_concat(encrypted_value) FROM credentials) || '|' || COALESCE((SELECT encrypted_api_key FROM composio_settings), '-')`
			before := k.text(values)
			k.migrate()
			if app, key := k.app("w"), k.key("w"); app != "suspended" || key != tc.key {
				t.Errorf("app %s, key %s; want suspended, %s", app, key, tc.key)
			}
			if k.text(values) != before {
				t.Error("the upgrade changed a stored value")
			}
			wantAudit := map[string]string{"suspended": `{"reason":"composio_key_origin_unknown"}`}[tc.key]
			if got := k.text(`SELECT group_concat(metadata_json) FROM credential_audit WHERE credential_id = 'c-w' AND event_type = 'REVOKE'`); got != wantAudit {
				t.Errorf("audit %q, want %q", got, wantAudit)
			}
			if got := k.text(`SELECT COUNT(*) FROM composio_settings WHERE default_user_id IS NOT NULL OR default_mcp_server_id IS NOT NULL`); got != "0" {
				t.Error("the default connector is still set")
			}
			if got := k.text(`SELECT COUNT(*) FROM composio_settings WHERE label IS NOT NULL`); got != tc.own {
				t.Errorf("%s workspaces keep a key of their own, want %s", got, tc.own)
			}
			if strings.Contains(k.log.String(), "ak_") {
				t.Error("the log carries a key")
			}
		})
	}
}

func TestComposioOwnKeys_LeavesOtherCredentialsAlone(t *testing.T) {
	k := newComposioKeys(t)
	k.Setenv("COMPOSIO_API_KEY", "ak_server")
	k.workspace("w", "composio-managed-key", "ak_server")
	k.credential("other", "w", "Another service", "another-secret")
	k.credential("typed-same", "w", "Typed by a person", "ak_server")
	k.entered("typed-same")
	k.exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, endpoint, icon) VALUES ('mine', 'w', 'my-composio', 'Mine', 'https://mcp.example.test/mine', 'composio')`)
	k.exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id) VALUES ('mine', 'a-w', 'mine', 'workspace', 'other')`)
	k.migrate()
	if got := k.text(`SELECT group_concat(id || ':' || status) FROM (SELECT id, status FROM credentials ORDER BY id)`); got != "c-w:REVOKED,other:ACTIVE,typed-same:REVOKED" {
		t.Errorf("credentials: %s", got)
	}
	if got := k.text(`SELECT b.enabled || b.credential_id || s.enabled FROM agent_mcp_bindings b JOIN workspace_mcp_servers s ON s.id = b.mcp_server_id WHERE b.id = 'mine'`); got != "1other1" {
		t.Errorf("a server somebody added by hand: %s", got)
	}
}

// Connecting an app wrote the key in use over a credential of the reserved name,
// also over one a person had entered.
func TestComposioOwnKeys_CredentialAPersonEntered(t *testing.T) {
	const later = `UPDATE credentials SET updated_at = '2026-01-03T00:00:00Z' WHERE workspace_id = ?`
	cases := []struct{ ws, name, change, want string }{
		{"untouched", composioManagedKey, `SELECT ?`, "kept"},
		{"written-over", composioManagedKey, later, "suspended"},
		{"retired", composioManagedKey + " [retired:c-retired]", later, "suspended"},
	}
	k := newComposioKeys(t)
	for _, tc := range cases {
		k.workspace(tc.ws, "", "")
		k.credential("c-"+tc.ws, tc.ws, tc.name, "ak_unknown")
		k.entered("c-" + tc.ws)
		k.exec(`UPDATE credentials SET created_at = '2026-01-01T00:00:00Z', updated_at = '2026-01-01T00:00:00Z' WHERE workspace_id = ?`, tc.ws)
		k.exec(tc.change, tc.ws)
	}
	k.migrate()
	for _, tc := range cases {
		if got := k.key(tc.ws); got != tc.want {
			t.Errorf("%s: key %s, want %s", tc.ws, got, tc.want)
		}
		if got := k.text(`SELECT name FROM credentials WHERE workspace_id = ?`, tc.ws); got != tc.name {
			t.Errorf("%s: the person's credential is now called %q", tc.ws, got)
		}
	}
}

// The next starts change nothing, also after a manager connected the app again.
func TestComposioOwnKeys_LaterStarts(t *testing.T) {
	k := newComposioKeys(t)
	k.workspace("w", "composio-managed-key", "ak_server")
	k.migrate()
	k.migrate()
	if got := k.app("w"); got != "suspended" {
		t.Fatalf("after the second start the app is %s", got)
	}
	k.settings("w", "ak_own", "")
	if got := k.app("w"); got != "suspended" {
		t.Fatalf("saving a key alone made the app %s", got)
	}
	k.credential("c2", "w", "composio-managed-key 2", "ak_own")
	k.exec(`UPDATE agent_mcp_bindings SET credential_id = 'c2', enabled = 1`)
	k.exec(`UPDATE workspace_mcp_servers SET enabled = 1`)
	k.migrate()
	if got := k.app("w"); got != "works" {
		t.Errorf("after connecting again and a restart the app is %s", got)
	}
}
