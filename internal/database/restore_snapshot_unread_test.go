package database

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fillTables puts one row into every table. All texts are the same, so every
// join finds its row.
func fillTables(t *testing.T, dbPath string, tables []string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	var drop string
	require.NoError(t, db.QueryRow(`SELECT COALESCE(group_concat('DROP TRIGGER "'||name||'";',''),'') FROM sqlite_master WHERE type='trigger'`).Scan(&drop))
	_, err = db.Exec(`PRAGMA foreign_keys=OFF; PRAGMA ignore_check_constraints=ON;` + drop)
	require.NoError(t, err)
	for _, table := range tables {
		var names, values []string
		require.NoError(t, eachRow(db, `SELECT name,type FROM pragma_table_info('`+table+`')`, func(scan func(...any) error) error {
			var name, kind string
			if err := scan(&name, &kind); err != nil {
				return err
			}
			value := "'x'"
			if name == "deleted_at" || name == "message_id" && table == "chat_start_requests" {
				value = "NULL"
			} else if name == "session_id" && table == "conversation_messages" {
				value = "'other'" // so the chat was started and never sent
			} else if strings.Contains(strings.ToUpper(kind), "INT") {
				value = "1"
			}
			names, values = append(names, `"`+name+`"`), append(values, value)
			return nil
		}))
		require.NotEmpty(t, names, table)
		_, err := db.Exec(fmt.Sprintf(`INSERT OR REPLACE INTO "%s"(%s) VALUES(%s)`, table, strings.Join(names, ","), strings.Join(values, ",")))
		require.NoError(t, err, table)
	}
	_, err = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	require.NoError(t, err)
}

// damageTableAt overwrites the first page of a table and of its indexes.
func damageTableAt(t *testing.T, dbPath, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	var size int64
	require.NoError(t, db.QueryRow(`PRAGMA page_size`).Scan(&size))
	var pages []int64
	require.NoError(t, eachRow(db, `SELECT rootpage FROM sqlite_master WHERE type IN ('table','index') AND tbl_name='`+table+`'`, func(scan func(...any) error) error {
		var page int64
		err := scan(&page)
		pages = append(pages, page)
		return err
	}))
	require.NotEmpty(t, pages, table)
	require.NoError(t, db.Close())
	file, err := os.OpenFile(dbPath, os.O_RDWR, 0)
	require.NoError(t, err)
	for _, page := range pages {
		_, err = file.WriteAt(bytes.Repeat([]byte{0xff}, int(size)), (page-1)*size)
		require.NoError(t, err)
	}
	require.NoError(t, file.Close())
}

// What decides about files and volumes must never be taken for empty when it
// cannot be read, in neither of the two databases.
func TestRestoreSnapshotNeverTakesUnreadForNothing(t *testing.T) {
	files := []string{"attachments", "chat_start_requests", "conversation_messages", "chats", "agents", "pipeline_runs", "pipeline_run_artifacts",
		"artifact_file_blobs", "memory_versions", "memory_mutations", "pages", "page_project_drafts", "page_project_revisions", "page_project_builds", "page_project_publications"}
	crews := []string{"crews", "resource_cleanup_scans"}
	db, _ := accessFixture(t)
	fillTables(t, db, append(append([]string{}, files...), crews...))
	whole, err := os.ReadFile(db)
	require.NoError(t, err)
	root := t.TempDir()
	options := SnapshotFileOptions{Storage: filepath.Join(root, "output"), Memory: filepath.Join(root, "memory"), Pages: filepath.Join(root, "pages"), MissingChecked: true}
	for _, dir := range []string{options.Storage, options.Memory, options.Pages} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	pair := func(t *testing.T) (string, string) {
		dir := t.TempDir()
		current, snapshot := filepath.Join(dir, "crewship.db"), filepath.Join(dir, "snapshot.db")
		require.NoError(t, os.WriteFile(current, whole, 0o600))
		require.NoError(t, os.WriteFile(snapshot, whole, 0o600))
		return current, snapshot
	}
	current, snapshot := pair(t)
	_, err = PlanSnapshotFiles(current, snapshot, options)
	require.NoError(t, err, "the undamaged databases")
	_, _, err = LostCrews(current, snapshot)
	require.NoError(t, err)
	used, err := UsedContainers(current)
	require.NoError(t, err)
	require.True(t, used)
	require.NoError(t, DatabaseDamage(context.Background(), current))

	for _, side := range []string{"current", "snapshot"} {
		for _, table := range append(append([]string{}, files...), crews...) {
			if side == "snapshot" && table == "resource_cleanup_scans" {
				continue // read in the current database only
			}
			t.Run(side+" "+table, func(t *testing.T) {
				current, snapshot := pair(t)
				damaged := map[string]string{"current": current, "snapshot": snapshot}[side]
				damageTableAt(t, damaged, table)
				var err error
				switch table {
				case "crews":
					_, _, err = LostCrews(current, snapshot)
				case "resource_cleanup_scans":
					_, err = UsedContainers(current)
				default:
					_, err = PlanSnapshotFiles(current, snapshot, options)
				}
				require.Error(t, err)
				require.True(t, SaysDamaged(err), "%v", err)
				require.Error(t, DatabaseDamage(context.Background(), damaged))
			})
		}
	}
}
