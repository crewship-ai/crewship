package database

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// reviewedAccounts are the accounts that the upgrade suspended. In the restored
// copy they stay suspended and lose the sign-in from before it, whatever became
// of them since, so that the older version cannot give it back by lifting the
// suspension.
type reviewedAccounts []reviewedAccount

type reviewedAccount struct {
	ID string `json:"id"`
	// Reason of the suspension, for an account that was not suspended then.
	Reason *string `json:"reason"`
}

// beforeAccountReviewsOnly says that the snapshot is from before the upgrade that
// reviews accounts and the current database is not.
func beforeAccountReviewsOnly(current, snapshot *sql.DB) (bool, error) {
	for _, side := range []struct {
		db   *sql.DB
		want bool
	}{{current, true}, {snapshot, false}} {
		columns, err := columnSet(side.db, "account_access_reviews")
		if err != nil {
			return false, err
		}
		if columns["user_id"] != side.want {
			return false, nil
		}
	}
	return true, nil
}

// readReviewedAccounts returns them for a restore that goes back before that upgrade.
func readReviewedAccounts(current, snapshot *sql.DB) (reviewedAccounts, error) {
	if before, err := beforeAccountReviewsOnly(current, snapshot); err != nil || !before {
		return nil, err
	}
	var accounts reviewedAccounts
	err := eachRow(current, `SELECT id,CASE WHEN `+OtherwiseSuspended+` THEN suspended_reason ELSE '`+AccountReviewReason+`' END
		FROM account_access_reviews JOIN users ON id=user_id WHERE result='suspended' ORDER BY id`, func(scan func(...any) error) error {
		var a reviewedAccount
		err := scan(&a.ID, &a.Reason)
		accounts = append(accounts, a)
		return err
	})
	return accounts, err
}

func (r reviewedAccounts) suspendIn(path string) error {
	db, err := sql.Open("sqlite", path+"?_pragma=secure_delete(1)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	accounts, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const these = ` IN (SELECT json_extract(value,'$.id') FROM json_each(?1))`
	// "!" is no hash of any password, and it says that the account is taken:
	// the older version issues no setup link for it.
	// An older snapshot can be from before some of these people came.
	if _, err := tx.Exec(`UPDATE users SET hashed_password='!',email_verified=NULL,suspended_at=COALESCE(suspended_at,strftime('%Y-%m-%dT%H:%M:%SZ','now')),
		suspended_reason=CASE WHEN suspended_at IS NULL THEN (SELECT json_extract(value,'$.reason') FROM json_each(?1) WHERE json_extract(value,'$.id')=users.id)
		ELSE suspended_reason END WHERE id`+these, string(accounts)); err != nil {
		return fmt.Errorf("keep accounts suspended: %w", err)
	}
	for _, query := range []string{
		`DELETE FROM accounts WHERE userId` + these,
		`DELETE FROM verification_tokens WHERE identifier IN (SELECT email FROM users WHERE id` + these + `)`,
	} {
		if _, err := tx.Exec(query, string(accounts)); err != nil {
			return fmt.Errorf("keep accounts suspended: %w", err)
		}
	}
	return errors.Join(tx.Commit(), db.Close())
}
