package backup

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// A new column stays out of workspace and crew backups until somebody decides
// about it here.
func TestEveryColumnIsExportedOrRefused(t *testing.T) {
	db := openMigratedDBCov(t)
	tables := slices.Clone(BackupTables)
	for table := range crewDumpTables {
		if !slices.Contains(tables, table) {
			tables = append(tables, table)
		}
	}
	for _, table := range tables {
		rows, err := db.Query(`SELECT name FROM pragma_table_xinfo(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		present := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			present[name] = true
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
		for name := range present {
			_, refused := notExported[table][name]
			if slices.Contains(exportColumns[table], name) == refused {
				t.Errorf("%s.%s: decide whether a backup carries it, in exportColumns or notExported", table, name)
			}
		}
		for _, name := range exportColumns[table] {
			if !present[name] {
				t.Errorf("%s.%s is listed for export and does not exist", table, name)
			}
		}
	}
	for table := range exportColumns {
		if !slices.Contains(tables, table) {
			t.Errorf("%s has export columns but no backup carries it", table)
		}
	}
}

// carriedSecrets are the secrets a workspace backup carries on purpose, so that
// a restore works. The payload is always encrypted.
var carriedSecrets = map[string]string{
	"credentials.encrypted_value":                "encrypted with the key of the server",
	"credentials.encrypted_refresh_token":        "encrypted with the key of the server",
	"credentials.oauth_client_secret_enc":        "encrypted with the key of the server",
	"credentials.oauth_refresh_token_enc":        "encrypted with the key of the server",
	"credential_fields.encrypted_value":          "encrypted with the key of the server",
	"notification_channels.secret_enc":           "encrypted with the key of the server",
	"composio_settings.encrypted_api_key":        "encrypted with the key of the server",
	"agents.webhook_secret":                      "restored only when it is the secret that works on the server today; a fork gets a new one",
	"agents.previous_webhook_secret":             "never restored",
	"pipeline_webhooks.token":                    "senders outside keep working after a restore; a fork gets a new one",
	"pipeline_webhooks.token_hash":               "senders outside keep working after a restore; a fork gets a new one",
	"pipeline_webhooks.signing_secret":           "senders outside keep working after a restore; a fork gets a new one",
	"pipeline_webhooks.previous_signing_secret":  "senders outside keep working after a restore; a fork gets a new one",
	"page_webhooks.token_hash":                   "digest; a fork gets a new one",
	"workspace_invitations.token":                "digest; a fork ends it",
	"port_exposures.token":                       "a fork ends it",
	"port_exposures.token_hash":                  "a fork ends it",
	"page_public_tokens.token_hash":              "digest; every restore revokes the link",
	"pipeline_waitpoints.token":                  "names a waiting decision",
	"pipeline_waitpoints.callback_token_hash":    "digest",
	"artifact_client_recipients.token_hash":      "digest",
	"artifact_client_recipients.next_token_hash": "digest",
	"artifact_client_recipients.code_hash":       "digest",
	"gridcraft_operations.token":                 "names a finished operation",
	"issue_mutation_outbox.lease_token":          "names a worker's lease",
}

// notASecret matches names that only sound like one.
var notASecret = regexp.MustCompile(`_hash$|_key$|^key$|^hash$|_tokens$|_key_id$|_key_ref$|^token_(count|budget)$|_token_(count|budget)$|_token_url$|_expires_at$|^tokens_used$|^is_secret$|_token$|_secret_set_`)

// A column that sounds like a secret needs a second look, in addition to the
// list of columns.
func TestExportedSecretsAreNamed(t *testing.T) {
	sounds := regexp.MustCompile(`(?i)hash|token|secret|passw|key`)
	strong := regexp.MustCompile(`(?i)token_hash|code_hash|password|passwd|_enc$|encrypted|(^|_)(token|secret)$`)
	for table, columns := range exportColumns {
		for _, column := range columns {
			name := table + "." + column
			_, carried := carriedSecrets[name]
			switch {
			case column == "is_secret" || column == "save_requires_run_token":
				// a flag, not a value
			case strong.MatchString(column) && !carried:
				t.Errorf("%s looks like a secret; leave it out or say in carriedSecrets why a backup carries it", name)
			case sounds.MatchString(column) && !carried && !notASecret.MatchString(column) && !strings.HasPrefix(name, "workspace_artifact_creation_policy."):
				t.Errorf("%s sounds like a secret; say in carriedSecrets why a backup carries it", name)
			}
		}
	}
	for name := range carriedSecrets {
		table, column, _ := strings.Cut(name, ".")
		if !slices.Contains(exportColumns[table], column) {
			t.Errorf("%s is named here and not exported", name)
		}
	}
	if slices.Contains(exportColumns["users"], "hashed_password") || slices.Contains(exportColumns["page_public_tokens"], "password_hash") {
		t.Error("a password is exported")
	}
}

// Everybody an exported row points at goes along, whichever table it is, and
// nobody else. A new table with a link to a person is covered by itself.
func TestDumpCarriesEverybodyItsRowsPointAt(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDBCov(t)
	ws, _ := seedCovWorkspace(t, db, "guard")
	for _, q := range []string{
		`INSERT INTO users(id,email,hashed_password) VALUES('left','left@example.test','synthetic-password-hash'),('maker','maker@example.test','synthetic-password-hash'),('stranger','stranger@example.test','synthetic-password-hash')`,
		`INSERT INTO credentials(id,workspace_id,name,encrypted_value,scope,created_by) VALUES('k','ws_cov_guard','Key','x','WORKSPACE','left')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('page','ws_cov_guard','page','Page','maker','{}')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('other','Other','other')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('om','other','stranger','OWNER')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	dump, err := DumpWorkspace(ctx, db, ws)
	if err != nil {
		t.Fatal(err)
	}
	people := map[string]bool{}
	for _, row := range dump.Tables["users"] {
		people[rowString(row, "id")] = true
	}
	if !people["left"] || !people["maker"] || people["stranger"] {
		t.Fatalf("people = %v", people)
	}
	if text := fmt.Sprint(dump.Tables); strings.Contains(text, "synthetic-password-hash") {
		t.Fatal("a password hash is in the bundle")
	}
	target := openMigratedDBCov(t)
	if err := RestoreDump(ctx, target, dump); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := target.QueryRow(`SELECT count(*) FROM users WHERE suspended_at IS NOT NULL AND hashed_password='!'`).Scan(&n); err != nil || n != len(people) {
		t.Fatalf("suspended people = %d, want %d (%v)", n, len(people), err)
	}
	if err := target.QueryRow(`SELECT count(*) FROM pragma_foreign_key_check`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("broken links = %d (%v)", n, err)
	}

	// A bundle from an older release does not carry everybody.
	dump.Tables["users"] = slices.DeleteFunc(dump.Tables["users"], func(row map[string]any) bool { return rowString(row, "id") == "left" })
	target = openMigratedDBCov(t)
	err = RestoreDump(ctx, target, dump)
	if err == nil || !strings.Contains(err.Error(), "left (credentials.created_by") {
		t.Fatalf("restore without a person = %v", err)
	}
	if err := target.QueryRow(`SELECT count(*) FROM workspaces WHERE id=?`, ws).Scan(&n); err != nil || n != 0 {
		t.Fatalf("something was restored: %d %v", n, err)
	}
}
