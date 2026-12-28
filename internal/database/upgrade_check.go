package database

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// UpgradeCheck contains only fixed labels and aggregate numbers. Never forward
// driver errors, DDL, identifiers or stored strings to the operator.
type UpgradeCheck struct {
	Blocked        bool             `json:"blocked"`
	Complete       bool             `json:"complete"`
	DatabaseBytes  uint64           `json:"database_bytes"`
	RequiredBytes  uint64           `json:"required_bytes"` // free space for the snapshot
	AvailableBytes uint64           `json:"available_bytes"`
	Findings       []UpgradeFinding `json:"findings"`
}
type UpgradeFinding struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Count    int64  `json:"count"`
	Action   string `json:"action"`
}

func (r *UpgradeCheck) add(code, severity string, count int64, action string) {
	r.Blocked = r.Blocked || severity == "conflict"
	if severity == "incomplete" {
		r.Complete = false
	}
	r.Findings = append(r.Findings, UpgradeFinding{code, severity, count, action})
}

func (r *UpgradeCheck) incomplete(code string) {
	r.add(code, "incomplete", 0, "Check the source schema and permissions, then retry on a consistent backup.")
}

const (
	rc5Version         = 20261210161005
	documentCapVersion = 20261224080000
	craftSkillVersion  = 20261224145858
	craftToolsVersion  = 20261218140810
	deckToolsVersion   = 20261224120000
	dashboardVersion   = 20261222010000
	agentAccessVersion = 20261224100000
)

// Match names as well as versions before treating any migration as applied.
func upgradeLedger(ctx context.Context, tx *sql.Tx) (map[int]bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT version,name FROM _migrations")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[int]string, len(migrations))
	for _, m := range migrations {
		names[m.version] = m.name
	}
	applied := map[int]bool{}
	for rows.Next() {
		var version int
		var name string
		if err := rows.Scan(&version, &name); err != nil {
			return nil, err
		}
		expected, known := names[version]
		if !known {
			if _, ok := supersededMigrationVersions[version]; ok {
				continue
			}
		}
		if !known {
			return nil, errors.New("migration ledger does not match this build")
		}
		if expected != name {
			return nil, versionCollision(version, name, expected)
		}
		applied[version] = true
	}
	return applied, rows.Err()
}

// CheckUpgrade reads one SQLite snapshot, including committed WAL frames.
// A missing prerequisite is not evidence that a migration will fail.
func CheckUpgrade(ctx context.Context, db *sql.DB, path string) UpgradeCheck {
	r := UpgradeCheck{Complete: true, Findings: []UpgradeFinding{}}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		r.incomplete("snapshot")
		return r
	}
	defer tx.Rollback()
	applied, err := upgradeLedger(ctx, tx)
	if err != nil || !applied[rc5Version] {
		r.incomplete("source_ledger")
		return r
	}
	checkUpgradeConflicts(ctx, tx, applied, &r)
	for _, q := range upgradeWarnings {
		if applied[q.version] {
			if condition := unconfirmedAutomation(q.code); condition != "" {
				q.query += condition
				q.code = "unconfirmed_" + q.code
			} else if q.code != "email_collisions" {
				continue
			}
		}
		// Before the ownership migration bundled skills have no workspace column.
		if q.code == "craft_candidates" && applied[20261217183356] {
			q.query = strings.ReplaceAll(q.query, "FROM skills WHERE vendor='crewship'", "FROM skills WHERE workspace_id IS NULL AND vendor='crewship'")
		}
		var n int64
		if err := tx.QueryRowContext(ctx, q.query).Scan(&n); err != nil {
			r.incomplete(q.code)
			continue
		}
		if n > 0 {
			r.add(q.code, "warning", n, q.action)
		}
	}
	// A previous suspension can leave the instance without an administrator
	// even when this upgrade changes no accounts.
	var accounts []SetupLinkAccount
	if !applied[setupLinkAccountsVersion] {
		accounts, err = SetupLinkAccounts(ctx, tx)
	}
	var administrator AdministratorSignIn
	if err == nil {
		administrator, err = administratorWarningLeft(ctx, tx, accounts)
	}
	var suspended int64
	for _, a := range accounts {
		if a.Suspend {
			suspended++
		}
	}
	if err != nil {
		r.incomplete("suspended_accounts")
	}
	timing := "After the upgrade "
	if applied[setupLinkAccountsVersion] {
		timing = "Currently, "
	}
	switch administrator {
	case NoAdministratorSignsIn:
		r.add("no_administrator_left", "warning", 1, timing+"no instance administrator can sign in. Have access to the server ready and run there: "+RestoreAccountCommand)
	case NoAdministratorNamed:
		r.add("no_administrator_left", "warning", 1, timing+"there is no instance administrator. Have access to the server ready. "+NameAdministratorAdvice)
	case AdministratorUnconfirmed:
		r.add("administrator_unconfirmed", "warning", 1, timing+"the instance administrators who are left sign in only through another service, which was not checked. Have access to the server ready. If none of them gets in, run there: "+RestoreAccountCommand)
	}
	if suspended > 0 {
		r.add("suspended_accounts", "warning", suspended, "The upgrade suspends these accounts until an instance administrator checks each person. List them first: crewship doctor setup-links")
	}
	// dbstat reports pages belonging to the journal table, excluding indexes.
	for _, q := range []struct{ code, query, action string }{
		{"journal_rows", "SELECT count(*) FROM journal_entries", "Journal entries in this snapshot."},
		{"journal_bytes", "SELECT coalesce(sum(pgsize),0) FROM dbstat WHERE name='journal_entries'", "Journal table bytes excluding secondary indexes. Rehearse index creation on a copy."},
	} {
		var n int64
		if err := tx.QueryRowContext(ctx, q.query).Scan(&n); err != nil {
			r.incomplete(q.code)
		} else {
			r.add(q.code, "info", n, q.action)
		}
	}
	checkUpgradeSpace(ctx, tx, path, &r)
	if ctx.Err() != nil {
		r.incomplete("snapshot")
	}
	return r
}

// checkUpgradeSpace counts as the upgrade itself does. The snapshot is written
// beside the database, so the space of that folder matters.
func checkUpgradeSpace(ctx context.Context, tx *sql.Tx, path string, r *UpgradeCheck) {
	size, need, err := snapshotRoom(ctx, tx)
	if err == nil {
		_, err = os.Stat(path)
	}
	var free int64
	if err == nil {
		free, err = freeBytes(filepath.Dir(path))
	}
	if err != nil {
		r.incomplete("storage")
		return
	}
	r.DatabaseBytes, r.RequiredBytes, r.AvailableBytes = uint64(size), uint64(need), uint64(free)
	switch {
	case free < need:
		r.add("snapshot_space", "warning", 1, "The upgrade will not start: its snapshot needs the size of the database and 16 MiB. Free more than that, also for WAL growth, temporary indexes and one more temporary copy after an interrupted start.")
	case free < need+size:
		r.add("snapshot_space_restart", "warning", 1, "There is room for one snapshot only. If the first start is interrupted right after it, the next start needs room for one more temporary copy of the whole database. Allow space for WAL growth and temporary indexes too.")
	}
}

func checkUpgradeConflicts(ctx context.Context, tx *sql.Tx, applied map[int]bool, r *UpgradeCheck) {
	if !applied[20261219091006] {
		// Keep the exact matching rules of migrationCraftWorkbookProposals.
		const old = "CHECK(length(content) BETWEEN 1 AND 33554432)"
		const widened = "CHECK(length(content) BETWEEN 1 AND 33554432 OR (application_id='gridcraft' AND typeof(content)='blob' AND length(content) BETWEEN 33554433 AND 268435456 AND substr(content,1,2)=X'504B'))"
		ddl, err := tableCreateSQL(ctx, tx, "craft_native_proposals")
		if err != nil {
			r.incomplete("workbook_check")
		} else if !strings.Contains(ddl, widened) && strings.Count(ddl, old) != 1 {
			r.add("workbook_check", "conflict", 1, "Validate the proposal content CHECK on a copy before migration 20261219091006.")
		}
	}
	if !applied[20261224085000] {
		// Check only the references that the pending INSERT will enforce.
		var count, bad int64
		err := tx.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE
 NOT EXISTS(SELECT 1 FROM pages WHERE id=d.page_id) OR
 NOT EXISTS(SELECT 1 FROM workspaces WHERE id=d.workspace_id) OR
 NOT EXISTS(SELECT 1 FROM crews WHERE id=d.crew_id) OR
 (d.attachment_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM attachments WHERE id=d.attachment_id)) OR
 (d.created_by IS NOT NULL AND NOT EXISTS(SELECT 1 FROM users WHERE id=d.created_by)))
 FROM crew_shared_documents d`).Scan(&count, &bad)
		if err != nil {
			r.incomplete("shared_documents")
		} else {
			r.add("shared_documents", "info", count, "Compare document counts, links and hashes after the rehearsal.")
			if bad > 0 {
				r.add("shared_document_links", "conflict", bad, "Resolve missing shared document parents before migration 20261224085000.")
			}
		}
	}
}

// Only proven conflicts stop startup. The optional CLI checks can scan large
// histories and must not extend the critical path of a normal server boot.
func guardUpgrade(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err == nil {
		defer tx.Rollback()
		var applied map[int]bool
		applied, err = upgradeLedger(ctx, tx)
		if err == nil {
			if !applied[rc5Version] {
				return nil
			}
			r := UpgradeCheck{Complete: true}
			checkUpgradeConflicts(ctx, tx, applied, &r)
			if r.Blocked {
				return errors.New("upgrade conflict: run crewship db upgrade-check before migrating")
			}
			if r.Complete {
				return nil
			}
		}
	}
	if logger != nil {
		logger.Warn("upgrade check incomplete, continuing with migration checks")
	}
	return nil
}
