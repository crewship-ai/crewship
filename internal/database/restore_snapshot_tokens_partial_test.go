package database

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// halfReadableTokens writes a database with two tokens. With fails set, reading
// them stops with an error after the first one: the account of the second one
// cannot be computed.
func halfReadableTokens(t *testing.T, path string, fails bool) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	number := "2"
	if fails {
		number = "-9223372036854775807 - 1" // abs() of it overflows
	}
	_, err = db.Exec(`CREATE TABLE people(id TEXT, n INTEGER); INSERT INTO people VALUES('u1',1),('u2',` + number + `);
		CREATE VIEW users AS SELECT CASE WHEN abs(n)>=0 THEN id END AS id FROM people;` +
		strings.ReplaceAll(migrationAddCLITokens, " REFERENCES users(id)", "") + migrationCLITokenTiers + // a view cannot be a parent
		`ALTER TABLE cli_tokens ADD COLUMN scopes TEXT;
		INSERT INTO cli_tokens(id,user_id,name,token_hash,created_at) VALUES
		('first','u1','n','h1','2026-12-01T00:00:00Z'),('second','u2','n','h2','2026-12-01T00:00:00Z')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
}

func TestRestoreSnapshotKeepsNoCLITokenAfterHalfARead(t *testing.T) {
	for _, tc := range []struct {
		name              string
		current, snapshot bool
		want              []string
	}{
		{"both readable", false, false, []string{"first", "second"}},
		{"current database fails", true, false, []string{}},
		{"snapshot fails", false, true, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "crewship.db")
			snapshot := dbPath + tokenSnapshotSuffix
			halfReadableTokens(t, dbPath, tc.current)
			halfReadableTokens(t, snapshot, tc.snapshot)
			restored, err := swapSnapshot(dbPath, snapshot)
			tokens := restored.Tokens
			require.NoError(t, err)
			require.Equal(t, tc.want, workingTokens(t, dbPath))
			require.Equal(t, len(tc.want), tokens.Kept)
			if len(tc.want) == 0 {
				require.Contains(t, tokens.Warning, "could not be checked")
				require.Contains(t, tokens.Warning, "integer overflow")
			}
		})
	}
	// The error really comes after a first row, so a partial list existed.
	path := filepath.Join(t.TempDir(), "x.db")
	halfReadableTokens(t, path, true)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query(`SELECT t.id FROM cli_tokens t JOIN users u ON u.id=t.user_id WHERE t.revoked_at IS NULL`)
	require.NoError(t, err)
	defer rows.Close()
	require.True(t, rows.Next())
	require.False(t, rows.Next())
	require.ErrorContains(t, rows.Err(), "integer overflow")
	active, err := activeCLITokens(path, time.Now())
	require.Error(t, err)
	require.Nil(t, active)
}
