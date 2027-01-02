package api

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
)

// Restore fixtures that exercise the contents of encrypted bundles use a
// fresh recipient. Passphrase tests still exercise the full password KDF.
func newRestoreIdentity(t *testing.T) *age.HybridIdentity {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func restoreFixtureKeys(t *testing.T) ([]age.Recipient, []age.Identity) {
	t.Helper()
	id := newRestoreIdentity(t)
	return []age.Recipient{id.Recipient()}, []age.Identity{id}
}

// restoreConfirmed restores the way an instance administrator does who reads
// the list of people and confirms it. Tests about something else use it.
func restoreConfirmed(ctx context.Context, db *sql.DB, opts backup.RestoreOptions) (*backup.RestoreResult, error) {
	opts.InstanceAdmin = true
	// Whoever restores is signed in, so their account is here already.
	if opts.Actor.UserID != "" && opts.Actor.Email != "" {
		if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email) SELECT ?1,?2 WHERE NOT EXISTS(SELECT 1 FROM users WHERE id=?1 OR lower(email)=lower(?2))`, opts.Actor.UserID, opts.Actor.Email); err != nil {
			return nil, err
		}
	}
	result, err := backup.RestoreBackup(ctx, db, opts)
	var unconfirmed *backup.PeopleUnconfirmedError
	if errors.As(err, &unconfirmed) {
		opts.ConfirmPeople = unconfirmed.Code
		return backup.RestoreBackup(ctx, db, opts)
	}
	return result, err
}
