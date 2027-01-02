package backup

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRecoveryFailsWhenCLITokensCannotBeRevoked(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "x.db"))
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE cli_tokens(id TEXT, revoked_at TEXT); INSERT INTO cli_tokens VALUES('a',NULL),('b','2026-12-01T00:00:00Z')`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TRIGGER refuse BEFORE UPDATE ON cli_tokens BEGIN SELECT RAISE(IGNORE); END`)
	require.NoError(t, err)
	_, err = revokeRecoveredCLITokens(context.Background(), db)
	require.ErrorContains(t, err, "1 are still active")
	_, err = db.Exec(`DROP TRIGGER refuse`)
	require.NoError(t, err)
	n, err := revokeRecoveredCLITokens(context.Background(), db)
	require.NoError(t, err)
	require.Equal(t, 1, n)
}
