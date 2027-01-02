package database

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
)

// An older server deletes by the retention windows of the snapshot as soon as
// it starts, and it does not ask the holds. A window that was made longer or
// switched off since would delete what is kept today, so the copy gets the
// longer of both, as each version reads its own setting.

// retentionMax is the longest window a server can compute. More days overflow
// there, and it deletes everything instead of nothing.
const retentionMax = 106751

// retentionWindow is one kind of data that a server deletes by age. Zero days
// mean that it is kept forever.
type retentionWindow struct {
	Key, data string
	column    string // of workspaces; empty when it is a row of retention_settings
	inJSON    bool   // the column is a document, and Key is one of its keys
	zero      bool   // zero in the column means forever, not the default
	// Now and RC5 are what the versions use when nothing is set.
	Now, RC5 int
}

// RetentionWindows are the windows of internal/retention, which cannot be
// imported here. A test there compares them.
var RetentionWindows = []retentionWindow{
	{Key: "routine_runs_days", data: "Routine runs", column: "run_retention_days", Now: 90, RC5: 90},
	{Key: "approvals_days", data: "Approvals", column: "approvals_retention_days", zero: true, Now: 90, RC5: 90},
	{Key: "audit_days", data: "Audit log", column: "audit_log_retention_days", zero: true},
	{Key: "credential_audit_days", data: "Credential audit", column: "credential_audit_retention_days", zero: true, Now: 90, RC5: 90},
	{Key: "memory_versions_days", data: "Memory version history", column: "memory_config", inJSON: true, Now: 30, RC5: 30},
	{Key: "page_panel_data_days", data: "Page data", column: "page_retention_days", Now: 7, RC5: 7},
	{Key: "inbox_days", data: "Inbox items", zero: true},
	{Key: "chats_days", data: "Chats", zero: true},
	{Key: "keeper_decisions_days", data: "Keeper decisions", zero: true},
}

// memoryRetentionKey is the only key of memory_config that is read or changed.
const memoryRetentionKey = "versions_retention_days"

// SnapshotRetention is a window that differs. Zero days mean forever.
type SnapshotRetention struct {
	Workspace string `json:"workspace"`
	Data      string `json:"data"`
	Today     int    `json:"days_today"`
	Snapshot  int    `json:"days_in_snapshot"`
	Restored  int    `json:"days_restored"`
}

func (r SnapshotRetention) String() string {
	days := func(n int) string {
		if n == 0 {
			return "forever"
		}
		return fmt.Sprintf("%d days", n)
	}
	line := fmt.Sprintf("%s: %s: %s today, %s after the restore", r.Workspace, r.Data, days(r.Today), days(r.Restored))
	if r.Restored != r.Snapshot {
		line += fmt.Sprintf(" (%s in the snapshot)", days(r.Snapshot))
	}
	return line
}

type workspaceRetention struct {
	name string // with the slug, which the command to change a time takes
	days map[string]int
}

// readRetention reads how long every workspace keeps each kind of data. The
// second result has the windows this database has no column for.
func readRetention(db querier, old bool) (map[string]workspaceRetention, map[string]bool, error) {
	columns, err := columnSet(db, "workspaces")
	if err != nil || len(columns) == 0 {
		return nil, nil, err
	}
	selected := []string{"id"}
	for _, name := range []string{"name", "slug"} {
		if columns[name] {
			selected = append(selected, "COALESCE("+name+",'')")
		} else {
			selected = append(selected, "''")
		}
	}
	absent := map[string]bool{}
	for _, window := range RetentionWindows {
		switch {
		case window.column == "":
		case columns[window.column]:
			selected = append(selected, window.column)
		default:
			absent[window.Key] = true
			selected = append(selected, "NULL")
		}
	}
	rows, err := db.Query(`SELECT ` + strings.Join(selected, ",") + ` FROM workspaces`) // nosemgrep: gosql-sqli — column names are constants
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	all := map[string]workspaceRetention{}
	for rows.Next() {
		var id, slug string
		is := workspaceRetention{days: map[string]int{}}
		numbers := make([]sql.NullInt64, len(RetentionWindows))
		var document sql.NullString
		into := []any{&id, &is.name, &slug}
		for i, window := range RetentionWindows {
			switch {
			case window.inJSON:
				into = append(into, &document)
			case window.column != "":
				into = append(into, &numbers[i])
			}
		}
		if err := rows.Scan(into...); err != nil {
			return nil, nil, err
		}
		if is.name == "" {
			is.name = cmp.Or(slug, id)
		} else if slug != "" && slug != is.name {
			is.name += " (" + slug + ")"
		}
		for i, window := range RetentionWindows {
			if window.inJSON {
				numbers[i] = memoryRetention(document.String)
			}
			is.days[window.Key] = window.effective(numbers[i], old)
		}
		all[id] = is
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	if columns, err = columnSet(db, "retention_settings"); err != nil || len(columns) == 0 {
		return all, absent, err
	}
	settings, err := db.Query(`SELECT workspace_id,key,days FROM retention_settings`)
	if err != nil {
		return nil, nil, err
	}
	defer settings.Close()
	for settings.Next() {
		var id, key string
		var days sql.NullInt64
		if err := settings.Scan(&id, &key, &days); err != nil {
			return nil, nil, err
		}
		for _, window := range RetentionWindows {
			if window.column == "" && window.Key == key && all[id].days != nil {
				all[id].days[key] = window.effective(days, old)
			}
		}
	}
	return all, absent, settings.Err()
}

func (w retentionWindow) effective(set sql.NullInt64, old bool) int {
	switch {
	case set.Valid && set.Int64 > retentionMax:
		return retentionMax + 1
	case set.Valid && set.Int64 > 0:
		return int(set.Int64)
	case set.Valid && w.zero:
		return 0
	case old:
		return w.RC5
	default:
		return w.Now
	}
}

// memoryRetention reads the key as the servers do: a positive number, rounded
// up. Anything else is not set.
func memoryRetention(document string) sql.NullInt64 {
	var config map[string]any
	if json.Unmarshal([]byte(document), &config) != nil {
		return sql.NullInt64{}
	}
	days, ok := config[memoryRetentionKey].(float64)
	if !ok || days <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(math.Ceil(min(days, retentionMax+1))), Valid: true}
}

func longerRetention(a, b int) int {
	if a == 0 || b == 0 {
		return 0
	}
	return max(a, b)
}

// retentionChange is a window that has to be longer in the copy.
type retentionChange struct {
	workspace string
	window    retentionWindow
	days      int
}

// planRetention compares the windows of the workspaces that exist today. It
// fails when the version of the snapshot cannot keep the longer window.
func planRetention(current map[string]workspaceRetention, snapshot querier) ([]SnapshotRetention, []retentionChange, error) {
	old, absent, err := readRetention(snapshot, true)
	if err != nil {
		return nil, nil, fmt.Errorf("retention in the snapshot: %w", err)
	}
	var differ []SnapshotRetention
	var changes []retentionChange
	for id, was := range old {
		is, exists := current[id]
		if !exists {
			continue
		}
		for _, window := range RetentionWindows {
			today, before := is.days[window.Key], was.days[window.Key]
			// Before comparing: different times over the limit read as the same one.
			if today > retentionMax || before > retentionMax {
				return nil, nil, fmt.Errorf("the retention of %s in %s is more than %d days, and a server cannot count that far. Set a shorter time or forever first", window.data, is.name, retentionMax)
			}
			if today == before {
				continue
			}
			after := longerRetention(today, before)
			if after != before {
				if absent[window.Key] || (after == 0 && !window.zero) {
					return nil, nil, fmt.Errorf("the version of the snapshot cannot keep %s in %s as long as today", window.data, is.name)
				}
				changes = append(changes, retentionChange{id, window, after})
			}
			differ = append(differ, SnapshotRetention{Workspace: is.name, Data: window.data, Today: today, Snapshot: before, Restored: after})
		}
	}
	slices.SortFunc(differ, func(a, b SnapshotRetention) int { return strings.Compare(a.String(), b.String()) })
	return differ, changes, nil
}

// keepLongerRetention writes the longer windows into the copy and reads them
// back. Every other setting stays as it is in the snapshot.
func keepLongerRetention(tx *sql.Tx, current map[string]workspaceRetention, changes []retentionChange, stamp string) error {
	for _, change := range changes {
		var err error
		switch window := change.window; {
		case window.inJSON:
			// json_set leaves the other keys alone. A document that is not an
			// object is refused, as writing the key would lose what it holds.
			_, err = tx.Exec(`UPDATE workspaces SET memory_config=json_set(CASE WHEN trim(COALESCE(memory_config,'')) IN ('','null') THEN '{}' ELSE memory_config END,'$.`+memoryRetentionKey+`',?) WHERE id=?`, change.days, change.workspace)
		case window.column != "":
			_, err = tx.Exec(`UPDATE workspaces SET `+window.column+`=? WHERE id=?`, change.days, change.workspace) // nosemgrep: gosql-sqli — column names are constants
		default:
			// A row that is not there keeps the data forever, so there is one.
			var days any
			if change.days > 0 {
				days = change.days
			}
			_, err = tx.Exec(`UPDATE retention_settings SET days=?,updated_at=? WHERE workspace_id=? AND key=?`, days, stamp, change.workspace, window.Key)
		}
		if err != nil {
			return fmt.Errorf("keep the retention of %s: %w", change.window.data, err)
		}
	}
	_, left, err := planRetention(current, tx)
	if err != nil {
		return err
	}
	for _, change := range left {
		return fmt.Errorf("the retention of %s would still be shorter than today", change.window.data)
	}
	return nil
}

// WorkspaceRetention is how long one workspace keeps each kind of data, as the
// restore reads it. Zero days mean forever.
func WorkspaceRetention(db *sql.DB, workspace string) (map[string]int, error) {
	all, _, err := readRetention(db, false)
	return all[workspace].days, err
}
