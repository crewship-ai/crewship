package database

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRestoreSnapshotReportsCLITokens(t *testing.T) {
	dbPath, snapshot := tokenRestoreFixture(t, `UPDATE cli_tokens SET revoked_at='2026-12-20T00:00:00Z' WHERE id='plain'`)
	restored, err := swapSnapshot(dbPath, snapshot)
	require.NoError(t, err)
	require.Equal(t, SnapshotCLITokens{Kept: 2, Revoked: 1}, restored.Tokens)

	dbPath, snapshot = tokenRestoreFixture(t, "")
	require.NoError(t, os.WriteFile(dbPath, []byte("damaged"), 0o600))
	restored, err = swapSnapshot(dbPath, snapshot)
	tokens := restored.Tokens
	require.NoError(t, err)
	require.Zero(t, tokens.Kept)
	require.Equal(t, 3, tokens.Revoked)
	require.Contains(t, tokens.Warning, "every CLI token in the snapshot was revoked")
}
