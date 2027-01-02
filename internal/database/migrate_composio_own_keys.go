package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// composioOwnKeysVersion is a Go migration, so its restore replay is listed by
// this name in restoreReplays.
const composioOwnKeysVersion = 20261227183937

// composioManagedKey is the credential the Composio routes store a workspace's
// key under for its agents (composioManagedKeyName in internal/api).
const composioManagedKey = "composio-managed-key"

// ComposioKeyOriginUnknown is the last_error of a credential the migration
// suspended (status REVOKED). While it stands the value is not delivered and
// not revealed; entering the value again ends it.
const ComposioKeyOriginUnknown = "Crewship can't tell who entered this key. Enter it again to use it."

// migrationComposioOwnKeys leaves each workspace only the Composio key known to
// be its own and switches every Composio connection off. Earlier versions also
// used the server's key for every workspace, stored copies of it, and fell back
// to it when the workspace's key could not be read, so a connection does not say
// whose account it reaches.
//
//   - The key: saving one writes composio_settings.label in the same statement
//     (empty when none was given); the default connector, the only other writer,
//     leaves it NULL. So a label says a person saved the current key. A key known
//     to be the server's is not used, whoever saved it.
//   - Connections stay listed, switched off and without a key. Saving a key does
//     not bring them back; a manager connects each of them again. The default
//     connector is cleared.
//   - Stored keys of unclear origin are suspended. No value is erased: nothing in
//     the database proves that Crewship, and not a person, stored it.
func migrationComposioOwnKeys(ctx context.Context, tx *sql.Tx, logger *slog.Logger) error {
	ids, err := queryStrings(ctx, tx, `SELECT id FROM workspaces`)
	if err != nil {
		return fmt.Errorf("composio own keys: %w", err)
	}
	changed, err := suspendComposio(ctx, tx, RestoreReplayScope{WorkspaceIDs: ids}, logger)
	if err != nil {
		return err
	}
	if err := recordInUpgrade(ctx, tx, composioOffColumn, changed); err != nil {
		return fmt.Errorf("composio own keys: record: %w", err)
	}
	return nil
}

// replayComposioOwnKeys does the same for the rows a restore inserted from a
// bundle made before the migration. Rows the target had stay as they are.
func replayComposioOwnKeys(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope) error {
	if scope.Inserted == nil {
		scope.Inserted = map[string][]int64{}
	}
	_, err := suspendComposio(ctx, tx, scope, slog.Default())
	return err
}

func queryStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// composioPlan is what the migration found, by row id (workspace id for the
// settings).
type composioPlan struct {
	workspaces []string          // every settings row in scope
	defaults   []string          // those that had a default connector
	notOwn     []string          // settings whose key is not known to be the workspace's own
	own        map[string]string // the workspace's own key, by workspace
	copies     []string          // legacy copies proven before the binding is disconnected
	retire     []string          // disconnected server copies that must release the reserved name
	suspend    []string          // credentials of unclear origin
}

func suspendComposio(ctx context.Context, tx *sql.Tx, scope RestoreReplayScope, logger *slog.Logger) (composioOff, error) {
	off := composioOff{ServerKey: strings.TrimSpace(os.Getenv("COMPOSIO_API_KEY")) != ""}
	workspaces, ok, err := workspaceScopeJSON(scope.WorkspaceIDs)
	if err != nil || !ok {
		return off, err
	}
	inserted := func(table string) (string, error) {
		if scope.Inserted == nil {
			return "", nil // the whole workspace
		}
		raw, err := json.Marshal(append([]int64{}, scope.Inserted[table]...))
		return string(raw), err
	}
	p := &composioPlan{own: map[string]string{}}
	known, err := p.readSettings(ctx, tx, workspaces, inserted)
	if err != nil {
		return off, fmt.Errorf("composio own keys: read settings: %w", err)
	}
	if err := p.readCredentials(ctx, tx, workspaces, inserted, known); err != nil {
		return off, fmt.Errorf("composio own keys: read credentials: %w", err)
	}
	bindings, servers, err := composioConnections(ctx, tx, workspaces, inserted, p.suspend)
	if err != nil {
		return off, fmt.Errorf("composio own keys: read connections: %w", err)
	}
	for _, step := range []struct {
		ids        []string
		statements []string
	}{
		// Preserve the credential ID before clearing the old binding. An
		// ordinary credential with this name is never proof of ownership.
		{p.copies, []string{`INSERT INTO credential_audit (id,credential_id,workspace_id,event_type,metadata_json)
         SELECT 'ca' || lower(hex(randomblob(12))), id,workspace_id,'COMPOSIO_COPY','{}'
           FROM credentials WHERE id`}},
		{p.workspaces, []string{`UPDATE composio_settings SET default_user_id = NULL, default_mcp_server_id = NULL WHERE workspace_id`}},
		// Without a label the API takes the key for no key at all.
		{p.notOwn, []string{`UPDATE composio_settings SET label = NULL WHERE workspace_id`}},
		{bindings, []string{`UPDATE agent_mcp_bindings SET enabled = 0, credential_id = NULL, credential_approved_by = NULL WHERE id`}},
		{servers, []string{`UPDATE workspace_mcp_servers SET enabled = 0 WHERE id`}},
		{p.retire, []string{`UPDATE credentials SET name = name || ' [retired:' || id || ']'
            WHERE name = '` + composioManagedKey + `' AND id`}},
		{p.suspend, []string{
			`INSERT INTO credential_audit (id, credential_id, workspace_id, event_type, metadata_json, occurred_at)
				SELECT 'ca' || lower(hex(randomblob(12))), id, workspace_id, 'REVOKE', '{"reason":"composio_key_origin_unknown"}',
				       strftime('%Y-%m-%dT%H:%M:%fZ', 'now') FROM credentials WHERE id`,
			`UPDATE credentials SET status = 'REVOKED', last_error = '` + strings.ReplaceAll(ComposioKeyOriginUnknown, `'`, `''`) + `',
				updated_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now') WHERE id`,
		}},
	} {
		if err := execComposio(ctx, tx, step.ids, step.statements...); err != nil {
			return off, fmt.Errorf("composio own keys: %w", err)
		}
	}
	off.Bindings, off.Servers, off.Credentials, off.Defaults = bindings, servers, p.suspend, p.defaults
	if off.Shared, err = queryStrings(ctx, tx, `SELECT workspace_id FROM composio_settings
		WHERE label IS NULL AND workspace_id IN (SELECT value FROM json_each(?1)) ORDER BY workspace_id`, workspaces); err != nil {
		return off, fmt.Errorf("composio own keys: %w", err)
	}
	if logger != nil && len(bindings)+len(p.suspend)+len(p.notOwn) > 0 {
		logger.Warn("Composio: connected apps are off until a workspace manager connects them again with the workspace's own key",
			"connections", len(bindings), "credentials_suspended", len(p.suspend))
	}
	return off, nil
}

// readSettings fills the settings part of the plan and returns the values known
// to be a server's key: the one set now and every copy the default connector
// stored. A key set only in config.yaml is not seen here; the API compares it.
//
// A restored key does not become the workspace's own while the target already
// has Composio connections: they were made with, or without, another key.
func (p *composioPlan) readSettings(ctx context.Context, tx *sql.Tx, workspaces string, inserted func(string) (string, error)) (map[string]bool, error) {
	known := map[string]bool{}
	if key := strings.TrimSpace(os.Getenv("COMPOSIO_API_KEY")); key != "" {
		known[key] = true
	}
	only, err := inserted("composio_settings")
	if err != nil {
		return nil, err
	}
	bindings, err := inserted("agent_mcp_bindings")
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT c.workspace_id, c.encrypted_api_key, c.label IS NOT NULL,
		       c.default_user_id IS NOT NULL OR c.default_mcp_server_id IS NOT NULL,
		       c.workspace_id IN (SELECT value FROM json_each(?1))
		       AND (?2 = '' OR c.rowid IN (SELECT value FROM json_each(CASE ?2 WHEN '' THEN '[]' ELSE ?2 END))),
		       ?3 <> '' AND EXISTS (SELECT 1 FROM agent_mcp_bindings b JOIN workspace_mcp_servers s ON s.id = b.mcp_server_id
		                             WHERE s.workspace_id = c.workspace_id AND `+composioRouteServerSQL+`
		                               AND b.rowid NOT IN (SELECT value FROM json_each(CASE ?3 WHEN '' THEN '[]' ELSE ?3 END)))
		  FROM composio_settings c`, workspaces, only, bindings)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ws, enc string
		var labelled, byDefault, inScope, connectedHere bool
		if err := rows.Scan(&ws, &enc, &labelled, &byDefault, &inScope, &connectedHere); err != nil {
			return nil, err
		}
		key := composioPlain(enc)
		if !labelled && key != "" {
			known[key] = true
		}
		if !inScope {
			continue
		}
		p.workspaces = append(p.workspaces, ws)
		if byDefault {
			p.defaults = append(p.defaults, ws)
		}
		switch {
		case connectedHere:
			p.notOwn = append(p.notOwn, ws)
		case labelled && key != "":
			p.own[ws] = key
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for ws, key := range p.own {
		if known[key] {
			p.notOwn = append(p.notOwn, ws)
			delete(p.own, ws)
		}
	}
	return known, nil
}

func composioPlain(enc string) string {
	if enc == "" {
		return ""
	}
	key, err := encryption.Decrypt(enc)
	if err != nil {
		return ""
	}
	return key
}

// composioRouteServerSQL marks a server row s as made by the Composio routes for
// one agent.
const composioRouteServerSQL = `s.icon = 'composio' AND s.name LIKE 'composio-%'`

// composioTypedSQL marks a credential c that still holds what a person entered.
// Connecting an app wrote the key in use, often the server's, over a credential
// with the reserved name and left its CREATED event. Any later change of such a
// row therefore makes its value unclear.
const composioTypedSQL = `EXISTS (SELECT 1 FROM credential_audit l WHERE l.credential_id = c.id AND l.event_type = 'CREATED')
	AND (c.name <> '` + composioManagedKey + `' AND c.name NOT LIKE '` + composioManagedKey + ` [retired:%'
	     OR c.updated_at IS c.created_at AND NOT EXISTS (SELECT 1 FROM agent_mcp_bindings b JOIN workspace_mcp_servers s ON s.id = b.mcp_server_id
	                                                      WHERE b.credential_id = c.id AND ` + composioRouteServerSQL + `))`

// readCredentials lists the stored keys to suspend: any that may be a copy of a
// server's key. One that holds the workspace's own key stays, and so does one a
// person entered, unless it is known to be a server's key.
func (p *composioPlan) readCredentials(ctx context.Context, tx *sql.Tx, workspaces string, inserted func(string) (string, error), known map[string]bool) error {
	only, err := inserted("credentials")
	if err != nil {
		return err
	}
	settings, err := inserted("composio_settings")
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT c.id, c.workspace_id, c.encrypted_value,
		       c.name = '`+composioManagedKey+`' OR c.name LIKE '`+composioManagedKey+` [retired:%',
		       EXISTS (SELECT 1 FROM agent_mcp_bindings b JOIN workspace_mcp_servers s ON s.id = b.mcp_server_id
		                WHERE b.credential_id = c.id AND `+composioRouteServerSQL+`),
		       EXISTS (SELECT 1 FROM credential_audit a WHERE a.credential_id = c.id AND a.event_type = 'CREATED'),
		       `+composioTypedSQL+`,
               EXISTS (SELECT 1 FROM agent_mcp_bindings b JOIN workspace_mcp_servers s ON s.id=b.mcp_server_id
                        WHERE b.credential_id=c.id AND b.mcp_server_scope='workspace'
                          AND s.workspace_id=c.workspace_id AND s.icon='composio'
                          AND (s.name='composio-' || b.agent_id OR instr(s.name,'composio-' || b.agent_id || '-')=1)
                          AND b.cred_type='api_key' AND b.cred_header='x-api-key')
               OR EXISTS (SELECT 1 FROM composio_settings cs WHERE cs.workspace_id=c.workspace_id
                          AND cs.default_user_id<>'' AND cs.default_mcp_server_id<>''
                          AND (?3='' OR cs.rowid IN (SELECT value FROM json_each(CASE ?3 WHEN '' THEN '[]' ELSE ?3 END)))),
               c.scope='WORKSPACE' AND c.deleted_at IS NULL AND c.name='`+composioManagedKey+`'
                 AND NOT EXISTS (SELECT 1 FROM agent_credentials WHERE credential_id=c.id)
                 AND NOT EXISTS (SELECT 1 FROM credential_crews WHERE credential_id=c.id)
                 AND NOT EXISTS (SELECT 1 FROM credential_bindings WHERE credential_id=c.id)
                 AND NOT EXISTS (SELECT 1 FROM keeper_governance_settings WHERE gov_model_credential_id=c.id),
               NOT EXISTS (SELECT 1 FROM agent_mcp_bindings WHERE credential_id=c.id)
		  FROM credentials c
		 WHERE c.workspace_id IN (SELECT value FROM json_each(?1)) AND c.encrypted_value <> ''
		   AND c.type = 'API_KEY' AND c.provider = 'CUSTOM'
		   AND (?2 = '' OR c.rowid IN (SELECT value FROM json_each(CASE ?2 WHEN '' THEN '[]' ELSE ?2 END)))`, workspaces, only, settings)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, ws, enc string
		var managed, connected, entered, typed, linked, exclusive, unused bool
		if err := rows.Scan(&id, &ws, &enc, &managed, &connected, &entered, &typed, &linked, &exclusive, &unused); err != nil {
			return err
		}
		key := composioPlain(enc)
		// rc.5 left an unassigned copy after the last app was removed.
		// Only a matching workspace key can identify that orphan.
		switch {
		case key != "" && key == p.own[ws]:
			if exclusive && !entered && (linked || unused) {
				p.copies = append(p.copies, id)
			}
		case known[key] || (!typed && (managed || connected)):
			if exclusive && !entered && (linked || unused) {
				p.retire = append(p.retire, id)
			}
			p.suspend = append(p.suspend, id)
		}
	}
	return rows.Err()
}

// composioConnections lists the bindings and server rows to switch off: all that
// the Composio routes made, and any other binding that uses a suspended key.
func composioConnections(ctx context.Context, tx *sql.Tx, workspaces string, inserted func(string) (string, error), suspended []string) (bindings, servers []string, err error) {
	only, err := inserted("agent_mcp_bindings")
	if err != nil {
		return nil, nil, err
	}
	onlyServers, err := inserted("workspace_mcp_servers")
	if err != nil {
		return nil, nil, err
	}
	keys, err := json.Marshal(append([]string{}, suspended...))
	if err != nil {
		return nil, nil, err
	}
	bindings, err = queryStrings(ctx, tx, `
		SELECT b.id FROM agent_mcp_bindings b JOIN agents a ON a.id = b.agent_id
		  LEFT JOIN workspace_mcp_servers s ON s.id = b.mcp_server_id
		 WHERE a.workspace_id IN (SELECT value FROM json_each(?1))
		   AND (?2 = '' OR b.rowid IN (SELECT value FROM json_each(CASE ?2 WHEN '' THEN '[]' ELSE ?2 END)))
		   AND ((`+composioRouteServerSQL+`) OR b.credential_id IN (SELECT value FROM json_each(?3)))`, workspaces, only, string(keys))
	if err != nil {
		return nil, nil, err
	}
	servers, err = queryStrings(ctx, tx, `
		SELECT s.id FROM workspace_mcp_servers s
		 WHERE `+composioRouteServerSQL+` AND s.workspace_id IN (SELECT value FROM json_each(?1))
		   AND (?2 = '' OR s.rowid IN (SELECT value FROM json_each(CASE ?2 WHEN '' THEN '[]' ELSE ?2 END)))`, workspaces, onlyServers)
	return bindings, servers, err
}

func execComposio(ctx context.Context, tx *sql.Tx, ids []string, statements ...string) error {
	if len(ids) == 0 {
		return nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	for _, stmt := range statements {
		if _, err := tx.ExecContext(ctx, stmt+` IN (SELECT value FROM json_each(?1))`, string(raw)); err != nil {
			return err
		}
	}
	return nil
}
