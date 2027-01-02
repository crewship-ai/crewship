package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/crewship-ai/crewship/internal/emailidentity"
)

// snapshotAdmins is who administers the instance once a server has started on a
// database, the way internal/api/instance_admin.go decides it.
type snapshotAdmins struct {
	active map[string]string // account id to email
	named  map[string]string // everybody with the role, also suspended accounts
	owner  bool              // CREWSHIP_OWNER_EMAIL names an active account
}

// readSnapshotAdmins applies the server's rules: the named admins; while nobody
// is named, no owner is configured and the server has not yet named anybody by
// itself, the owners of the oldest workspace. With naming off that last rule is
// left out, as on a server that has an owner nobody told us about.
func readSnapshotAdmins(ctx context.Context, db *sql.DB, ownerEmail string, naming bool) (snapshotAdmins, error) {
	result := snapshotAdmins{active: map[string]string{}, named: map[string]string{}}
	users, err := columnSet(db, "users")
	if err != nil {
		return result, err
	}
	active := "1"
	if users["suspended_at"] {
		active = "u.suspended_at IS NULL"
	}
	collect := func(into map[string]string, query string) error {
		rows, err := db.QueryContext(ctx, query) // nosemgrep: gosql-sqli — built from constants
		if err != nil {
			return fmt.Errorf("read instance administrators: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, email string
			if err := rows.Scan(&id, &email); err != nil {
				return fmt.Errorf("read instance administrators: %w", err)
			}
			into[id] = email
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read instance administrators: %w", err)
		}
		return nil
	}
	if users["instance_role"] {
		const named = `SELECT u.id,u.email FROM users u WHERE u.instance_role='ADMIN'`
		if err := collect(result.named, named); err != nil {
			return result, err
		}
		if err := collect(result.active, named+` AND `+active); err != nil {
			return result, err
		}
	}
	if ownerEmail != "" {
		id, _, err := emailidentity.LookupID(ctx, db, ownerEmail)
		if err != nil {
			return result, fmt.Errorf("find the configured instance owner: %w", err)
		}
		if id != "" {
			var count int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users u WHERE u.id=? AND `+active, id).Scan(&count); err != nil { // nosemgrep: gosql-sqli — built from constants
				return result, fmt.Errorf("read the configured instance owner: %w", err)
			}
			result.owner = count == 1
		}
		return result, nil
	}
	// Since the upgrade that reviews accounts a suspended administrator counts as
	// named. The older server saw only the active ones.
	reviews, err := columnSet(db, "account_access_reviews")
	if err != nil {
		return result, err
	}
	if len(result.active) > 0 || len(reviews) > 0 && len(result.named) > 0 || !naming {
		return result, nil
	}
	settings, err := columnSet(db, "app_settings")
	if err != nil {
		return result, err
	}
	if len(settings) > 0 {
		if err := checkAccessTable(db, "app_settings"); err != nil {
			return result, err
		}
		var done int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_settings WHERE key='instance.admin_bootstrapped'`).Scan(&done); err != nil {
			return result, fmt.Errorf("read app_settings: %w", err)
		}
		if done > 0 {
			return result, nil
		}
	}
	if err := checkAccessTable(db, "workspaces"); err != nil {
		return result, err
	}
	if len(settings) > 0 && users["suspended_at"] {
		return result, collect(result.active, `SELECT id,email FROM users WHERE id IN (`+firstAdministrators+`)`)
	}
	return result, collect(result.active, `SELECT u.id,u.email FROM workspace_members m JOIN users u ON u.id=m.user_id
		WHERE m.role='OWNER' AND `+active+` AND m.workspace_id=(
			SELECT id FROM workspaces WHERE deleted_at IS NULL ORDER BY created_at,id LIMIT 1)`)
}

// endsFirstAdministrators says that the restored copy must not let the older
// server choose the first administrators. That server does not count a suspended
// one as named, whoever suspended them, and would choose other owners instead.
func endsFirstAdministrators(current, snapshot *sql.DB, accounts reviewedAccounts) (bool, error) {
	if before, err := beforeAccountReviewsOnly(current, snapshot); err != nil || !before {
		return false, err
	}
	users, err := columnSet(snapshot, "users")
	if err != nil {
		return false, err
	}
	settings, err := columnSet(snapshot, "app_settings")
	if err != nil {
		return false, err
	}
	if !users["instance_role"] || !users["suspended_at"] || len(settings) == 0 {
		return false, nil
	}
	for _, table := range []string{"app_settings", "workspaces"} {
		if err := checkAccessTable(snapshot, table); err != nil {
			return false, err
		}
	}
	suspend := map[string]bool{}
	for _, a := range accounts {
		suspend[a.ID] = true
	}
	choice, err := readFirstChoice(context.Background(), snapshot, suspend)
	return err == nil && !choice.closed && choice.ended(), err
}

func closeFirstAdministratorsIn(path string) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := CloseFirstAdministrators(context.Background(), tx, "closed when going back to an older version"); err != nil {
		return fmt.Errorf("keep the instance administrators: %w", err)
	}
	return errors.Join(tx.Commit(), db.Close())
}

// compareAdmins adds to result what happens to the administration of the
// instance: the stored role alone says neither who the server would name by
// itself nor that nobody is left.
//
// CREWSHIP_OWNER_EMAIL belongs to the service, and this command may not have it.
// Set here, also to nothing, it counts as what the service has. Otherwise the
// comparison has to come out the same with and without an owner.
func compareAdmins(current, snapshot *sql.DB, result *SnapshotAccess) error {
	setting, confirmed := os.LookupEnv("CREWSHIP_OWNER_EMAIL")
	ownerEmail := strings.TrimSpace(setting)
	returning, err := compareAdminsFor(current, snapshot, ownerEmail, true, result)
	if err != nil {
		return err
	}
	other := returning
	if !confirmed {
		var ignored SnapshotAccess
		if other, err = compareAdminsFor(current, snapshot, "", false, &ignored); err != nil {
			return err
		}
	}
	for _, sides := range [][2]map[string]string{{returning, other}, {other, returning}} {
		for id, email := range sides[0] {
			item := fmt.Sprintf("instance administrator %q comes back", email)
			if sides[1][id] == "" {
				item += ", depending on CREWSHIP_OWNER_EMAIL of the service: run this command with the same value, or with an empty one if the service has none"
			}
			result.Returns = append(result.Returns, item)
		}
	}
	return nil
}

// compareAdminsFor returns the accounts that would administer the instance
// again, by id.
func compareAdminsFor(current, snapshot *sql.DB, ownerEmail string, naming bool, result *SnapshotAccess) (map[string]string, error) {
	ctx := context.Background()
	now, err := readSnapshotAdmins(ctx, current, ownerEmail, naming)
	if err != nil {
		return nil, fmt.Errorf("current database: %w", err)
	}
	was, err := readSnapshotAdmins(ctx, snapshot, ownerEmail, naming)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	returning := map[string]string{}
	for _, admins := range []map[string]string{was.active, was.named} {
		for id, email := range admins {
			if now.active[id] == "" && now.named[id] == "" {
				returning[id] = email
			}
		}
	}
	var left []string
	for id, email := range now.active {
		if was.active[id] == "" {
			result.Lost = append(result.Lost, fmt.Sprintf("instance administrator %q", email))
		}
		left = append(left, email)
	}
	if len(was.active) == 0 && !was.owner {
		who := "<email>"
		if len(left) > 0 {
			sort.Strings(left)
			who = left[0]
		}
		result.Notes = append(result.Notes, "After the restore nobody administers this instance, unless CREWSHIP_OWNER_EMAIL names an account on the server. Before you start it, name an administrator with the older version:\n  crewship admin instance add-admin "+who+" --local")
	}
	return returning, nil
}
