package database

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/serviceconfig"
)

const (
	declaredDB = `{"name":"db","image":"postgres:17","env":{"POSTGRES_PASSWORD":"content-of-the-service"},"env_refs":["DB_TOKEN"]}`
	undeclared = `UPDATE crews SET services_json='[]' WHERE id='c1';`
)

func declareSQL(services ...string) string {
	return `UPDATE crews SET services_json='[` + strings.Join(services, ",") + `]' WHERE id='c1';`
}

func intentSQL(state, version string) string {
	return `INSERT INTO service_runtime_intents(id,crew_id,service_name,desired_state,version,observed_state,last_error,lease_owner,lease_until,next_attempt_at,updated_at)
		VALUES('i1','c1','db','` + state + `',` + version + `,'error','runtime_unavailable','owner','2099-01-01','2099-01-01','2026-12-01');`
}

// stoppedServices reads which services the record names, with the reason.
func stoppedServices(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(data), "content-of-the-service")
	var record struct {
		Services []struct{ Workspace, Crew, Service, Reason string } `json:"stopped_services"`
	}
	require.NoError(t, json.Unmarshal(data, &record))
	var lines []string
	for _, service := range record.Services {
		require.Equal(t, "Team/crew", service.Workspace+"/"+service.Crew)
		lines = append(lines, service.Service+" "+service.Reason)
	}
	return strings.Join(lines, "; ")
}

func TestRestoreSnapshotKeepsServicesStopped(t *testing.T) {
	copies := seededAccessCopies(t, declareSQL(declaredDB))
	changed := func(from, to string) string { return declareSQL(strings.Replace(declaredDB, from, to, 1)) }
	const stopped = "stopped 8 pending"
	for _, tc := range []struct{ name, live, old, reason, row string }{
		{"stopped now", intentSQL("stopped", "7"), intentSQL("running", "3"), "db stopped by a person", stopped},
		{"stopped now, never asked before", intentSQL("stopped", "7"), "", "db stopped by a person", stopped},
		{"stopped in the snapshot", intentSQL("running", "7"), intentSQL("stopped", "3"), "db already stopped in the snapshot", stopped},
		{"the older version is higher", intentSQL("stopped", "3"), intentSQL("running", "7"), "db stopped by a person", stopped},
		{"running on both sides", intentSQL("running", "7"), intentSQL("running", "3"), "", "running 3 error"},
		{"on demand on both sides", "", "", "", ""},
		{"started since", intentSQL("running", "7"), "", "", ""},
		{"nobody asked for it now", "", intentSQL("running", "7"), "db not started now", stopped},
		{"removed, running on both sides", intentSQL("running", "7") + undeclared, intentSQL("running", "3"), "db removed since the snapshot", stopped},
		{"removed, on demand before", undeclared, "", "db removed since the snapshot", "stopped 1 pending"},
		{"its crew was deleted", intentSQL("running", "7") + `UPDATE crews SET deleted_at='2026-12-20' WHERE id='c1'`, intentSQL("running", "7"), "db removed since the snapshot", stopped},
		{"another image", intentSQL("running", "7") + changed("postgres:17", "postgres:18"), intentSQL("running", "3"), "db its configuration changed since the snapshot", stopped},
		{"another command, on demand", changed(`"env"`, `"command":["serve"],"env"`), "", "db its configuration changed since the snapshot", "stopped 1 pending"},
		{"another secret", changed("DB_TOKEN", "OTHER_TOKEN"), "", "db its configuration changed since the snapshot", "stopped 1 pending"},
		{"the same in another order", declareSQL(`{"env_refs":["DB_TOKEN"],"env":{"POSTGRES_PASSWORD":"content-of-the-service"},"image":"postgres:17","name":"db"}`), "", "", ""},
		{"its crew is not in the snapshot", intentSQL("stopped", "7"), `UPDATE crews SET deleted_at='2026-12-01' WHERE id='c1'`, "", ""},
		{"not declared in the snapshot", intentSQL("stopped", "7"), undeclared, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copies(t)
			for path, change := range map[string]string{dbPath: tc.live, snapshot: tc.old} {
				if change != "" {
					execAt(t, path, change)
				}
			}
			result, err := swapSnapshot(dbPath, snapshot)
			require.NoError(t, err)
			require.Equal(t, tc.reason, stoppedServices(t, result.Record))
			require.Equal(t, tc.row, column(t, dbPath, `SELECT desired_state||' '||version||' '||observed_state FROM service_runtime_intents`))
			if tc.reason != "" {
				require.Equal(t, "", column(t, dbPath, `SELECT last_error||lease_owner||lease_until||next_attempt_at FROM service_runtime_intents`))
			}
		})
	}
}

// A new crew keeps its services only in the replaced database.
func TestRestoreSnapshotAddsNoServiceOfACrewItDoesNotHave(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, dbPath, `INSERT INTO crews(id,workspace_id,name,slug,services_json) VALUES('c9','w1','New','new','[{"name":"db","image":"x"}]');
		INSERT INTO service_runtime_intents(id,crew_id,service_name,desired_state,updated_at) VALUES('i9','c9','db','stopped','2026-12-20')`)
	result, err := swapSnapshot(dbPath, snapshot)
	require.NoError(t, err)
	require.Empty(t, stoppedServices(t, result.Record))
	require.Equal(t, "0", column(t, dbPath, `SELECT count(*) FROM service_runtime_intents`))
}

// All services of a crew are encrypted together, so one change alters what is
// stored for each of them. An upgrade that only encrypts them changes nothing.
func TestRestoreSnapshotComparesEncryptedServices(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	seal := func(services ...string) string {
		sealed, err := serviceconfig.Seal(`[` + strings.Join(services, ",") + `]`)
		require.NoError(t, err)
		require.NotContains(t, sealed, "postgres")
		return `UPDATE crews SET services_json='` + sealed + `' WHERE id='c1';`
	}
	const cache, newCache = `{"name":"cache","image":"redis","command":["a"]}`, `{"name":"cache","image":"redis","command":["b"]}`
	both := seal(declaredDB, cache)
	other := strings.Repeat("cd", 32)
	for _, tc := range []struct{ name, key, live, old, reasons, err string }{
		{name: "encrypted by the upgrade", live: both, old: declareSQL(declaredDB, cache)},
		{name: "one of two changed", live: seal(newCache, declaredDB), old: both, reasons: "cache its configuration changed since the snapshot"},
		{name: "another key, one changed", key: other, live: seal(newCache, declaredDB), old: both, err: "crew crew in Team cannot be compared"},
		{name: "another key, readable now", key: other, live: declareSQL(cache), old: both, err: "with the ENCRYPTION_KEY of the server"},
		{name: "another key, readable in the snapshot", key: other, live: both, old: declareSQL(cache), err: "with the ENCRYPTION_KEY of the server"},
		{name: "another key, stored alike", key: other, live: both, old: both},
		{name: "another key, stored alike, stopped now", key: other, live: both + intentSQL("stopped", "7"), old: both, reasons: "db stopped by a person"},
		{name: "another key, stored alike, crew deleted", key: other, live: both + `UPDATE crews SET deleted_at='2026-12-20' WHERE id='c1'`, old: both, err: "cannot be compared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.key != "" {
				t.Setenv("ENCRYPTION_KEY", tc.key)
			}
			dbPath, snapshot := accessFixture(t)
			execAt(t, dbPath, tc.live)
			execAt(t, snapshot, tc.old)
			before := column(t, dbPath, `SELECT services_json FROM crews`)
			result, err := swapSnapshot(dbPath, snapshot)
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				require.NotContains(t, err.Error(), "content-of-the-service")
				require.Equal(t, before, column(t, dbPath, `SELECT services_json FROM crews`))
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.reasons, stoppedServices(t, result.Record))
		})
	}
}

func TestRestoreSnapshotStopsWhenAServiceCouldStart(t *testing.T) {
	const noIntents = `DROP TABLE service_runtime_intents;`
	for _, tc := range []struct{ name, live, old, want string }{
		{"no such state in the version of the snapshot", intentSQL("stopped", "7"), noIntents, "db of crew crew in Team: stopped by a person"},
		{"removed, and no such state", undeclared, noIntents, "db of crew crew in Team: removed since the snapshot"},
		{"broken declaration", "", `UPDATE crews SET services_json='{' WHERE id='c1'`, "cannot be read"},
		{"broken now", `UPDATE crews SET services_json='{' WHERE id='c1'`, "", "cannot be read"},
		{"no name", "", declareSQL(`{"image":"x"}`), "cannot be read"},
		{"one name twice", "", declareSQL(declaredDB, declaredDB), "two services with one name"},
		{"a trigger starts it again", intentSQL("stopped", "7"), intentSQL("running", "3") + `CREATE TRIGGER again AFTER UPDATE OF desired_state ON service_runtime_intents WHEN NEW.desired_state='stopped' BEGIN UPDATE service_runtime_intents SET desired_state='running' WHERE id=NEW.id; END`, "would still start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := accessFixture(t)
			for path, change := range map[string]string{dbPath: tc.live, snapshot: tc.old} {
				execAt(t, path, declareSQL(declaredDB)+change)
			}
			before := column(t, dbPath, `SELECT services_json FROM crews`)
			_, err := RestoreSnapshotReport(dbPath, snapshot)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "content-of-the-service")
			require.Equal(t, before, column(t, dbPath, `SELECT services_json FROM crews`))
			entries, err := os.ReadDir(strings.TrimSuffix(dbPath, "/crewship.db"))
			require.NoError(t, err)
			for _, entry := range entries {
				require.NotContains(t, entry.Name(), "restore-record")
			}
		})
	}
	// Without such a state and with nothing stopped there is nothing to keep.
	dbPath, snapshot := accessFixture(t)
	execAt(t, dbPath, declareSQL(declaredDB))
	execAt(t, snapshot, declareSQL(declaredDB)+noIntents)
	_, err := swapSnapshot(dbPath, snapshot)
	require.NoError(t, err)
}
