package database

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
)

// usersEmailNocaseIndex is the unique index that makes an account address
// unique without regard to letter case. Its name is matched by the API's
// duplicate-address check (internal/api isDuplicateEmailErr).
const usersEmailNocaseIndex = "idx_users_email_nocase"

// migrationUsersEmailNocase makes users.email unique on lower(email).
//
// users.email was UNIQUE by exact text, while several places matched an
// address without regard to case (the instance owner from
// CREWSHIP_OWNER_EMAIL, invitations, the break-glass add-admin). Two accounts
// whose addresses differed only in case could exist, and those matches could
// pick the wrong one. From this migration on the API stores addresses
// trimmed and lower-cased and looks them up by lower(email); this index makes
// the database refuse a second spelling of an address already taken.
//
// Existing rows are not rewritten: an address keeps the spelling it was
// stored with, and every lookup compares lower(email).
//
// An install that already holds accounts colliding by case cannot take the
// index. The migration does not pick a winner or fail the boot — either would
// be a decision about someone's account that only the operator can make. It
// logs every colliding group by account id and leaves the index off; the API
// still refuses new collisions (it checks lower(email) before creating an
// account) and treats an ambiguous CREWSHIP_OWNER_EMAIL as naming nobody.
// Once the operator has merged or renamed the accounts, the index can be
// created by hand with the statement in usersEmailNocaseIndexSQL.
func migrationUsersEmailNocase(ctx context.Context, tx *sql.Tx, logger *slog.Logger) error {
	collisions, err := usersEmailCaseCollisions(ctx, tx)
	if err != nil {
		return err
	}
	if len(collisions) > 0 {
		if logger != nil {
			logger.Warn("users: some accounts share an email address that differs only in letter case; "+
				"the case-insensitive unique index was NOT created. Merge or rename these accounts, then run: "+
				usersEmailNocaseIndexSQL,
				"groups", len(collisions), "account_ids", strings.Join(collisions, " | "))
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, usersEmailNocaseIndexSQL); err != nil {
		return fmt.Errorf("create %s: %w", usersEmailNocaseIndex, err)
	}
	return nil
}

// usersEmailNocaseIndexSQL creates the index; shared with the warning above
// so the operator's remedy is the exact statement the migration runs.
const usersEmailNocaseIndexSQL = `CREATE UNIQUE INDEX IF NOT EXISTS ` + usersEmailNocaseIndex + ` ON users(lower(email))`

// usersEmailCaseCollisions returns one entry per address held by more than
// one account when compared by lower(email): the colliding account ids,
// comma-separated. Ids, not addresses, so the log names no one's mailbox.
func usersEmailCaseCollisions(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT group_concat(id, ',') FROM users
		GROUP BY lower(email) HAVING COUNT(*) > 1
		ORDER BY lower(email)`)
	if err != nil {
		return nil, fmt.Errorf("find email case collisions: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ids string
		if err := rows.Scan(&ids); err != nil {
			return nil, fmt.Errorf("scan email case collision: %w", err)
		}
		out = append(out, ids)
	}
	return out, rows.Err()
}
