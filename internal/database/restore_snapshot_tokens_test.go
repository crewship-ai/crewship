package database

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// swapOnly replaces the database without comparing access first. The tests of the
// swap use it for databases that RestoreSnapshot stops at.
func swapOnly(dbPath, snapshotPath string) error {
	_, err := swapSnapshot(dbPath, snapshotPath)
	return err
}

const tokenSnapshotSuffix = ".pre-migrate-v1-to-v2-20261227T000000Z.bak"

// tokenRestoreFixture is a database with one person, a token of each kind and a
// snapshot of that state. change runs on the live database after the snapshot.
func tokenRestoreFixture(t *testing.T, change string) (dbPath, snapshot string) {
	t.Helper()
	dbPath = filepath.Join(t.TempDir(), "crewship.db")
	snapshot = dbPath + tokenSnapshotSuffix
	db := openMigratedTestDBAt(t, dbPath)
	_, err := db.Exec(`INSERT INTO users(id,email,full_name) VALUES('u1','u1@example.test','U'),('u2','u2@example.test','V');
		INSERT INTO cli_tokens(id,user_id,name,token_hash,tier,expires_at,scopes,created_at,revoked_at) VALUES
		('plain','u1','n','h1','STANDARD',NULL,NULL,'2026-12-01T00:00:00Z',NULL),
		('scoped','u1','n','h2','STANDARD','2099-01-01T00:00:00Z','["pages:read","pages:write"]','2026-12-01T00:00:00Z',NULL),
		('admin','u1','n','h3','ADMIN','2099-01-01T00:00:00Z',NULL,'2026-12-01T00:00:00Z',NULL),
		('ended','u1','n','h4','STANDARD',NULL,NULL,'2026-12-01T00:00:00Z','2026-12-02T00:00:00Z')`)
	require.NoError(t, err)
	require.NoError(t, snapshotDatabase(context.Background(), db.DB, snapshot))
	if change != "" {
		_, err = db.Exec(change)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())
	return dbPath, snapshot
}

// workingTokens lists what the database at path holds as not revoked.
func workingTokens(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	rows, err := db.Query(`SELECT id FROM cli_tokens WHERE revoked_at IS NULL ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func TestRestoreSnapshotKeepsOnlyUnchangedCLITokens(t *testing.T) {
	original, originalSnapshot := tokenRestoreFixture(t, "")
	for _, tc := range []struct {
		name, change string
		want         []string
	}{
		{"nothing changed", "", []string{"admin", "plain", "scoped"}},
		{"only used", `UPDATE cli_tokens SET last_used_at='2026-12-20T00:00:00Z',name='renamed'`, []string{"admin", "plain", "scoped"}},
		{"standard revoked", `UPDATE cli_tokens SET revoked_at='2026-12-20T00:00:00Z' WHERE id='plain'`, []string{"admin", "scoped"}},
		{"admin revoked", `UPDATE cli_tokens SET revoked_at='2026-12-20T00:00:00Z' WHERE id='admin'`, []string{"plain", "scoped"}},
		{"all revoked with a password reset", `UPDATE cli_tokens SET revoked_at='2026-12-20T00:00:00Z' WHERE user_id='u1' AND revoked_at IS NULL`, []string{}},
		{"deleted", `DELETE FROM cli_tokens WHERE id='plain'`, []string{"admin", "scoped"}},
		{"narrower scopes", `UPDATE cli_tokens SET scopes='["pages:read"]' WHERE id='scoped'`, []string{"admin", "plain"}},
		{"scopes added", `UPDATE cli_tokens SET scopes='["pages:read"]' WHERE id='plain'`, []string{"admin", "scoped"}},
		{"earlier expiry", `UPDATE cli_tokens SET expires_at='2098-01-01T00:00:00Z' WHERE id='scoped'`, []string{"admin", "plain"}},
		{"expiry added", `UPDATE cli_tokens SET expires_at='2099-01-01T00:00:00Z' WHERE id='plain'`, []string{"admin", "scoped"}},
		{"lower tier", `UPDATE cli_tokens SET tier='STANDARD' WHERE id='admin'`, []string{"plain", "scoped"}},
		{"issued again", `UPDATE cli_tokens SET created_at='2026-12-20T00:00:00Z' WHERE id='plain'`, []string{"admin", "scoped"}},
		{"other secret", `UPDATE cli_tokens SET token_hash='h9' WHERE id='plain'`, []string{"admin", "scoped"}},
		{"other account", `UPDATE cli_tokens SET user_id='u2' WHERE id='plain'`, []string{"admin", "scoped"}},
		{"account suspended", `UPDATE users SET suspended_at='2026-12-20T00:00:00Z' WHERE id='u1'`, []string{}},
		{"new token", `INSERT INTO cli_tokens(id,user_id,name,token_hash) VALUES('new','u1','n','h5')`, []string{"admin", "plain", "scoped"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			if tc.change != "" {
				db, err := Open(dbPath)
				require.NoError(t, err)
				_, err = db.Exec(tc.change)
				require.NoError(t, db.Close())
				require.NoError(t, err)
			}
			require.NoError(t, swapOnly(dbPath, snapshot))
			require.Equal(t, tc.want, workingTokens(t, dbPath))
			restored, err := sql.Open("sqlite", dbPath)
			require.NoError(t, err)
			defer restored.Close()
			var records int
			var ended string
			require.NoError(t, restored.QueryRow(`SELECT count(*),(SELECT revoked_at FROM cli_tokens WHERE id='ended') FROM cli_tokens`).Scan(&records, &ended))
			require.Equal(t, 4, records, "the records of revoked tokens stay")
			require.Equal(t, "2026-12-02T00:00:00Z", ended)
			// The snapshot itself stays as it was taken.
			require.Equal(t, []string{"admin", "plain", "scoped"}, workingTokens(t, snapshot))
		})
	}
}

func TestRestoreSnapshotEndsExpiredCLIToken(t *testing.T) {
	dbPath, snapshot := tokenRestoreFixture(t, "")
	for _, path := range []string{dbPath, snapshot} {
		db, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE cli_tokens SET expires_at='2026-12-02T00:00:00Z' WHERE id='scoped'`)
		require.NoError(t, err)
		require.NoError(t, db.Close())
	}
	require.NoError(t, swapOnly(dbPath, snapshot))
	require.Equal(t, []string{"admin", "plain"}, workingTokens(t, dbPath))
}

// A server that was killed leaves its last commits in the WAL only.
func TestRestoreSnapshotReadsRevocationFromTheWAL(t *testing.T) {
	dbPath, snapshot := tokenRestoreFixture(t, "")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`UPDATE cli_tokens SET revoked_at='2026-12-20T00:00:00Z' WHERE id='plain'`)
	require.NoError(t, err)
	killed := filepath.Join(t.TempDir(), "crewship.db")
	for from, to := range map[string]string{dbPath: killed, dbPath + "-wal": killed + "-wal", snapshot: killed + tokenSnapshotSuffix} {
		raw, err := os.ReadFile(from)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(to, raw, 0o600))
	}
	alone := filepath.Join(t.TempDir(), "file-only.db")
	raw, err := os.ReadFile(killed)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(alone, raw, 0o600))
	require.Contains(t, workingTokens(t, alone), "plain", "the revocation is already in the file, so this proves nothing")

	require.NoError(t, swapOnly(killed, killed+tokenSnapshotSuffix))
	require.Equal(t, []string{"admin", "scoped"}, workingTokens(t, killed))
}

func TestRestoreSnapshotKeepsNoCLITokenItCannotProve(t *testing.T) {
	original, originalSnapshot := tokenRestoreFixture(t, "")
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, path string)
	}{
		{"missing", func(t *testing.T, path string) { require.NoError(t, os.Remove(path)) }},
		{"not a database", func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte("this file is damaged beyond reading"), 0o600))
		}},
		{"damaged index", func(t *testing.T, path string) {
			db, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			var page, size int64
			require.NoError(t, db.QueryRow(`SELECT rootpage,(SELECT page_size FROM pragma_page_size) FROM sqlite_master WHERE name='idx_cli_token_hash'`).Scan(&page, &size))
			require.NoError(t, db.Close())
			file, err := os.OpenFile(path, os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = file.WriteAt(make([]byte, size), (page-1)*size)
			require.NoError(t, err)
			require.NoError(t, file.Close())
		}},
		{"unknown column", func(t *testing.T, path string) {
			db, err := sql.Open("sqlite", path)
			require.NoError(t, err)
			_, err = db.Exec(`ALTER TABLE cli_tokens ADD COLUMN limited_to TEXT`)
			require.NoError(t, err)
			require.NoError(t, db.Close())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			tc.damage(t, dbPath)
			require.NoError(t, swapOnly(dbPath, snapshot))
			require.Empty(t, workingTokens(t, dbPath))
		})
	}
}

// Before v99 a token had no tier or expiry and before v100 no scopes. An older
// server gives such a token all rights of its account.
func TestRestoreSnapshotComparesOlderTokenSchemas(t *testing.T) {
	for _, tc := range []struct {
		name, schema string
	}{
		{"v12", migrationAddCLITokens},
		{"v99", migrationAddCLITokens + migrationCLITokenTiers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := tokenRestoreFixture(t, `UPDATE cli_tokens SET expires_at=NULL WHERE id='scoped'`)
			require.NoError(t, os.Remove(snapshot))
			old, err := sql.Open("sqlite", snapshot)
			require.NoError(t, err)
			_, err = old.Exec(`CREATE TABLE users(id TEXT PRIMARY KEY); INSERT INTO users VALUES('u1');` + tc.schema +
				`INSERT INTO cli_tokens(id,user_id,name,token_hash,created_at) VALUES
				('plain','u1','n','h1','2026-12-01T00:00:00Z'),('scoped','u1','n','h2','2026-12-01T00:00:00Z'),('admin','u1','n','h3','2026-12-01T00:00:00Z')`)
			require.NoError(t, err)
			require.NoError(t, old.Close())
			require.NoError(t, swapOnly(dbPath, snapshot))
			require.Equal(t, []string{"plain"}, workingTokens(t, dbPath))
		})
	}
}

func TestRestoreSnapshotStopsWhenCLITokensCannotBeRevoked(t *testing.T) {
	dbPath, snapshot := tokenRestoreFixture(t, `UPDATE cli_tokens SET revoked_at='2026-12-20T00:00:00Z' WHERE id='plain'`)
	db, err := sql.Open("sqlite", snapshot)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TRIGGER refuse BEFORE UPDATE OF revoked_at ON cli_tokens BEGIN SELECT RAISE(ABORT,'refused'); END`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	before, err := os.ReadFile(dbPath)
	require.NoError(t, err)

	require.ErrorContains(t, swapOnly(dbPath, snapshot), "revoke CLI tokens")

	after, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	require.Equal(t, before, after)
	left, err := filepath.Glob(filepath.Join(filepath.Dir(dbPath), "*restore-*.tmp*"))
	require.NoError(t, err)
	require.Empty(t, left)
}
