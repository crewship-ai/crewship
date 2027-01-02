package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// SaysDamaged reports whether SQLite met damage. A lock, a missing right or an
// unknown schema is not damage.
func SaysDamaged(err error) bool {
	if err == nil {
		return false
	}
	var found *DamageError
	if errors.As(err, &found) {
		return true
	}
	switch sqliteCode(err) {
	case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
		return true
	}
	return strings.Contains(err.Error(), "btreeInitPage()") // reported as text only
}

// SaysUnread reports whether the database could not be read for a reason that
// says nothing about its content: a lock, a missing right, a failing disk.
func SaysUnread(err error) bool {
	switch sqliteCode(err) {
	case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED, sqlite3.SQLITE_PERM, sqlite3.SQLITE_AUTH, sqlite3.SQLITE_READONLY,
		sqlite3.SQLITE_IOERR, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_FULL, sqlite3.SQLITE_NOMEM:
		return true
	}
	return false
}

func sqliteCode(err error) int {
	var coded *sqlite.Error
	if errors.As(err, &coded) {
		return coded.Code() & 0xff
	}
	return sqlite3.SQLITE_OK
}

// DatabaseDamage reads the whole database file and says what is wrong with it.
// It returns nil when nothing is, or when the file could not be read for
// another reason. It changes nothing.
func DatabaseDamage(ctx context.Context, dbPath string) error {
	db, err := sql.Open("sqlite", readCurrent(dbPath))
	if err != nil {
		return nil
	}
	defer db.Close()
	// Not quick_check: that one does not compare the indexes with their tables.
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		if SaysDamaged(err) {
			return err
		}
		return nil
	}
	if result = strings.TrimSpace(result); result != "ok" {
		return errors.New(result)
	}
	return nil
}
