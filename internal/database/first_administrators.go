package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/emailidentity"
)

// The first instance administrators are chosen once: while nobody is named, the
// server names the owners of the oldest workspace the first time it is asked
// (internal/api/instance_admin.go). The upgrade that suspends accounts comes
// before that question, so it settles here who may still be chosen.

const (
	// FirstAdministratorsChosen marks in app_settings that nobody is chosen any more.
	FirstAdministratorsChosen = "instance.admin_bootstrapped"
	// FirstAdministratorsLimit holds the ids of the only people who may still be
	// chosen and of their workspace. It goes away with the choice.
	FirstAdministratorsLimit = "instance.admin_candidates"

	// NameAdministratorCommand makes an account an instance administrator on the
	// server itself. It does not lift a suspension.
	NameAdministratorCommand = "crewship admin instance add-admin <email> --local"
)

const oldestWorkspace = `SELECT id FROM workspaces WHERE deleted_at IS NULL ORDER BY created_at,id LIMIT 1`

// firstAdministrators are the active owners of the oldest workspace. With a
// limit they are the people in it who are still active owners of that workspace.
const firstAdministrators = `SELECT m.user_id FROM workspace_members m JOIN users u ON u.id=m.user_id
	JOIN workspaces w ON w.id=m.workspace_id AND w.deleted_at IS NULL
	LEFT JOIN app_settings s ON s.key='` + FirstAdministratorsLimit + `'
	WHERE m.role='OWNER' AND u.suspended_at IS NULL AND CASE WHEN s.key IS NULL THEN m.workspace_id=(` + oldestWorkspace + `)
		ELSE m.workspace_id=json_extract(s.value,'$.workspace_id') AND m.user_id IN (SELECT value FROM json_each(s.value,'$.user_ids')) END
	ORDER BY m.user_id`

type administratorsLimit struct {
	WorkspaceID string   `json:"workspace_id"`
	UserIDs     []string `json:"user_ids"`
}

// FirstAdministrators returns who would be chosen now, as long as nobody is
// named and no owner is configured. Limited says that an upgrade settled who
// may be chosen: if nobody of them is left, nobody else is chosen either.
func FirstAdministrators(ctx context.Context, q rowQuerier) (ids []string, limited bool, err error) {
	if err := eachPair(ctx, q, `SELECT key,'' FROM app_settings WHERE key='`+FirstAdministratorsLimit+`'`, func(string, string) { limited = true }); err != nil {
		return nil, false, err
	}
	err = eachPair(ctx, q, `SELECT user_id,'' FROM (`+firstAdministrators+`)`, func(id, _ string) { ids = append(ids, id) })
	return ids, limited, err
}

// CloseFirstAdministrators ends the choice in the transaction of the caller.
func CloseFirstAdministrators(ctx context.Context, tx *sql.Tx, how string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM app_settings WHERE key=?`, FirstAdministratorsLimit); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO app_settings(key,value,updated_at) VALUES(?,?,?)`, FirstAdministratorsChosen, how, time.Now().UTC().Format(time.RFC3339))
	return err
}

// firstChoice is what becomes of the choice once some accounts are suspended.
type firstChoice struct {
	closed    bool // already before
	named     bool // somebody has the role, also a suspended account
	workspace string
	left      []string // who may still be chosen
}

// ended says that nobody is chosen any more.
func (c firstChoice) ended() bool {
	return c.closed || c.named || c.workspace != "" && len(c.left) == 0
}

func readFirstChoice(ctx context.Context, q rowQuerier, suspend map[string]bool) (c firstChoice, err error) {
	for _, step := range []struct {
		query string
		found func(string, string)
	}{
		{`SELECT key,'' FROM app_settings WHERE key='` + FirstAdministratorsChosen + `'`, func(string, string) { c.closed = true }},
		{`SELECT id,'' FROM users WHERE instance_role='ADMIN' LIMIT 1`, func(string, string) { c.named = true }},
		{`SELECT id,'' FROM (` + oldestWorkspace + `)`, func(id, _ string) { c.workspace = id }},
	} {
		if err := eachPair(ctx, q, step.query, step.found); err != nil {
			return c, fmt.Errorf("read the choice of instance administrators: %w", err)
		}
	}
	ids, _, err := FirstAdministrators(ctx, q)
	if err != nil {
		return c, fmt.Errorf("read the choice of instance administrators: %w", err)
	}
	for _, id := range ids {
		if !suspend[id] {
			c.left = append(c.left, id)
		}
	}
	return c, nil
}

// settleFirstAdministrators runs before the accounts are suspended, in the same
// transaction. A named administrator stays the only one, also suspended. If
// nobody is named, only today's owners can be chosen, without the suspended
// ones: renewing access gives back an account and no role. Nobody gets the role
// here, because whoever runs a migration may not know CREWSHIP_OWNER_EMAIL of
// the server. The server chooses, checks each person again and records it.
func settleFirstAdministrators(ctx context.Context, tx *sql.Tx, suspend map[string]bool) error {
	c, err := readFirstChoice(ctx, tx, suspend)
	if err != nil || c.closed {
		return err
	}
	if c.named {
		return CloseFirstAdministrators(ctx, tx, "already named")
	}
	if c.workspace == "" {
		return nil // the owner of the first workspace will be chosen
	}
	if len(c.left) == 0 {
		return CloseFirstAdministrators(ctx, tx, "nobody left after the upgrade")
	}
	limit, err := json.Marshal(administratorsLimit{WorkspaceID: c.workspace, UserIDs: c.left})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO app_settings(key,value,updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, FirstAdministratorsLimit, string(limit), time.Now().UTC().Format(time.RFC3339))
	return err
}

// ConfiguredInstanceOwner resolves one account using the server's address rule.
// Even an unmatched or ambiguous address disables the workspace owner fallback.
func ConfiguredInstanceOwner(ctx context.Context, q emailidentity.Querier) (id string, configured bool, err error) {
	address := strings.TrimSpace(os.Getenv("CREWSHIP_OWNER_EMAIL"))
	if address == "" {
		return "", false, nil
	}
	id, _, err = emailidentity.LookupID(ctx, q, address)
	return id, true, err
}
