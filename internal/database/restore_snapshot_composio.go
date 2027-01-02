package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The upgrade switched every Composio connection off and set aside stored keys
// that may be copies of a server's key. The older version does not know a key
// that is set aside: it looks at the status only when it delivers a value, and
// shows, tests and replaces any value that is not deleted. The restored copy
// therefore has the connections off as well, and these keys deleted, as the
// older version deletes them itself. The snapshot keeps every value.

const composioOffColumn = "composio_off"

// composioOff is what the upgrade changed, by row id (workspace id for the
// settings). It holds no key.
type composioOff struct {
	ServerKey   bool     `json:"server_key,omitempty"` // COMPOSIO_API_KEY was set for the upgrade
	Bindings    []string `json:"bindings,omitempty"`
	Servers     []string `json:"servers,omitempty"`
	Credentials []string `json:"credentials,omitempty"`
	Defaults    []string `json:"defaults,omitempty"` // had a default connector
	Shared      []string `json:"shared,omitempty"`   // settings whose key is not known to be the workspace's own
}

// SnapshotComposio says what the older version has to do without.
type SnapshotComposio struct {
	Before    bool `json:"-"`          // the snapshot is from before workspaces had only their own keys
	ServerKey bool `json:"server_key"` // the server had a key for all workspaces
	Apps      int  `json:"apps_off"`
	Keys      int  `json:"keys_left_out"`
}

// Shared says whether the older version could reach an account with a key that
// was not the workspace's own.
func (c SnapshotComposio) Shared() bool { return c.ServerKey || c.Apps > 0 || c.Keys > 0 }

func (c *composioOff) summary() SnapshotComposio {
	return SnapshotComposio{Before: true, ServerKey: c.ServerKey, Apps: len(c.Bindings), Keys: len(c.Credentials) + len(c.Shared)}
}

// readComposioOff returns what the upgrade changed when the snapshot is the one
// from before it, and before says whether the snapshot is older than the change.
// Whatever is on again since, or does not add up, is an error.
func readComposioOff(current, snapshot *sql.DB, snapshotPath string) (off *composioOff, before bool, err error) {
	for _, side := range []struct {
		db   *sql.DB
		want bool
	}{{current, true}, {snapshot, false}} {
		var ran bool
		if err := side.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM _migrations WHERE version=?)`, composioOwnKeysVersion).Scan(&ran); err != nil {
			return nil, false, err
		}
		if ran != side.want {
			return nil, false, nil
		}
	}
	records, err := recordedInUpgrades[composioOff](current, composioOffColumn)
	if err != nil || len(records) == 0 {
		return nil, true, err // without a record the comparison decides alone
	}
	if len(records) != 1 {
		return nil, true, fmt.Errorf("%d upgrades have a record of Composio connections, not one", len(records))
	}
	for id, record := range records {
		if !record.summary().Shared() && len(record.Defaults) == 0 {
			return nil, true, nil
		}
		state, err := boundUpgrade(current, snapshotPath, id)
		if err != nil {
			return nil, true, fmt.Errorf("the upgrade switched Composio connections off: %w", err)
		}
		if state != attemptDone {
			return nil, true, errors.New("the upgrade switched Composio connections off and did not finish. Start the newer version, let it finish the upgrade, stop it and run this again")
		}
		off = &record
	}
	for _, check := range []struct {
		what, inSnapshot, onNow string
		ids                     []string
	}{
		{"connected app", `SELECT b.id FROM agent_mcp_bindings b JOIN workspace_mcp_servers s ON s.id=b.mcp_server_id WHERE ` + composioRouteServerSQL,
			`SELECT id FROM agent_mcp_bindings WHERE enabled<>0 OR credential_id IS NOT NULL`, off.Bindings},
		{"app server", `SELECT s.id FROM workspace_mcp_servers s WHERE ` + composioRouteServerSQL,
			`SELECT id FROM workspace_mcp_servers WHERE enabled<>0 AND deleted_at IS NULL`, off.Servers},
		{"stored key", ``, `SELECT id FROM credentials WHERE status<>'REVOKED' AND deleted_at IS NULL`, off.Credentials},
		{"default connector", `SELECT workspace_id FROM composio_settings WHERE default_user_id IS NOT NULL OR default_mcp_server_id IS NOT NULL`,
			`SELECT workspace_id FROM composio_settings WHERE default_user_id IS NOT NULL OR default_mcp_server_id IS NOT NULL`, off.Defaults},
		{"key", `SELECT workspace_id FROM composio_settings WHERE label IS NULL`, `SELECT workspace_id FROM composio_settings WHERE label IS NOT NULL`, off.Shared},
	} {
		on, err := chatIDs(current, check.onNow)
		if err != nil {
			return nil, true, err
		}
		if again := common(check.ids, on); len(again) > 0 {
			return nil, true, fmt.Errorf("%d %s(s) that the upgrade switched off for Composio were set up again since: %s. Going back would replace that with what the snapshot has", len(again), check.what, strings.Join(again, ", "))
		}
		if check.inSnapshot == "" {
			continue
		}
		had, err := chatIDs(snapshot, check.inSnapshot)
		if err != nil {
			return nil, true, err
		}
		if len(common(check.ids, had)) != len(had) {
			return nil, true, fmt.Errorf("the snapshot has %d %s(s) of Composio and the record of the upgrade names %d of them", len(had), check.what, len(common(check.ids, had)))
		}
	}
	return off, true, nil
}

func common(a, b []string) (both []string) {
	for _, id := range a {
		if slices.Contains(b, id) {
			both = append(both, id)
		}
	}
	return both
}

// applyTo switches the same rows off in a copy of the snapshot. Every one of
// them has to be there.
func (c *composioOff) applyTo(path string) error {
	db, err := sql.Open("sqlite", path+"?_pragma=secure_delete(1)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const these = ` IN (SELECT value FROM json_each(?1))`
	for _, step := range []struct {
		ids   []string
		query string
		any   bool // the rows it changes need not be one for each id
	}{
		{c.Bindings, `UPDATE agent_mcp_bindings SET enabled=0,credential_id=NULL,credential_approved_by=NULL WHERE id` + these, false},
		{c.Servers, `UPDATE workspace_mcp_servers SET enabled=0 WHERE id` + these, false},
		{c.Defaults, `UPDATE composio_settings SET default_user_id=NULL,default_mcp_server_id=NULL WHERE workspace_id` + these, false},
		{c.Shared, `DELETE FROM composio_settings WHERE workspace_id` + these, false},
		{c.Credentials, `UPDATE credential_rotations SET status='CANCELLED',old_value='' WHERE credential_id` + these, true}, // it can hold the value from before
		{c.Credentials, `UPDATE credentials SET status='REVOKED',encrypted_value='',deleted_at=COALESCE(deleted_at,strftime('%Y-%m-%dT%H:%M:%SZ','now')) WHERE id` + these, false},
	} {
		if len(step.ids) == 0 {
			continue
		}
		ids, err := json.Marshal(step.ids)
		if err != nil {
			return err
		}
		done, err := tx.Exec(step.query, string(ids))
		if err != nil {
			return fmt.Errorf("keep Composio connections off: %w", err)
		}
		if n, err := done.RowsAffected(); err != nil || !step.any && n != int64(len(step.ids)) {
			return errors.Join(err, fmt.Errorf("keep Composio connections off: %d rows changed, not %d", n, len(step.ids)))
		}
	}
	return errors.Join(tx.Commit(), db.Close())
}
