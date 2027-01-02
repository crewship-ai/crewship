package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// decidingTables are tables that snapshotTables calls a record or a known
// limit, and that the restore reads all the same: for the way back, for files,
// for volumes or for unfinished work.
const decidingTables = `_migrations _upgrade_attempts sqlite_sequence account_access_reviews artifact_file_blobs chat_start_requests conversation_messages craft_application_settings
	feature_flag_overrides feature_flags inbox_items memory_mutations memory_versions page_project_builds page_project_drafts
	page_project_publications page_project_revisions pipeline_run_artifacts pipeline_run_idempotency pipeline_versions plans projects
	private_artifact_chat_repairs private_artifact_chat_repair_people private_artifact_chat_repair_runs resource_cleanup_scans skills`

// DamageError says that a check of a database found damage. A query can work
// all the same: a damaged index leaves rows out without an error.
type DamageError struct {
	Snapshot bool   // the snapshot, not the current database
	Table    string // empty when it belongs to no single table
	Problem  string
}

func (e *DamageError) Error() string {
	name := "the current database"
	if e.Snapshot {
		name = "the snapshot"
	}
	if e.Table != "" {
		name = e.Table + " in " + name
	}
	return name + " is damaged: " + e.Problem
}

// integrityProblem runs the full integrity_check, which also compares indexes
// with their tables. Empty means that nothing is wrong.
func integrityProblem(ctx context.Context, db *sql.DB) (string, error) {
	var found string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check(1)`).Scan(&found); err != nil {
		if SaysDamaged(err) {
			return err.Error(), nil
		}
		return "", err
	}
	if found = strings.TrimSpace(found); found == "ok" {
		return "", nil
	}
	return found, nil
}

// wholeDatabase returns an error unless the full check of the database passes.
func wholeDatabase(ctx context.Context, db *sql.DB, snapshot bool) error {
	problem, err := integrityProblem(ctx, db)
	if err != nil {
		return fmt.Errorf("check the database: %w", err)
	}
	if problem != "" {
		return &DamageError{Snapshot: snapshot, Problem: problem}
	}
	return nil
}

// wholeCopy is the check that a restore makes of a snapshot. An upgrade makes it
// before it relies on one.
func wholeCopy(ctx context.Context, path string) error {
	db, err := openSnapshotFile(path)
	if err != nil {
		return err
	}
	defer db.Close()
	return wholeDatabase(ctx, db, true)
}

// integrityLines is how many problems are read. A longer list is not complete,
// so it proves nothing.
const integrityLines = 1000

// The forms of a problem that name what is damaged. SQLite has others, such as
// a page that belongs to nothing. Those are not taken for damage of one table.
var (
	damagedTree  = regexp.MustCompile(`^Tree (\d+) page `)
	damagedIndex = regexp.MustCompile(`^(?:row -?\d+ missing from|wrong # of entries in|non-unique entry in|rowid not at end-of-record for row -?\d+ of) index (.+)$`)
	damagedValue = regexp.MustCompile(`^(?:NULL|NUMERIC|TEXT|non-[A-Z]+) value in (.+)\.[^.]+$`)
	damagedCheck = regexp.MustCompile(`^CHECK constraint failed in (.+)$`)
)

// damagedSideTables checks the current database. Every problem has to belong to
// a table that decides nothing about the restore; those are returned by name.
// Anything else is an error: damage in another table or outside of every table,
// a problem of an unknown form, and a list that may not be complete.
func damagedSideTables(db *sql.DB) ([]string, error) {
	var problems []string
	if err := eachRow(db, fmt.Sprintf(`PRAGMA integrity_check(%d)`, integrityLines), func(scan func(...any) error) error {
		var text string
		err := scan(&text)
		for _, line := range strings.Split(text, "\n") { // one row can have several
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "*** in database ") {
				problems = append(problems, line)
			}
		}
		return err
	}); err != nil {
		if SaysDamaged(err) {
			return nil, &DamageError{Problem: err.Error()}
		}
		return nil, fmt.Errorf("check the current database: %w", err)
	}
	if len(problems) == 1 && problems[0] == "ok" {
		return nil, nil
	}
	if len(problems) == 0 {
		return nil, errors.New("check the current database: no answer")
	}
	if len(problems) >= integrityLines {
		return nil, &DamageError{Problem: "too many problems to list, the first is: " + problems[0]}
	}
	owners, roots := map[string]string{}, map[string]string{}
	if err := eachRow(db, `SELECT type,name,tbl_name,rootpage FROM sqlite_master WHERE type IN ('table','index')`, func(scan func(...any) error) error {
		var kind, name, table, root string
		err := scan(&kind, &name, &table, &root)
		owners[kind+" "+name] = table
		if root != "0" { // a virtual table has none
			roots[root] = table
		}
		return err
	}); err != nil {
		return nil, fmt.Errorf("check the current database: %w", err)
	}
	classes, deciding := snapshotTables(), strings.Fields(decidingTables)
	var side []string
	for _, problem := range problems {
		table := ""
		if found := damagedTree.FindStringSubmatch(problem); found != nil {
			table = roots[found[1]]
		} else if found := damagedIndex.FindStringSubmatch(problem); found != nil {
			table = owners["index "+found[1]]
		} else if found := damagedValue.FindStringSubmatch(problem); found != nil {
			table = owners["table "+found[1]]
		} else if found := damagedCheck.FindStringSubmatch(problem); found != nil {
			table = owners["table "+found[1]]
		}
		class := classes[table].class
		if class != tableNoAccess && class != tableLimit || slices.Contains(deciding, table) {
			return nil, &DamageError{Table: table, Problem: problem}
		}
		side = append(side, table)
	}
	slices.Sort(side)
	return slices.Compact(side), nil
}

// sqliteTables are the tables that belong to SQLite. Another one that it could
// make some day is as unknown as any other.
const sqliteTables = "sqlite_sequence sqlite_stat1 sqlite_stat4"

// knownTables returns an error when the database has a table that nobody has
// said anything about: it could decide who gets in.
func knownTables(db *sql.DB) error {
	classes := snapshotTables()
	var unknown []string
	if err := eachRow(db, `SELECT name FROM sqlite_master WHERE type='table' ORDER BY name`, func(scan func(...any) error) error {
		var name string
		err := scan(&name)
		if _, ok := classes[name]; !ok && !slices.Contains(strings.Fields(sqliteTables), name) {
			unknown = append(unknown, name)
		}
		return err
	}); err != nil {
		return err
	}
	if len(unknown) > 0 {
		return fmt.Errorf("there are tables this version does not know: %s", strings.Join(unknown, ", "))
	}
	return nil
}
