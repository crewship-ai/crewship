package database

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The upgrade ended every account setup link and every invitation that nobody
// had used, because the people who run a workspace had been handed them. A
// snapshot from before still has them. The restored copy therefore loses them
// too, whatever became of them since: this can only take access away. The
// snapshot itself never changes.

// SnapshotEndedLinks counts what the restored copy does not take over.
type SnapshotEndedLinks struct {
	Invitations int `json:"invitations"`
	Links       int `json:"account_setup_links"`
}

// An invitation can expire between inspection and repair of the staged copy.
// Use the same cutoff for both so the expected row count remains valid.
type snapshotLinkRepair struct {
	SnapshotEndedLinks
	cutoff string
}

const (
	// Older servers can accept a revocation marker as a legacy proof until expiry.
	invitationsToEnd  = ` WHERE accepted_at IS NULL AND (token NOT LIKE 'revoked:%' OR julianday(expires_at)>julianday(?))`
	unusedInvitations = ` FROM workspace_invitations` + invitationsToEnd
	unusedSetupLinks  = ` FROM verification_tokens WHERE purpose='account_setup'`
)

// readEndedLinks returns what the snapshot still has when it is from before that
// upgrade and the current database is not. Nil means there is nothing to end.
func readEndedLinks(current, snapshot *sql.DB, now time.Time) (*snapshotLinkRepair, error) {
	for _, side := range []struct {
		db   *sql.DB
		want bool
	}{{current, true}, {snapshot, false}} {
		columns, err := columnSet(side.db, "workspace_invitations")
		if err != nil {
			return nil, err
		}
		if columns["approved_at"] != side.want {
			return nil, nil
		}
	}
	ended := snapshotLinkRepair{cutoff: now.UTC().Format(time.RFC3339Nano)}
	if err := errors.Join(
		snapshot.QueryRow(`SELECT count(*)`+unusedInvitations, ended.cutoff).Scan(&ended.Invitations),
		snapshot.QueryRow(`SELECT count(*)`+unusedSetupLinks).Scan(&ended.Links)); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	if ended.SnapshotEndedLinks == (SnapshotEndedLinks{}) {
		return nil, nil
	}
	return &ended, nil
}

// endIn does in a copy of the snapshot what the upgrade did.
func (e *snapshotLinkRepair) endIn(path string) error {
	db, err := sql.Open("sqlite", path)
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
	for _, step := range []struct {
		query string
		rows  int
		args  []any
	}{
		{`UPDATE workspace_invitations SET token=CASE WHEN token LIKE 'revoked:%' THEN token ELSE 'revoked:upgrade:'||id END, expires_at='1970-01-01T00:00:00Z'` + invitationsToEnd, e.Invitations, []any{e.cutoff}},
		{`DELETE` + unusedSetupLinks, e.Links, nil},
	} {
		done, err := tx.Exec(step.query, step.args...)
		if err != nil {
			return fmt.Errorf("keep unused links ended: %w", err)
		}
		if n, err := done.RowsAffected(); err != nil || n != int64(step.rows) {
			return errors.Join(err, fmt.Errorf("keep unused links ended: %d rows changed, not %d", n, step.rows))
		}
	}
	return errors.Join(tx.Commit(), db.Close())
}
