package writerlease

import (
	"errors"
	"fmt"
	"os"
)

// SQLite locks these bytes of a database: pending, reserved and 510 shared. A
// connection to a database with a -wal file keeps a shared lock while it is open.
const sqliteLockStart, sqliteLockLength = 1 << 30, 512

// SQLiteInUse reports whether a connection has the database open. Unlike a
// question through SQLite it changes neither the database nor its -wal file. It
// is only for a database that has one: without it an idle connection holds no
// lock.
func SQLiteInUse(path string) (bool, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("open database file: %w", err)
	}
	err = lockSQLite(file) // released with the file
	if errors.Is(err, ErrHeld) {
		_ = file.Close()
		return true, nil
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return false, fmt.Errorf("lock database file: %w", err)
	}
	return false, nil
}
