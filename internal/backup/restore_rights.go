package backup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// todaysRights keeps who may do what as it is on this server. A bundle says
// who made what; it never says who may come in. Its members, crew members and
// grants are left out, whether they are more or less than today. Whoever is a
// member today stays one with today's role, also through --replace, which wipes
// those rows: they are put back. Everybody else from the bundle's member list
// gets an invitation that an instance administrator approves and they accept.
// A workspace that is new here belongs to whoever restores it.
type todaysRights struct {
	actor     Actor
	replace   bool
	fork      bool
	secrets   map[string]string                    // of agents, as stored
	open      map[string]map[string]map[string]any // openings of today, by id
	audience  map[string]map[string]map[string]any // places of today, by id
	workspace string                               // as it lands here, after a fork's new id
	rows      map[string][]map[string]any
	places    map[string]map[string]bool
	existed   bool                      // the workspace was here before this restore
	agents    map[string]map[string]any // of today, also deleted ones
	invite    []map[string]any
	asIs      bool // the postponed ways of restoring do not ask again
	artifacts *keptArtifacts
	trash     *keptTrash
}

func (r *todaysRights) inTrash() *keptTrash {
	if r == nil {
		return nil
	}
	return r.trash
}

// rightsTables give a person access by themselves. Rows that hang off a member
// (grants, presets) go with it.
var rightsTables = []string{memberRemovalMembers, memberRemovalCrew, "access_grants", "crew_file_grants"}

// placeTables say who may use one conversation, artifact or folder. A place that
// is here today keeps today's list. One that comes with the bundle brings its
// own, or nobody could open it; being a member of the workspace is needed as
// well. The same goes for who answers for the approvals of an agent, which
// gives no access: it says who may not approve.
var placeTables = map[string]struct{ column, places string }{
	"workspace_conversation_members": {"conversation_id", "workspace_conversations"},
	"chat_participants":              {"chat_id", "chats"},
	"page_grants":                    {"page_id", "pages"},
	"page_folder_acl":                {"folder_id", "page_folders"},
	approvalOwners:                   {"agent_id", "agents"},
}

// optOuts are choices against something. Today's wins over the bundle's.
const optOuts = "user_peer_consent"

// selfStarting are the switches of what works without anybody asking. A bundle
// brings them switched off: somebody here turns on what should run. What this
// server already has and the restore leaves in place is not touched.
var selfStarting = map[string]string{
	"agents": "schedule_enabled", "automations": "enabled", "pipeline_schedules": "enabled", "pipeline_webhooks": "enabled",
	"recurring_issues": "enabled", "scheduled_jobs": "enabled", "triage_rules": "enabled",
}

// audiences are the columns that say who a place is for. A place that is here
// today keeps today's, also when --replace writes the rest of it from the
// bundle: what was made private since the backup stays private.
var audiences = map[string]string{
	"chats":                   "visibility created_by private_artifact_author_user_id",
	"pages":                   "private_audience owner_user_id owner_crew_id folder_id archived_at",
	"page_folders":            "agent_access owner_crew_id",
	"workspace_conversations": "visibility",
}

func (r *todaysRights) keepAudiences(dump *DBDump) {
	comes := map[string]map[string]bool{"crews": {}, "page_folders": {}}
	for table := range comes {
		for _, row := range dump.Tables[table] {
			comes[table][rowString(row, "id")] = true
		}
	}
	for table, columns := range audiences {
		for _, row := range dump.Tables[table] {
			today, here := r.audience[table][rowString(row, "id")]
			if !here {
				continue
			}
			bundled := row["owner_crew_id"]
			for _, column := range strings.Fields(columns) {
				if value, ok := today[column]; ok {
					row[column] = value
				}
			}
			if !r.replace {
				continue
			}
			// --replace removes the crews and folders that the bundle does not have.
			if crew := rowString(row, "owner_crew_id"); crew != "" && !comes["crews"][crew] {
				switch table {
				case "pages":
					row["owner_crew_id"], row["owner_user_id"] = nil, r.actor.UserID
				case "page_folders":
					row["owner_crew_id"] = bundled // a folder always has a crew
				}
			}
			if folder := rowString(row, "folder_id"); folder != "" && !comes["page_folders"][folder] {
				row["folder_id"] = nil
			}
		}
	}
}

// openings let somebody in, or let a run go on, without a sign-in. A bundle's
// opening is closed unless the same one is open here today, and then its terms
// are today's: a --replace must not bring back an older token or spent uses.
var openings = map[string]struct{ open, terms string }{
	"port_exposures":         {`status IN ('ACTIVE','PENDING')`, "token token_hash status expires_at container_id container_ip container_port"},
	"page_webhooks":          {`revoked_at IS NULL`, "token_hash panel_id"},
	"workspace_invitations":  {`accepted_at IS NULL AND token NOT LIKE 'revoked:%'`, "email role access_mode rights_json token expires_at accepted_at approved_at approved_by"},
	"waitpoint_trust_grants": {`revoked_at IS NULL`, "pipeline_id step_id definition_hash granted_by_user_id max_uses uses expires_at"},
}

func (r *todaysRights) closeOpenings(dump *DBDump) {
	now := tsformat.Format(time.Now())
	for table, opening := range openings {
		for _, row := range dump.Tables[table] {
			if today, open := r.open[table][rowString(row, "id")]; open {
				for _, column := range strings.Fields(opening.terms) {
					if value, ok := today[column]; ok {
						row[column] = value
					}
				}
				continue
			}
			switch table {
			case "workspace_invitations":
				// A fork has given it a new code that nobody holds.
				if !r.fork && rowString(row, "accepted_at") == "" {
					if !strings.HasPrefix(rowString(row, "token"), "revoked:") {
						row["token"] = "revoked:restore:" + rowString(row, "id")
					}
					// Older servers also need an expired invitation to reject the marker.
					row["expires_at"] = "1970-01-01T00:00:00Z"
				}
				if _, has := row["approved_at"]; has {
					row["approved_at"], row["approved_by"] = nil, nil
				}
			case "port_exposures":
				if status := rowString(row, "status"); status != "REVOKED" && status != "EXPIRED" {
					row["status"], row["revoked_at"], row["revoked_reason"] = "REVOKED", now, "restored from a backup"
				}
			default:
				if rowString(row, "revoked_at") == "" {
					row["revoked_at"] = now
				}
			}
		}
	}
}

// switchOff also forgets the address secret of an agent unless it is the one
// that works today, so that a secret changed since the backup stays changed. A
// fork has new secrets already.
func (r *todaysRights) switchOff(ctx context.Context, tx *sql.Tx, dump *DBDump, stats *RestoreStats) error {
	for table, column := range selfStarting {
		exists, err := tableExistsTx(ctx, tx, table)
		if err != nil {
			return err
		}
		for _, row := range dump.Tables[table] {
			switch fmt.Sprint(row[column]) {
			case "<nil>", "", "0", "false":
				continue
			}
			row[column] = 0
			var here bool
			if exists {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+quoteIdent(table)+` WHERE id=?)`, rowString(row, "id")).Scan(&here); err != nil {
					return fmt.Errorf("backup: look for %s: %w", table, err)
				}
			}
			if !here {
				stats.SwitchedOff++
			}
		}
	}
	if r.fork {
		return nil
	}
	for _, row := range dump.Tables["agents"] {
		if secret := rowString(row, "webhook_secret"); secret != "" && r.secrets[rowString(row, "id")] != secret {
			row["webhook_secret"] = nil
		}
		if _, has := row["previous_webhook_secret"]; has {
			row["previous_webhook_secret"], row["previous_webhook_secret_expires_at"] = nil, nil
		}
	}
	return nil
}

// remember runs before a --replace wipe.
func (r *todaysRights) remember(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	r.workspace = firstWorkspaceID(dump)
	r.secrets, r.open = map[string]string{}, map[string]map[string]map[string]any{}
	r.agents = map[string]map[string]any{}
	for table, opening := range openings {
		r.open[table] = map[string]map[string]any{}
		if len(dump.Tables[table]) == 0 {
			continue
		}
		rows, err := readRowsTx(ctx, tx, table, opening.open)
		if err != nil {
			return err
		}
		for _, row := range rows {
			r.open[table][rowString(row, "id")] = row
		}
	}
	r.audience = map[string]map[string]map[string]any{}
	for table := range audiences {
		r.audience[table] = map[string]map[string]any{}
	}
	r.rows, r.places = map[string][]map[string]any{}, map[string]map[string]bool{}
	if r.workspace == "" {
		return nil
	}
	ids := []string{r.workspace}
	if r.replace {
		var err error
		if ids, err = resolveTargetWorkspaceIDs(ctx, tx, r.workspace, firstWorkspaceSlug(dump)); err != nil {
			return err
		}
	}
	for _, id := range ids {
		var here bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspaces WHERE id=?)`, id).Scan(&here); err != nil {
			return fmt.Errorf("backup: look for the workspace: %w", err)
		}
		r.existed = r.existed || here
		agents, err := readRowsTx(ctx, tx, "agents", `workspace_id=?`, id)
		if err != nil {
			return err
		}
		for _, agent := range agents {
			r.secrets[rowString(agent, "id")] = rowString(agent, "webhook_secret")
			r.agents[rowString(agent, "id")] = agent
		}
		// Not only for --replace: an agent deleted here is written anew, and
		// what is known about its approvals would go with the old row.
		owners, err := readRowsTx(ctx, tx, approvalOwners, `workspace_id=?`, id)
		if err != nil {
			return err
		}
		r.rows[approvalOwners] = append(r.rows[approvalOwners], owners...)
		for table := range audiences {
			places, err := readRowsTx(ctx, tx, table, `workspace_id=?`, id)
			if err != nil {
				return err
			}
			for _, row := range places {
				r.audience[table][rowString(row, "id")] = row
			}
		}
		if r.replace {
			for _, q := range []struct{ table, where string }{
				{memberRemovalMembers, `workspace_id=?`},
				{memberRemovalCrew, `crew_id IN (SELECT id FROM crews WHERE workspace_id=?)`},
				{"access_grants", `member_id IN (SELECT id FROM workspace_members WHERE workspace_id=?)`},
				{"crew_file_grants", `workspace_id=?`},
				{"workspace_conversation_members", `conversation_id IN (SELECT id FROM workspace_conversations WHERE workspace_id=?)`},
				{"chat_participants", `chat_id IN (SELECT id FROM chats WHERE workspace_id=?)`},
				{"page_grants", `page_id IN (SELECT id FROM pages WHERE workspace_id=?)`},
				{"page_folder_acl", `folder_id IN (SELECT id FROM page_folders WHERE workspace_id=?)`},
				{optOuts, `workspace_id=?`},
			} {
				rows, err := readRowsTx(ctx, tx, q.table, q.where, id)
				if err != nil {
					return err
				}
				r.rows[q.table] = append(r.rows[q.table], rows...)
			}
		}
	}
	for table, place := range placeTables {
		r.places[table] = map[string]bool{}
		for _, row := range dump.Tables[table] {
			id := rowString(row, place.column)
			if _, asked := r.places[table][id]; asked || id == "" {
				continue
			}
			exists, err := tableExistsTx(ctx, tx, place.places)
			if err != nil {
				return err
			}
			var here bool
			if exists {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+quoteIdent(place.places)+` WHERE id=?)`, id).Scan(&here); err != nil {
					return fmt.Errorf("backup: look for a place: %w", err)
				}
			}
			r.places[table][id] = here
		}
	}
	return nil
}

// leaveOut takes the bundle's own rights out of dump. It runs after people were
// matched to the accounts here.
func (r *todaysRights) leaveOut(ctx context.Context, tx *sql.Tx, dump *DBDump, stats *RestoreStats) error {
	if r == nil {
		return nil
	}
	if err := r.switchOff(ctx, tx, dump, stats); err != nil {
		return err
	}
	kept, dropped := map[string]int{}, map[string]map[string]bool{memberRemovalMembers: {}}
	for _, row := range dump.Tables[memberRemovalMembers] {
		dropped[memberRemovalMembers][rowString(row, "id")] = true
		r.invite = append(r.invite, map[string]any{"user_id": rowString(row, "user_id"), "role": rowString(row, "role"), "access_mode": rowString(row, "access_mode")})
	}
	for _, table := range rightsTables {
		if n := len(dump.Tables[table]); n > 0 {
			kept[table] += n
			dump.Tables[table] = nil
		}
	}
	if err := dropMemberRemovalDependentsTx(ctx, tx, dump, dropped, kept); err != nil {
		return err
	}
	for table, place := range placeTables {
		before := len(dump.Tables[table])
		dump.Tables[table] = slices.DeleteFunc(dump.Tables[table], func(row map[string]any) bool { return r.places[table][rowString(row, place.column)] })
		if n := before - len(dump.Tables[table]); n > 0 {
			kept[table] += n
		}
	}
	ended, notes, err := endWork(dump, func(table, id string) (bool, error) {
		if r.replace {
			return false, nil
		}
		var known bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+quoteIdent(table)+` WHERE id=?)`, id).Scan(&known)
		return known, err
	})
	if err != nil {
		return fmt.Errorf("backup: end the work of the bundle: %w", err)
	}
	stats.WorkEnded, stats.notesAdded = ended, notes
	r.keepCreators(dump)
	r.keepAudiences(dump)
	r.closeOpenings(dump)
	if !r.asIs {
		if stats.Changes, err = r.askAgain(ctx, tx, dump, kept); err != nil {
			return err
		}
		if change := r.unanswered(dump); change.Count > 0 {
			stats.Changes = append(stats.Changes, change)
		}
		if change, err := r.deletedCredentialLinks(ctx, tx, dump); err != nil {
			return err
		} else if change.Count > 0 {
			stats.LinksOfDeletedKeys = change.Count
			stats.Changes = append(stats.Changes, change)
		}
		if r.artifacts != nil {
			stats.Changes = append(slices.Clone(r.artifacts.changes), stats.Changes...)
		}
		if r.trash != nil {
			stats.Changes = append(slices.Clone(r.trash.changes), stats.Changes...)
		}
	}
	stats.RightsNotRestored = kept
	return nil
}

// putBack runs once the bundle's rows are in.
func (r *todaysRights) putBack(ctx context.Context, tx *sql.Tx, dump *DBDump, stats *RestoreStats) error {
	if r == nil || r.workspace == "" {
		return nil
	}
	if exists, err := tableExistsTx(ctx, tx, memberRemovalMembers); err != nil || !exists {
		return err
	}
	for _, table := range append(slices.Clone(rightsTables), "workspace_conversation_members", "chat_participants", "page_grants", "page_folder_acl", approvalOwners, optOuts) {
		if err := r.insertAgain(ctx, tx, table); err != nil {
			return err
		}
	}
	if err := r.checkApprovalOwners(ctx, tx); err != nil {
		return err
	}
	now := time.Now()
	owners := 1
	if !r.existed {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM workspace_members WHERE workspace_id=? AND role='OWNER'`, r.workspace).Scan(&owners); err != nil {
			return fmt.Errorf("backup: count owners: %w", err)
		}
	}
	if owners == 0 && r.actor.UserID != "" {
		// A new workspace is theirs. In one that was here nobody's role
		// changes, whoever runs the restore.
		if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_members(id,workspace_id,user_id,role,created_at,updated_at)
			SELECT ?,?,id,'OWNER',?,? FROM users WHERE id=? AND suspended_at IS NULL
			ON CONFLICT(workspace_id,user_id) DO UPDATE SET role='OWNER',updated_at=excluded.updated_at`,
			newRemapCUID(), r.workspace, tsformat.Format(now), tsformat.Format(now), r.actor.UserID); err != nil {
			return fmt.Errorf("backup: make the restoring administrator the owner: %w", err)
		}
	}
	return r.inviteOthers(ctx, tx, stats, now)
}

// insertAgain puts today's rows of table back where what they point at came
// with the bundle.
func (r *todaysRights) insertAgain(ctx context.Context, tx *sql.Tx, table string) error {
	if len(r.rows[table]) == 0 {
		return nil
	}
	edges, err := foreignKeysTx(ctx, tx, table)
	if err != nil {
		return err
	}
	verb := "INSERT OR IGNORE"
	if table == optOuts {
		verb = "INSERT OR REPLACE"
	}
rows:
	for _, row := range r.rows[table] {
		if _, ok := row["workspace_id"]; ok {
			row["workspace_id"] = r.workspace // --replace may match by name
		}
		for _, e := range edges {
			value := rowString(row, e.column)
			if value == "" {
				continue
			}
			var here bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+quoteIdent(e.refTable)+` WHERE `+quoteIdent(e.refColumn)+`=?)`, value).Scan(&here); err != nil {
				return fmt.Errorf("backup: check %s: %w", table, err)
			}
			if !here {
				continue rows
			}
		}
		var names, marks []string
		var args []any
		for name, value := range row {
			names, marks, args = append(names, quoteIdent(name)), append(marks, "?"), append(args, value)
		}
		if _, err := tx.ExecContext(ctx, verb+` INTO `+quoteIdent(table)+`(`+strings.Join(names, ",")+`) VALUES(`+strings.Join(marks, ",")+`)`, args...); err != nil {
			return fmt.Errorf("backup: put %s back: %w", table, err)
		}
	}
	return nil
}

const restoredInvitationLifetime = 30 * 24 * time.Hour

// inviteOthers asks the bundle's members who are not members here. Nobody holds
// the code of such an invitation: it opens when an instance administrator has
// approved it and the person signs in. Whoever was removed here is not asked,
// nor is a guest, whose access somebody has to choose again.
func (r *todaysRights) inviteOthers(ctx context.Context, tx *sql.Tx, stats *RestoreStats, now time.Time) error {
	hasRemovals, err := tableExistsTx(ctx, tx, "workspace_member_removals")
	if err != nil {
		return err
	}
	removed := ""
	if hasRemovals {
		removed = ` AND NOT EXISTS(SELECT 1 FROM workspace_member_removals x WHERE x.workspace_id=w.id AND x.user_id=u.id)`
	}
	for _, person := range r.invite {
		if person["access_mode"] == "restricted" {
			continue
		}
		role, _ := person["role"].(string)
		switch role {
		case "OWNER":
			role = "ADMIN" // there is no invitation to own a workspace
		case "ADMIN", "MANAGER", "MEMBER", "VIEWER":
		default:
			role = "VIEWER"
		}
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return fmt.Errorf("backup: invitation code: %w", err)
		}
		digest := sha256.Sum256(secret)
		res, err := tx.ExecContext(ctx, `INSERT INTO workspace_invitations(id,workspace_id,email,role,invited_by,token,expires_at,created_at)
			SELECT ?,w.id,u.email,?,a.id,?,?,? FROM users u, workspaces w, users a
			WHERE u.id=? AND w.id=? AND a.id=?
			AND NOT EXISTS(SELECT 1 FROM workspace_members m WHERE m.workspace_id=w.id AND m.user_id=u.id)
			AND NOT EXISTS(SELECT 1 FROM workspace_invitations i WHERE i.workspace_id=w.id AND lower(i.email)=lower(u.email) AND i.accepted_at IS NULL AND i.token NOT LIKE 'revoked:%' AND julianday(i.expires_at)>julianday('now'))`+removed,
			newRemapCUID(), role, "sha256:v1:"+hex.EncodeToString(digest[:]), tsformat.Format(now.Add(restoredInvitationLifetime)), tsformat.Format(now),
			person["user_id"], r.workspace, r.actor.UserID)
		if err != nil {
			return fmt.Errorf("backup: invite a former member: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		stats.InvitationsWaiting += int(n)
	}
	return nil
}

// readRowsTx reads whole rows; a table this schema does not have has none.
func readRowsTx(ctx context.Context, tx *sql.Tx, table, where string, args ...any) ([]map[string]any, error) {
	if exists, err := tableExistsTx(ctx, tx, table); err != nil || !exists {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT * FROM `+quoteIdent(table)+` WHERE `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("backup: read %s: %w", table, err)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		values, targets := make([]any, len(names)), make([]any, len(names))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(names))
		for i, name := range names {
			row[name] = normalizeScan(values[i])
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
