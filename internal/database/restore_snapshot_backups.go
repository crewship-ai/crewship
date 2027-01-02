package database

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// A backup plan that is due runs as soon as the server is up. Switched off or
// deleted since the snapshot, it would copy data to its destinations again and
// remove older backups.

// backupPlanFields decide when a plan runs, what it copies, where to, for whom
// what it removes and how long it waits. The name and the times that every run writes are left out.
const backupPlanFields = "cadence time_of_day weekday monthday cron_expr timezone preset scope workspace_ids contents env_mode env_cadence destinations recipient_ids keep_min keep_daily keep_weekly keep_monthly busy_wait_minutes busy_retry_minutes hold_cap_minutes stale_alert_hours"

type backupPlan struct {
	name, does string
	enabled    bool
}

func readBackupPlans(db querier) (map[string]backupPlan, error) {
	columns, err := columnSet(db, "backup_plans")
	if err != nil || len(columns) == 0 {
		return nil, err
	}
	var fields []string
	for _, field := range strings.Fields(backupPlanFields) {
		if columns[field] {
			fields = append(fields, "'"+field+"',"+field)
		}
	}
	rows, err := db.Query(`SELECT id,name,enabled<>0,json_array(` + strings.Join(fields, ",") + `) FROM backup_plans`) // nosemgrep: gosql-sqli — column names are constants
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	plans := map[string]backupPlan{}
	for rows.Next() {
		var id string
		var plan backupPlan
		if err := rows.Scan(&id, &plan.name, &plan.enabled, &plan.does); err != nil {
			return nil, err
		}
		plans[id] = plan
	}
	return plans, rows.Err()
}

// planBackups says which backup plans of the snapshot have to be switched off,
// by id, with the reason.
func planBackups(current currentWork, old map[string]backupPlan) map[string]string {
	off := map[string]string{}
	for id, was := range old {
		if !was.enabled {
			continue
		}
		is, exists := current.backups[id]
		switch {
		case current.services.unknown:
			off[id] = was.name + ": " + serviceNotReadable
		case !exists:
			off[id] = was.name + ": deleted since the snapshot"
		case !is.enabled:
			off[id] = was.name + ": switched off by a person"
		case is.does != was.does:
			off[id] = was.name + ": its time, content, destination or what it keeps changed since the snapshot"
		}
	}
	return off
}

func switchOffBackups(tx *sql.Tx, current currentWork, off map[string]string, stamp string) error {
	for id, plan := range off {
		if _, err := tx.Exec(`UPDATE backup_plans SET enabled=0,next_run_at=NULL,updated_at=? WHERE id=?`, stamp, id); err != nil {
			return fmt.Errorf("switch off backup plan %s: %w", plan, err)
		}
	}
	after, err := readBackupPlans(tx)
	if err != nil {
		return fmt.Errorf("check backup plans: %w", err)
	}
	for _, plan := range planBackups(current, after) {
		return fmt.Errorf("backup plan %s would still run", plan)
	}
	return nil
}

// switchedFeatures names the product switches that differ. They start nothing
// and give no access, so they are only pointed out.
func switchedFeatures(current, snapshot querier) ([]string, error) {
	var differ []string
	for _, kind := range []struct{ table, query string }{
		{"feature_flags", `SELECT key,enabled||'/'||percentage FROM feature_flags`},
		{"feature_flag_overrides", `SELECT f.key||' in '||w.slug,o.enabled FROM feature_flag_overrides o JOIN feature_flags f ON f.id=o.flag_id JOIN workspaces w ON w.id=o.workspace_id`},
		{"craft_application_settings", `SELECT subject,desired FROM craft_application_settings`},
	} {
		var sides [2]map[string]string
		for i, db := range []querier{current, snapshot} {
			sides[i] = map[string]string{}
			columns, err := columnSet(db, kind.table)
			if err != nil {
				return nil, err
			}
			if len(columns) == 0 {
				continue
			}
			if err := readPairs(db, kind.query, sides[i]); err != nil {
				return nil, fmt.Errorf("compare %s: %w", kind.table, err)
			}
		}
		for key, value := range sides[0] {
			if was, exists := sides[1][key]; !exists || was != value {
				differ = append(differ, key)
			}
		}
		for key := range sides[1] {
			if _, exists := sides[0][key]; !exists {
				differ = append(differ, key)
			}
		}
	}
	slices.Sort(differ)
	return slices.Compact(differ), nil
}

func readPairs(db querier, query string, into map[string]string) error {
	rows, err := db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return err
		}
		into[key] = value
	}
	return rows.Err()
}
