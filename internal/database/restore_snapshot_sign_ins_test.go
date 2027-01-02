package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRestoreSnapshotRemovesStoredSignIns(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "crewship.db")
	db := openMigratedTestDBAt(t, dbPath)
	_, err := db.ExecContext(ctx, `INSERT INTO users(id,email,full_name,created_at,updated_at) VALUES('u1','u1@example.test','U',datetime('now'),datetime('now'))`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES('s1','u1','2099-01-01T00:00:00Z'),('s2','u1','2099-01-01T00:00:00Z')`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO browser_sign_ins(slot_hash,n,attempt_hash,session_id,updated_at) VALUES('h',3,'a','s1','2026-12-27T00:00:00Z')`)
	require.NoError(t, err)
	maxV := maxKnownMigrationVersion()
	snapshot := dbPath + ".pre-migrate-v" + itoa(maxV) + "-to-v" + itoa(maxV+1) + "-20261227T000000Z.bak"
	require.NoError(t, snapshotDatabase(ctx, db.DB, snapshot))
	// Signed out after the snapshot was taken.
	_, err = db.ExecContext(ctx, `UPDATE user_sessions SET revoked_at='2026-12-27T00:00:00Z' WHERE id='s1'`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	require.NoError(t, swapOnly(dbPath, snapshot))

	count := func(path, table string) (n int) {
		t.Helper()
		restored, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		defer restored.Close()
		require.NoError(t, restored.QueryRow(`SELECT count(*) FROM `+table).Scan(&n))
		return n
	}
	require.Zero(t, count(dbPath, "user_sessions"))
	require.Zero(t, count(dbPath, "browser_sign_ins"))
	require.Equal(t, 1, count(dbPath, "users"))
	// The snapshot itself stays as it was taken.
	require.Equal(t, 2, count(snapshot, "user_sessions"))
}
