package database

import (
	"database/sql"
	"fmt"
)

// storedSecret is what a credential holds, as the encrypted bytes.
type storedSecret struct {
	name, kind, value, refresh, legacyRefresh string
}

// compareSecrets adds to result every stored value that was changed since the
// snapshot while nothing proves that it is still the same account. Encrypting
// one value twice gives different bytes, so different bytes alone say only that
// something was written.
//
//   - The same bytes are the same secret.
//   - An OAuth connection with the same refresh token is the same connection; the
//     server only got a new access token for it. Connecting another account
//     leaves no record, so a new refresh token proves nothing.
//   - A login to a provider that a person replaces is recorded together with the
//     change. With the record complete since the snapshot, only the server
//     renewed it.
func compareSecrets(current, snapshot *sql.DB, result *SnapshotAccess) error {
	now, err := storedSecrets(current)
	if err != nil {
		return fmt.Errorf("current database: %w", err)
	}
	was, err := storedSecrets(snapshot)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	var events, oldEvents map[string]map[string]string
	for id, before := range was {
		is, ok := now[id]
		if !ok || (is.value == before.value && is.refresh == before.refresh && is.legacyRefresh == before.legacyRefresh) {
			continue
		}
		if before.refresh != "" && is.refresh == before.refresh {
			continue
		}
		if events == nil {
			if events, err = credentialEvents(current); err != nil {
				return fmt.Errorf("current database: %w", err)
			}
			if oldEvents, err = credentialEvents(snapshot); err != nil {
				return fmt.Errorf("snapshot: %w", err)
			}
		}
		complete, renewed, replaced := false, false, false
		for event, kind := range events[id] {
			if _, old := oldEvents[id][event]; old {
				// Records are dropped by age, so every later one is here as well.
				complete = true
				continue
			}
			renewed = renewed || kind == "REFRESH"
			replaced = replaced || kind == "ROTATE"
		}
		if replaced || (complete && renewed && before.kind == "PROVIDER_LOGIN" && is.kind == before.kind) {
			continue // a replacement by hand is already listed
		}
		result.Returns = append(result.Returns, fmt.Sprintf("secret of credential %q was changed, and nothing proves that the old one belongs to the same account", is.name))
	}
	return nil
}

func storedSecrets(db *sql.DB) (map[string]storedSecret, error) {
	columns, err := columnSet(db, "credentials")
	if err != nil || len(columns) == 0 {
		return nil, err
	}
	optional := func(name string) string {
		if columns[name] {
			return `COALESCE(` + name + `,'')`
		}
		return `''`
	}
	rows, err := db.Query(`SELECT CAST(id AS TEXT),name,type,COALESCE(encrypted_value,''),` + optional("oauth_refresh_token_enc") + `,` + optional("encrypted_refresh_token") + `
		FROM credentials WHERE deleted_at IS NULL AND status='ACTIVE'`) // nosemgrep: gosql-sqli — column names are constants
	if err != nil {
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	defer rows.Close()
	found := map[string]storedSecret{}
	for rows.Next() {
		var id string
		var secret storedSecret
		if err := rows.Scan(&id, &secret.name, &secret.kind, &secret.value, &secret.refresh, &secret.legacyRefresh); err != nil {
			return nil, fmt.Errorf("read credentials: %w", err)
		}
		found[id] = secret
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read credentials: %w", err)
	}
	return found, nil
}

// credentialEvents lists what was recorded, by credential and record.
func credentialEvents(db *sql.DB) (map[string]map[string]string, error) {
	columns, err := columnSet(db, "credential_audit")
	if err != nil || len(columns) == 0 {
		return map[string]map[string]string{}, err
	}
	rows, err := db.Query(`SELECT CAST(credential_id AS TEXT),CAST(id AS TEXT),event_type FROM credential_audit WHERE credential_id IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("read credential_audit: %w", err)
	}
	defer rows.Close()
	found := map[string]map[string]string{}
	for rows.Next() {
		var credential, id, kind string
		if err := rows.Scan(&credential, &id, &kind); err != nil {
			return nil, fmt.Errorf("read credential_audit: %w", err)
		}
		if found[credential] == nil {
			found[credential] = map[string]string{}
		}
		found[credential][id] = kind
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read credential_audit: %w", err)
	}
	return found, nil
}
