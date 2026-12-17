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
// pick the wrong one. New addresses are now stored trimmed with ASCII letters
// lower-cased, every lookup follows one rule (internal/emailidentity), and
// this index makes the database refuse a second spelling of an address
// already taken. SQLite's lower() folds ASCII only, as the Go side does.
//
// Existing rows are not rewritten: an address keeps the spelling it was
// stored with.
//
// An install that already holds accounts colliding by case cannot take the
// index. The migration does not pick a winner or fail the boot — either would
// be a decision about someone's account that only the operator can make. It
// records itself as applied and leaves the index off; EnsureUsersEmailNocaseIndex,
// which Migrate runs on every start, warns with the colliding account ids
// for as long as the index is missing and creates it on the first start
// after the operator has merged or renamed the accounts.
func migrationUsersEmailNocase(ctx context.Context, tx *sql.Tx, logger *slog.Logger) error {
	_, err := ensureUsersEmailNocaseIndex(ctx, tx, logger)
	return err
}

// EnsureUsersEmailNocaseIndex creates idx_users_email_nocase when it is
// missing and no two accounts share an address in different case, and logs
// a warning naming the colliding account ids when they do. Migrate calls it
// on every start, so an index skipped at upgrade is created as soon as the
// collisions are gone, and the operator is reminded until then. It reports
// whether the index exists afterwards. A database without a users table is
// left alone.
func EnsureUsersEmailNocaseIndex(ctx context.Context, db *sql.DB, logger *slog.Logger) (bool, error) {
	return ensureUsersEmailNocaseIndex(ctx, db, logger)
}

type emailIndexExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func ensureUsersEmailNocaseIndex(ctx context.Context, q emailIndexExecer, logger *slog.Logger) (bool, error) {
	var hasUsers, hasIndex bool
	if err := q.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'users'),
		EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = ?)`, usersEmailNocaseIndex).Scan(&hasUsers, &hasIndex); err != nil {
		return false, fmt.Errorf("probe %s: %w", usersEmailNocaseIndex, err)
	}
	if hasIndex || !hasUsers {
		return hasIndex, nil
	}
	collisions, err := usersEmailCaseCollisions(ctx, q)
	if err != nil {
		return false, err
	}
	if len(collisions) > 0 {
		if logger != nil {
			logger.Warn("users: some accounts share an email address that differs only in letter case; "+
				"the case-insensitive unique index is missing and sign-in to those addresses only works with the exact stored spelling. "+
				"Merge or rename these accounts; the index is created on the next start",
				"groups", len(collisions), "account_ids", strings.Join(collisions, " | "))
		}
		return false, nil
	}
	if _, err := q.ExecContext(ctx, usersEmailNocaseIndexSQL); err != nil {
		return false, fmt.Errorf("create %s: %w", usersEmailNocaseIndex, err)
	}
	return true, nil
}

// usersEmailNocaseIndexSQL creates the index.
const usersEmailNocaseIndexSQL = `CREATE UNIQUE INDEX IF NOT EXISTS ` + usersEmailNocaseIndex + ` ON users(lower(email))`

// usersEmailCaseCollisions returns one entry per address held by more than
// one account when compared by lower(email): the colliding account ids,
// comma-separated. Ids, not addresses, so the log names no one's mailbox.
func usersEmailCaseCollisions(ctx context.Context, q emailIndexExecer) ([]string, error) {
	rows, err := q.QueryContext(ctx, `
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
