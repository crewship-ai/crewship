package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/credprovider"
)

// credentialExpected holds the values an edit started from, in the form they
// are compared in. Only details anybody who can read the credential sees can
// be named; the secret value cannot.
type credentialExpected map[string]string

var errCredentialExpected = errors.New("expected takes the starting values of name, description, provider, tags, token_expires_at, username, scope and crew_ids, each only when the request changes it")

// takeCredentialExpected removes "expected" from a PATCH body and reads it.
func takeCredentialExpected(body map[string]any) (credentialExpected, error) {
	raw, ok := body["expected"]
	delete(body, "expected")
	if !ok || raw == nil {
		return nil, nil
	}
	fields, ok := raw.(map[string]any)
	if !ok {
		return nil, errCredentialExpected
	}
	expected := credentialExpected{}
	for field, value := range fields {
		from, ok := comparableCredentialField(field, value)
		if !ok {
			return nil, errCredentialExpected
		}
		expected[field] = from
	}
	return expected, nil
}

// writes returns what the update stores in each expected field. It takes the
// body as Update leaves it, because the request alone does not say: crew_ids
// and crew_id decide the scope, and a new login brings its own expiry. A field
// the update does not store is refused: ignoring it would promise a comparison
// that never happens. crewIDs is nil when the crews stay as they are.
func (e credentialExpected) writes(body map[string]any, crewIDs *[]string) (map[string]string, error) {
	out := make(map[string]string, len(e))
	for field := range e {
		value, stored := body[field]
		if field == "crew_ids" && crewIDs != nil {
			value, stored = *crewIDs, true
		}
		written, ok := comparableCredentialField(field, value)
		if !stored || !ok {
			return nil, errCredentialExpected
		}
		out[field] = written
	}
	return out, nil
}

// comparableCredentialField returns the form in which two values of a field are
// the same when storing them would be: NULL is an empty text, lists are sets.
func comparableCredentialField(field string, value any) (string, bool) {
	switch field {
	case "tags", "crew_ids":
		var items []string
		switch list := value.(type) {
		case nil:
		case []string:
			items = slices.Clone(list)
		case []any:
			for _, item := range list {
				s, ok := item.(string)
				if !ok {
					return "", false
				}
				items = append(items, s)
			}
		default:
			return "", false
		}
		if field == "tags" {
			items = distinctTags(items)
		}
		slices.Sort(items)
		// JSON, not a joined text: a tag may contain any separator.
		set, err := json.Marshal(append([]string{}, slices.Compact(items)...))
		return string(set), err == nil
	case "name", "description", "provider", "username", "scope", "token_expires_at":
		text, ok := value.(string)
		if !ok && value != nil {
			return "", false
		}
		switch field {
		case "provider":
			text = credprovider.Canonical(text)
		case "scope":
			if text == "" {
				text = "WORKSPACE"
			}
		case "token_expires_at":
			if at, err := time.Parse(time.RFC3339, text); err == nil {
				text = at.UTC().Format(time.RFC3339)
			}
		}
		return text, true
	}
	return "", false
}

// changedElsewhere compares the starting values with the stored ones inside the
// write transaction and returns only the fields that differ. A field that
// already holds what the request stores is not a conflict: that is a repeat of
// a write whose answer was lost. sql.ErrNoRows means the caller may not read
// this credential, so nothing about it can be told.
func (e credentialExpected) changedElsewhere(ctx context.Context, tx *sql.Tx, credID, workspaceID, role string, user *AuthUser, writes map[string]string) (map[string]any, error) {
	visible, visibleArgs := credentialVisibilityFilter(role, user)
	var name, provider string
	var description, tags, expires, username, scope sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT c.name, c.description, COALESCE(c.provider, ''), c.tags, c.token_expires_at, c.username, c.scope
		FROM credentials c
		WHERE c.id = ? AND c.workspace_id = ? AND c.deleted_at IS NULL `+visible,
		append([]any{credID, workspaceID}, visibleArgs...)...,
	).Scan(&name, &description, &provider, &tags, &expires, &username, &scope); err != nil {
		return nil, err
	}
	stored := map[string]any{
		"name": name, "description": description.String, "provider": provider, "tags": parseTags(tags),
		"token_expires_at": nil, "username": username.String, "scope": scope.String,
	}
	if expires.Valid {
		stored["token_expires_at"] = expires.String
	}
	if _, ok := e["crew_ids"]; ok {
		ids, err := credentialCrewIDsTx(ctx, tx, credID)
		if err != nil {
			return nil, err
		}
		stored["crew_ids"] = ids
	}
	current := map[string]any{}
	for field, from := range e {
		now, _ := comparableCredentialField(field, stored[field])
		// A date picker knows only the day, and takes it from the stored text:
		// with an offset that can be another day than in UTC.
		if field == "token_expires_at" && len(from) == len(time.DateOnly) && strings.HasPrefix(expires.String, from) {
			continue
		}
		if now != from && now != writes[field] {
			current[field] = stored[field]
		}
	}
	return current, nil
}

func credentialCrewIDsTx(ctx context.Context, tx *sql.Tx, credID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT crew_id FROM credential_crews WHERE credential_id = ? ORDER BY created_at`, credID)
	if err != nil {
		return nil, fmt.Errorf("read credential crews: %w", err)
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read credential crews: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
