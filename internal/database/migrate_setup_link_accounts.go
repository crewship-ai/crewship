package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/crewship-ai/crewship/internal/emailidentity"
)

const setupLinkAccountsVersion = 20261227210000

// AccountReviewReason is the users.suspended_reason this upgrade writes. An
// older version shows it to an administrator as it is. The text also marks who
// suspended the account, so it never changes and nobody else may give it.
const AccountReviewReason = "Suspended by the upgrade: a workspace may have received the first sign-in link of this account. Check the person, then renew their access."

// OtherwiseSuspended holds for a user whom somebody suspended, not this
// upgrade. The upgrade keeps their reason, and a later suspension writes its
// own. Settling a review never lifts it, and an unknown reason counts as one.
const OtherwiseSuspended = `(suspended_at IS NOT NULL AND COALESCE(suspended_reason,'')<>'` + AccountReviewReason + `')`

// RestoreAccountCommand gives one person access again on the server itself.
const RestoreAccountCommand = "crewship admin reset-password --email <email> --restore-access --local"

// NameAdministratorAdvice is for a server without any instance administrator.
const NameAdministratorAdvice = "Renewed access does not make anybody one. Check a person, stop the server and run on this machine: " + NameAdministratorCommand + ". If their account is suspended, run also: " + RestoreAccountCommand

const createAccountReviews = `CREATE TABLE account_access_reviews (
	user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	result TEXT NOT NULL CHECK(result IN ('suspended','listed')),
	evidence TEXT NOT NULL CHECK(evidence IN ('workspace_link','administrator_link','unrecorded')),
	created_at TEXT NOT NULL,
	resolved_at TEXT,
	resolved_by TEXT,
	resolution TEXT CHECK(resolution IN ('renewed','kept'))
)`

// What is known about where the first sign-in link of an account went.
const (
	LinkToWorkspace     = "workspace_link"     // somebody adding a member received it
	LinkToAdministrator = "administrator_link" // only an instance administrator did
	LinkUnrecorded      = "unrecorded"         // a membership has no record of how it began
)

// SetupLinkAccount is an account whose first sign-in link may have reached
// somebody other than its person.
type SetupLinkAccount struct {
	UserID        string   `json:"user_id" yaml:"user_id"`
	Email         string   `json:"email" yaml:"email"`
	Evidence      string   `json:"evidence" yaml:"evidence"`
	Suspend       bool     `json:"suspend" yaml:"suspend"` // the upgrade suspends it, else it is only listed
	Administrator bool     `json:"instance_administrator" yaml:"instance_administrator"`
	Workspaces    []string `json:"workspaces" yaml:"workspaces"` // every workspace it is known to have been in
	suspended     bool
}

type rowQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// SetupLinkAccounts reads which accounts the upgrade to this version suspends
// and which it lists. It changes nothing and also reads an older database.
//
// Versions up to now handed the link that sets the first password to whoever
// added the person to a workspace. That is harmless while the account can reach
// nothing else, so an account is suspended when it can be used, is known to
// have been in two or more workspaces, and either such a link is on record or
// one of its memberships has no record of how it began.
func SetupLinkAccounts(ctx context.Context, q emailidentity.Querier) ([]SetupLinkAccount, error) {
	tables := map[string]bool{}
	if err := eachPair(ctx, q, `SELECT name,'' FROM sqlite_master WHERE type='table'`, func(name, _ string) { tables[name] = true }); err != nil {
		return nil, err
	}
	places, began := map[[2]string]bool{}, map[[2]string]bool{} // person, workspace
	toWorkspace, toAdministrator := map[string]bool{}, map[string]bool{}
	founders, added := map[[2]string]bool{}, map[[2]string]bool{}
	in := func(sets ...map[[2]string]bool) func(string, string) {
		return func(user, workspace string) {
			for _, set := range sets {
				set[[2]string{user, workspace}] = true
			}
		}
	}
	const subject = `json_extract(CASE WHEN json_valid(payload) THEN payload ELSE '{}' END,'$.subject_user_id')`
	const link = `json_extract(CASE WHEN json_valid(payload) THEN payload ELSE '{}' END,'$.setup_link_issued')`
	for _, step := range []struct {
		table, query string
		found        func(user, workspace string)
	}{
		{"workspace_members", `SELECT user_id,workspace_id FROM workspace_members`, in(places)},
		// Older records do not name the founder. It is the owner who joined in the
		// very moment the workspace was made, if nobody else did: times have whole
		// seconds and an owner can be replaced, so with two it could be either.
		{"workspace_members", `SELECT m.user_id,m.workspace_id FROM workspace_members m JOIN workspaces w ON w.id=m.workspace_id
			WHERE m.role='OWNER' AND m.created_at=w.created_at AND NOT EXISTS(SELECT 1 FROM workspace_members o
				WHERE o.workspace_id=m.workspace_id AND o.user_id<>m.user_id AND o.created_at=m.created_at)`, in(founders)},
		{"journal_entries", `SELECT ` + subject + `,workspace_id FROM journal_entries WHERE entry_type IN
			('member.added','member.removed','member.role_changed','member.access_changed','member.capabilities_changed')`, in(places)},
		{"journal_entries", `SELECT ` + subject + `,workspace_id FROM journal_entries WHERE entry_type='member.owner_created'`, in(places, began)},
		// Whoever somebody added did not make the workspace.
		{"journal_entries", `SELECT ` + subject + `,workspace_id FROM journal_entries WHERE entry_type='member.added'`, in(added)},
		// An event that does not say whether there was a link proves nothing.
		{"journal_entries", `SELECT ` + subject + `,workspace_id FROM journal_entries WHERE entry_type='member.added' AND ` + link + `=0`, in(began)},
		{"journal_entries", `SELECT ` + subject + `,workspace_id FROM journal_entries WHERE entry_type='member.added' AND ` + link + `=1`,
			func(user, workspace string) {
				toWorkspace[user] = true
				in(began)(user, workspace)
			}},
		{"workspace_invitations", `SELECT u.id,i.workspace_id FROM workspace_invitations i JOIN users u ON lower(u.email)=lower(i.email)
			WHERE i.accepted_at IS NOT NULL`, in(places, began)},
		// Only an instance administrator could write these at the time.
		{"instance_audit_logs", `SELECT entity_id,target_workspace_id FROM instance_audit_logs WHERE action='instance.member_added'`, in(places, began)},
		{"instance_audit_logs", `SELECT entity_id,target_workspace_id FROM instance_audit_logs
			WHERE action IN ('instance.member_removed','instance.member_role_changed')`, in(places)},
		{"instance_audit_logs", `SELECT entity_id,'' FROM instance_audit_logs WHERE action='instance.setup_link_issued'`,
			func(user, _ string) { toAdministrator[user] = true }},
	} {
		if !tables[step.table] {
			continue
		}
		if err := eachPair(ctx, q, step.query, step.found); err != nil {
			return nil, fmt.Errorf("read %s: %w", step.table, err)
		}
	}
	for place := range founders {
		began[place] = began[place] || !added[place]
	}
	of, unrecorded := map[string][]string{}, map[string]bool{}
	for place := range places {
		if place[0] == "" || place[1] == "" {
			continue
		}
		of[place[0]] = append(of[place[0]], place[1])
		unrecorded[place[0]] = unrecorded[place[0]] || !began[place]
	}

	// This includes the "!" that a return to an older version leaves on accounts
	// under review (restore_snapshot_accounts.go): the next upgrade lists them again.
	usable := `COALESCE(u.hashed_password,'')<>''`
	for _, way := range []struct{ table, query string }{
		{"accounts", `SELECT 1 FROM accounts a WHERE a.userId=u.id`},
		{"user_sessions", `SELECT 1 FROM user_sessions s WHERE s.user_id=u.id AND s.revoked_at IS NULL AND julianday(s.expires_at)>julianday('now')`},
		{"cli_tokens", `SELECT 1 FROM cli_tokens t WHERE t.user_id=u.id AND t.revoked_at IS NULL`},
	} {
		if tables[way.table] {
			usable += ` OR EXISTS(` + way.query + `)`
		}
	}
	columns := map[string]bool{}
	if err := eachPair(ctx, q, `SELECT name,'' FROM pragma_table_info('users')`, func(name, _ string) { columns[name] = true }); err != nil {
		return nil, err
	}
	admin, suspended := `0`, `0`
	if columns["instance_role"] {
		admin = `COALESCE(u.instance_role,'')='ADMIN'`
	}
	if columns["suspended_at"] {
		suspended = `u.suspended_at IS NOT NULL`
	}
	ownerID, _, err := ConfiguredInstanceOwner(ctx, q)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT u.id,u.email,`+admin+`,`+suspended+` FROM users u WHERE `+usable+` ORDER BY u.email,u.id`) // nosemgrep: gosql-sqli — built from constants
	if err != nil {
		return nil, fmt.Errorf("read users: %w", err)
	}
	defer rows.Close()
	found := []SetupLinkAccount{}
	for rows.Next() {
		var a SetupLinkAccount
		if err := rows.Scan(&a.UserID, &a.Email, &a.Administrator, &a.suspended); err != nil {
			return nil, err
		}
		a.Administrator = a.Administrator || ownerID != "" && a.UserID == ownerID
		a.Workspaces = of[a.UserID]
		slices.Sort(a.Workspaces)
		switch {
		case toWorkspace[a.UserID]:
			a.Evidence = LinkToWorkspace
		case unrecorded[a.UserID]:
			a.Evidence = LinkUnrecorded
		case toAdministrator[a.UserID]:
			a.Evidence = LinkToAdministrator
		default:
			continue
		}
		a.Suspend = a.Evidence != LinkToAdministrator && len(a.Workspaces) > 1
		found = append(found, a)
	}
	return found, rows.Err()
}

func eachPair(ctx context.Context, q rowQuerier, query string, found func(a, b string)) error {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var a, b sql.NullString
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		found(a.String, b.String)
	}
	return rows.Err()
}

// AdministratorSignIn says whether an instance administrator can sign in.
type AdministratorSignIn string

const (
	NoAccounts               AdministratorSignIn = "no_accounts" // initial setup has not created a user yet
	AdministratorSignsIn     AdministratorSignIn = "yes"
	AdministratorUnconfirmed AdministratorSignIn = "unconfirmed" // only through another service, which nobody asked
	NoAdministratorSignsIn   AdministratorSignIn = "no"
	NoAdministratorNamed     AdministratorSignIn = "none_named" // and nobody will be: renewed access does not help
)

// AdministratorLeft says who can still let people in once the upgrade has
// suspended these accounts.
func AdministratorLeft(ctx context.Context, q emailidentity.Querier, accounts []SetupLinkAccount) (AdministratorSignIn, error) {
	// Bootstrap commits the first user and workspace ownership together.
	// An existing user without a workspace still needs an access check.
	var hasUsers bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users)").Scan(&hasUsers); err != nil {
		return "", err
	}
	if !hasUsers {
		return NoAccounts, nil
	}
	out := map[string]bool{}
	for _, a := range accounts {
		out[a.UserID] = a.Suspend
	}
	ownerID, configured, err := ConfiguredInstanceOwner(ctx, q)
	if err != nil {
		return "", err
	}
	choice, err := readFirstChoice(ctx, q, out)
	if err != nil {
		return "", err
	}
	next := []byte("[]")
	if !configured && !choice.ended() {
		if next, err = json.Marshal(choice.left); err != nil {
			return "", err
		}
	}
	// "!" is no hash of any password (restore_snapshot_accounts.go).
	rows, err := q.QueryContext(ctx, `SELECT id,COALESCE(hashed_password,'') NOT IN ('','!') AS password FROM users
		WHERE suspended_at IS NULL AND (password OR EXISTS(SELECT 1 FROM accounts WHERE userId=users.id))
		AND (instance_role='ADMIN' OR (?1<>'' AND id=?1) OR id IN (SELECT value FROM json_each(?2)))`, ownerID, string(next))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	left := NoAdministratorSignsIn
	for rows.Next() {
		var id string
		var password bool
		if err := rows.Scan(&id, &password); err != nil {
			return "", err
		}
		switch {
		case out[id]:
		case password:
			left = AdministratorSignsIn
		case left == NoAdministratorSignsIn:
			left = AdministratorUnconfirmed
		}
	}
	if left == NoAdministratorSignsIn && !configured && !choice.named && choice.ended() {
		left = NoAdministratorNamed
	}
	return left, rows.Err()
}

// AdministratorWarning keeps the external sign-in caveat for instances where
// someone needs an administrator to lift a current or upcoming suspension.
// Keep the sign-in status itself available to structured doctor output.
func AdministratorWarning(ctx context.Context, q emailidentity.Querier, status AdministratorSignIn, accounts []SetupLinkAccount) (AdministratorSignIn, error) {
	if status != AdministratorUnconfirmed || slices.ContainsFunc(accounts, func(a SetupLinkAccount) bool { return a.Suspend }) {
		return status, nil
	}
	var suspended bool
	if err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE suspended_at IS NOT NULL)").Scan(&suspended); err != nil {
		return "", err
	}
	if !suspended {
		return "", nil
	}
	return status, nil
}

func administratorWarningLeft(ctx context.Context, q emailidentity.Querier, accounts []SetupLinkAccount) (AdministratorSignIn, error) {
	status, err := AdministratorLeft(ctx, q, accounts)
	if err != nil {
		return "", err
	}
	return AdministratorWarning(ctx, q, status, accounts)
}

// migrationSetupLinkAccounts suspends the accounts that SetupLinkAccounts
// names and keeps the list for an instance administrator. A suspended account
// has no sessions and no CLI tokens. It stays suspended until somebody checks
// the person and renews its access, which also replaces its sign-in.
func migrationSetupLinkAccounts(ctx context.Context, tx *sql.Tx, logger *slog.Logger) error {
	accounts, err := SetupLinkAccounts(ctx, tx)
	if err != nil {
		return fmt.Errorf("setup link accounts: %w", err)
	}
	administrator, err := administratorWarningLeft(ctx, tx, accounts)
	if err != nil {
		return fmt.Errorf("setup link accounts: %w", err)
	}
	suspend := map[string]bool{}
	for _, a := range accounts {
		suspend[a.UserID] = a.Suspend
	}
	if err := settleFirstAdministrators(ctx, tx, suspend); err != nil {
		return fmt.Errorf("setup link accounts: %w", err)
	}
	if _, err := tx.ExecContext(ctx, createAccountReviews); err != nil {
		return err
	}
	now, suspended := time.Now().UTC().Format(time.RFC3339), 0
	for _, a := range accounts {
		result := "listed"
		if a.Suspend {
			result = "suspended"
			suspended++
			for _, change := range []string{
				`UPDATE users SET suspended_at=COALESCE(suspended_at,?1),suspended_reason=CASE WHEN suspended_at IS NULL THEN '` + AccountReviewReason + `' ELSE suspended_reason END,access_revoked_at=?1 WHERE id=?2`,
				`UPDATE user_sessions SET revoked_at=?1,revoked_reason='admin_revoke' WHERE user_id=?2 AND revoked_at IS NULL`,
				`UPDATE cli_tokens SET revoked_at=?1 WHERE user_id=?2 AND revoked_at IS NULL`,
			} {
				if _, err := tx.ExecContext(ctx, change, now, a.UserID); err != nil {
					return fmt.Errorf("setup link accounts: suspend: %w", err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO account_access_reviews(user_id,result,evidence,created_at) VALUES(?,?,?,?)`, a.UserID, result, a.Evidence, now); err != nil {
			return fmt.Errorf("setup link accounts: record: %w", err)
		}
	}
	if logger != nil {
		for _, line := range accountReviewLines(administrator, suspended) {
			logger.Warn(line)
		}
	}
	return nil
}

func accountReviewLines(administrator AdministratorSignIn, suspended int) (lines []string) {
	switch administrator {
	case NoAdministratorNamed:
		lines = append(lines, "NO INSTANCE ADMINISTRATOR IS LEFT. "+NameAdministratorAdvice)
	case NoAdministratorSignsIn:
		lines = append(lines, "NO INSTANCE ADMINISTRATOR CAN SIGN IN. Stop the server and run on this machine: "+RestoreAccountCommand)
	case AdministratorUnconfirmed:
		lines = append(lines, "The instance administrators who are left sign in only through another service, which was not checked. If none of them gets in, stop the server and run on this machine: "+RestoreAccountCommand)
	}
	if suspended == 0 {
		return lines
	}
	return append(lines, fmt.Sprintf("%d account(s) are suspended until an instance administrator checks the person: Admin > People & workspaces, or crewship admin instance account-reviews", suspended))
}

// OpenAccountReviews returns outstanding suspensions and administrator access warnings.
func OpenAccountReviews(ctx context.Context, db *sql.DB) ([]string, error) {
	var present bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='account_access_reviews')`).Scan(&present); err != nil || !present {
		return nil, err
	}
	var suspended int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM account_access_reviews r JOIN users u ON u.id=r.user_id
		WHERE r.result='suspended' AND r.resolved_at IS NULL AND u.suspended_at IS NOT NULL`).Scan(&suspended); err != nil {
		return nil, err
	}
	administrator, err := administratorWarningLeft(ctx, db, nil)
	if err != nil {
		return nil, err
	}
	return accountReviewLines(administrator, suspended), nil
}
