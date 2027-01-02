//go:build !clionly

package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/database"
)

// unreadDatabaseStop gives the advice that fits a database that cannot be read,
// and otherwise returns err. The cause can also come from the snapshot, so the
// current database is checked by itself.
func unreadDatabaseStop(ctx context.Context, dbPath string, cause, err error) error {
	var found *database.DamageError
	if errors.As(cause, &found) && found.Snapshot {
		return fmt.Errorf("restore stopped, the database was not changed: %w. Neither --yes nor --force overrides this. Keep both files; another snapshot may be whole, see --list", found)
	}
	if database.SaysDamaged(cause) {
		if damage := database.DatabaseDamage(ctx, dbPath); damage != nil {
			return damagedDatabaseStop(dbPath, damage)
		}
	}
	if database.SaysUnread(cause) {
		return fmt.Errorf(`restore stopped, the snapshot has not replaced the database: a database could not be read (%w).
This is no sign of damage and says nothing about access. Neither --yes nor --force overrides this.
Remove the cause, such as another program that uses the file, a missing right or a failing disk, and run the command again`, cause)
	}
	return err
}

func damagedDatabaseStop(dbPath string, damage error) error {
	return fmt.Errorf(`restore stopped, the snapshot has not replaced the database: the current database is damaged (%w).
Without it nobody can tell whose access the snapshot would bring back. Neither --yes nor --force overrides this.
Keep the server and everything else that writes there stopped. Delete nothing. Keep all of this together as it is:
  - the whole folder %s, with the -wal and -shm files, the snapshots and their .json records;
  - every other folder where this server keeps files, such as attachments, page projects and backups.
If you have an instance backup, recover it into a new, empty folder:
  crewship recover --bundle <backup file> --identity <key file> --data-dir <new folder>
  (for a backup with a passphrase: --passphrase-file <file> instead of --identity)
The recovered server does not know what happened after the backup. Accounts, memberships, passwords, rights and links
that were removed or changed since then work again. Start it isolated, incoming and outgoing, and let people in only
after an administrator has checked them. Automations stay on hold until you resume them. The steps are in the backup
guide, under "Recover after damage".
If you have no instance backup, this version has no command that brings the data back. Ask for help before you run
anything else on these files`, damage, filepath.Dir(dbPath))
}

// sideDamage warns about damage that does not stop the restore.
func sideDamage(tables []string) string {
	if len(tables) == 0 {
		return ""
	}
	return fmt.Sprintf(`WARNING: the current database is damaged in: %s.
Nothing that decides about this restore is there, so it can go on. What was done since the snapshot is then only in the
damaged copy, and some of it may be lost for good. An instance backup can have more of it.
`, strings.Join(tables, ", "))
}
