package database

import (
	"database/sql"
	"fmt"
	"net/url"
)

// LostCrew is a crew that works today and that the snapshot does not have, or
// has as deleted. The older server deletes the volumes of such a crew.
type LostCrew struct{ ID, Slug string }

// LostCrews also returns the IDs of all crews of the current database.
func LostCrews(dbPath, snapshotPath string) (lost []LostCrew, all []string, err error) {
	read := func(path, query string, row func(id, slug string, live bool)) error {
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: query}).String())
		if err != nil {
			return err
		}
		defer db.Close()
		columns, err := columnsOf(db, "crews")
		if err != nil || len(columns) == 0 {
			return err
		}
		deleted := "NULL"
		if columns["deleted_at"] {
			deleted = "deleted_at"
		}
		return eachRow(db, `SELECT id,slug,`+deleted+` IS NULL FROM crews ORDER BY slug,id`, func(scan func(...any) error) error { // nosemgrep: gosql-sqli — the column is a constant
			var id, slug string
			var live bool
			if err := scan(&id, &slug, &live); err != nil {
				return err
			}
			row(id, slug, live)
			return nil
		})
	}
	kept := map[string]bool{}
	if err := read(snapshotPath, "mode=ro&immutable=1", func(id, _ string, live bool) { kept[id] = live }); err != nil {
		return nil, nil, fmt.Errorf("crews of the snapshot: %w", err)
	}
	if err := read(currentPath(dbPath), currentQuery(dbPath), func(id, slug string, live bool) {
		all = append(all, id)
		if live && !kept[id] {
			lost = append(lost, LostCrew{ID: id, Slug: slug})
		}
	}); err != nil {
		return nil, nil, fmt.Errorf("crews of the current database: %w", err)
	}
	return lost, all, nil
}

// UsedContainers reports whether a server with this database ever looked for
// Docker or Podman. Such a server records every scan, also a failed one. One
// that was started without containers never does.
func UsedContainers(dbPath string) (bool, error) {
	db, err := sql.Open("sqlite", readCurrent(dbPath))
	if err != nil {
		return false, err
	}
	defer db.Close()
	columns, err := columnsOf(db, "resource_cleanup_scans")
	if err != nil {
		return false, err
	}
	if len(columns) == 0 {
		return true, nil // from before the record, so nobody can say
	}
	var used bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM resource_cleanup_scans)`).Scan(&used)
	return used, err
}
