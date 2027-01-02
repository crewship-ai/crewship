package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// snapshotRepair is what an upgrade took away and a restored copy of the
// snapshot from before it must not give back.
type snapshotRepair struct {
	chats    []repairedChat
	composio *composioOff
	links    *snapshotLinkRepair
	accounts reviewedAccounts
	// noFirstAdministrators ends the choice of the first instance administrators,
	// also when no account is suspended by the restore.
	noFirstAdministrators bool
}

func (r snapshotRepair) empty() bool {
	return len(r.chats) == 0 && r.composio == nil && r.links == nil && len(r.accounts) == 0 && !r.noFirstAdministrators
}

// apply does it to a copy of the snapshot, never to the snapshot itself.
func (r snapshotRepair) apply(path string) error {
	if len(r.chats) > 0 {
		if err := repairStagedChats(path, r.chats); err != nil {
			return err
		}
	}
	if r.composio != nil {
		if err := r.composio.applyTo(path); err != nil {
			return err
		}
	}
	if r.links != nil {
		if err := r.links.endIn(path); err != nil {
			return err
		}
	}
	if len(r.accounts) > 0 {
		if err := r.accounts.suspendIn(path); err != nil {
			return err
		}
	}
	if r.noFirstAdministrators {
		return closeFirstAdministratorsIn(path)
	}
	return nil
}

// recordInUpgrade writes what a migration changed into the record of the upgrade
// that is running, in the transaction of the migration. Without such an upgrade
// there is nothing to tie it to, for example in a new installation.
func recordInUpgrade(ctx context.Context, tx *sql.Tx, column string, record any) error {
	var present, known int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM sqlite_master WHERE type='table' AND name='_upgrade_attempts'),
		(SELECT count(*) FROM pragma_table_info('_upgrade_attempts') WHERE name=?)`, column).Scan(&present, &known); err != nil || present == 0 {
		return err
	}
	var id, state string
	err := tx.QueryRowContext(ctx, `SELECT id,state FROM _upgrade_attempts ORDER BY seq DESC LIMIT 1`).Scan(&id, &state)
	if errors.Is(err, sql.ErrNoRows) || err == nil && state != attemptConverting {
		return nil
	} else if err != nil {
		return err
	}
	if known == 0 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE _upgrade_attempts ADD COLUMN `+column+` TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE _upgrade_attempts SET `+column+`=? WHERE id=?`, jsonText(record), id) // nosemgrep: gosql-sqli — column names are constants
	return err
}

// recordedInUpgrades reads those records, by the id of the upgrade.
func recordedInUpgrades[T any](current *sql.DB, column string) (map[string]T, error) {
	columns, err := columnsOf(current, upgradeAttemptTable)
	if err != nil || !columns[column] {
		return nil, err
	}
	records := map[string]T{}
	err = eachRow(current, `SELECT id,`+column+` FROM _upgrade_attempts WHERE `+column+`<>''`, func(scan func(...any) error) error {
		var id, text string
		if err := scan(&id, &text); err != nil {
			return err
		}
		var record T
		if err := json.Unmarshal([]byte(text), &record); err != nil {
			return err
		}
		records[id] = record
		return nil
	})
	return records, err
}

// boundUpgrade returns the state of an upgrade when the snapshot is exactly the
// one from before it.
func boundUpgrade(current *sql.DB, snapshotPath, id string) (state string, err error) {
	ctx := context.Background()
	attempts, err := readAttempts(ctx, current)
	if err != nil {
		return "", err
	}
	at := slices.IndexFunc(attempts, func(a upgradeAttempt) bool { return a.ID == id })
	if at < 0 {
		return "", errors.New("the record of the upgrade that made this repair is gone")
	}
	digest, err := fileDigest(snapshotPath)
	if err != nil {
		return "", fmt.Errorf("read the snapshot: %w", err)
	}
	if attempts[at].SHA256 == "" || digest != attempts[at].SHA256 {
		return "", errors.New("the snapshot is not the one from before the upgrade that made this repair")
	}
	if err := attemptInside(ctx, snapshotPath, attempts[at]); err != nil {
		return "", fmt.Errorf("the snapshot is not the one from before the upgrade that made this repair: %w", err)
	}
	return attempts[at].State, nil
}
