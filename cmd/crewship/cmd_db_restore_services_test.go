//go:build !clionly

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/serviceconfig"
)

// The command finds the key where the server keeps it. Without the key it
// cannot tell which service changed, so it stops and says what to do. Services
// that are stored alike need no key.
func TestRestoreSnapshotUsesTheKeyOfTheServer(t *testing.T) {
	guardCLIState(t)
	const (
		db       = `{"name":"db","image":"postgres:17","env":{"PASSWORD":"content-of-the-service"}}`
		cache    = `{"name":"cache","image":"redis","command":["a"]}`
		newCache = `{"name":"cache","image":"redis","command":["b"]}`
	)
	key := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name            string
		stored, changed bool
		want, state     string
	}{
		{"key stored, one service changed", true, true, "", "cache:stopped,db:running"},
		{"no key, one service changed", false, true, "with the ENCRYPTION_KEY of the server", "cache:running,db:running"},
		{"no key, nothing changed", false, false, "", "cache:running,db:running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_SERVER", "")
			t.Setenv("CREWSHIP_PROFILE", "")
			t.Setenv("CREWSHIP_HOME", "")
			t.Setenv(encryption.KeyVersionEnvVar, "")
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			dbPath := stageRestoreFixture(t)
			pinDeadPort(t)

			t.Setenv("ENCRYPTION_KEY", key)
			seal := func(services ...string) string {
				sealed, err := serviceconfig.Seal(`[` + strings.Join(services, ",") + `]`)
				require.NoError(t, err)
				return sealed
			}
			old := seal(db, cache)
			now := old
			if tc.changed {
				now = seal(db, newCache)
			}
			snapshots, err := filepath.Glob(dbPath + ".pre-migrate-*.bak")
			require.NoError(t, err)
			require.Len(t, snapshots, 1)
			for path, services := range map[string]string{dbPath: now, snapshots[0]: old} {
				changeAccess(t, path, `ALTER TABLE crews ADD COLUMN workspace_id TEXT; ALTER TABLE crews ADD COLUMN deleted_at TEXT; ALTER TABLE crews ADD COLUMN services_json TEXT;
					INSERT INTO crews(id,slug,workspace_id,services_json) VALUES('c1','crew','w1','`+services+`');
					ALTER TABLE workspaces ADD COLUMN name TEXT;
					CREATE TABLE service_runtime_intents(id TEXT PRIMARY KEY,crew_id TEXT,service_name TEXT,desired_state TEXT,version INTEGER,observed_state TEXT DEFAULT '',last_error TEXT DEFAULT '',lease_owner TEXT DEFAULT '',lease_until TEXT DEFAULT '',next_attempt_at TEXT DEFAULT '',updated_at TEXT,UNIQUE(crew_id,service_name));
					INSERT INTO service_runtime_intents(id,crew_id,service_name,desired_state,version) VALUES('i1','c1','db','running',1),('i2','c1','cache','running',1)`)
			}
			t.Setenv("ENCRYPTION_KEY", "")
			if tc.stored {
				require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("CREWSHIP_DATA_DIR"), "secrets.env"), []byte("ENCRYPTION_KEY="+key+"\n"), 0o600))
			}

			t.Cleanup(func() { restoreSnapshotYes = false })
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, true, false
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, nil) })
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
				require.ErrorContains(t, err, "crew crew")
				require.Equal(t, "live", readMarker(t, dbPath))
				out += err.Error()
			}
			require.NotContains(t, out, key)
			require.NotContains(t, out, "content-of-the-service")
			records, err := filepath.Glob(dbPath + "*restore*")
			require.NoError(t, err)
			for _, record := range records {
				if data, err := os.ReadFile(record); err == nil {
					require.NotContains(t, string(data), key)
				}
			}
			conn, err := database.Open("file:" + dbPath)
			require.NoError(t, err)
			defer conn.Close()
			var state string
			require.NoError(t, conn.QueryRow(`SELECT group_concat(service_name||':'||desired_state) FROM (SELECT * FROM service_runtime_intents ORDER BY service_name)`).Scan(&state))
			require.Equal(t, tc.state, state)
		})
	}
}
