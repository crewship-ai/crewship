package backup

import (
	"context"
	"database/sql"
	"errors"
)

// hasUsers is false for a test's bare database.
func hasUsers(ctx context.Context, db *sql.DB) (yes bool) {
	_ = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='users')`).Scan(&yes)
	return yes
}

// RestoreConfirmed restores the way an instance administrator does who reads
// the list of people and confirms it. Tests about something else use it.
func RestoreConfirmed(ctx context.Context, db *sql.DB, opts RestoreOptions) (*RestoreResult, error) {
	opts.InstanceAdmin = true
	// Whoever restores is signed in, so their account is here already.
	if db != nil && opts.Actor.UserID != "" && opts.Actor.Email != "" && hasUsers(ctx, db) {
		if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email) SELECT ?1,?2 WHERE NOT EXISTS(SELECT 1 FROM users WHERE id=?1 OR lower(email)=lower(?2))`, opts.Actor.UserID, opts.Actor.Email); err != nil {
			return nil, err
		}
	}
	result, err := RestoreBackup(ctx, db, opts)
	if errors.Is(err, ErrRestorePostponed) {
		// The way this test restores is refused for now. Its code stays, and so
		// do its tests; restore_postponed_test.go proves the refusals.
		opts.postponed = true
		result, err = RestoreBackup(ctx, db, opts)
	}
	var unconfirmed *PeopleUnconfirmedError
	if errors.As(err, &unconfirmed) {
		opts.ConfirmPeople = unconfirmed.Code
		return RestoreBackup(ctx, db, opts)
	}
	return result, err
}
