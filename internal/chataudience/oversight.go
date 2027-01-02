package chataudience

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Oversight is reading a chat because of a workspace role, not because of being
// its author or participant. This file is the only place that says who has it.
//
// VisibleSQL stays the rule for acting in a chat: owners and admins. The
// Oversight rule below adds managers, for reading only. The journal has its own
// rule, which reads the same three roles. Every read through a role is recorded
// before anything is handed out.
const (
	actingRolesSQL    = `.role IN ('OWNER','ADMIN')`
	oversightRolesSQL = `.role IN ('OWNER','ADMIN','MANAGER')`
)

// personally is the same rule for somebody without a role: what is left is
// what they read as an author, a participant or any member.
func personally(rule string) string {
	return strings.NewReplacer(oversightRolesSQL, `.role IS NULL`, actingRolesSQL, `.role IS NULL`, `wm.role='OWNER'`, `wm.role IS NULL`).Replace(rule)
}

// OversightVisibleSQL is VisibleSQL for a read that records oversight. Its
// arguments are Args.
var OversightVisibleSQL = strings.ReplaceAll(VisibleSQL, actingRolesSQL, oversightRolesSQL)

// Surface is where a chat was read.
type Surface string

const (
	SurfaceMessages      Surface = "messages"
	SurfaceRunAudit      Surface = "run_audit"
	SurfaceLive          Surface = "live"
	SurfaceChatList      Surface = "chat_list"
	SurfaceChatSearch    Surface = "chat_search"
	SurfaceJournalEntry  Surface = "journal_entry"
	SurfaceJournalList   Surface = "journal_list"
	SurfaceJournalSearch Surface = "journal_search"
	SurfaceJournalStream Surface = "journal_stream"
	// SurfaceAutomationPreview is a rule judged on past entries. Its count alone
	// says something about each of them.
	SurfaceAutomationPreview Surface = "automation_preview"
	// SurfaceNotification is an entry sent to somebody outside the app.
	SurfaceNotification Surface = "notification"
	// SurfaceRun is every place that shows a routine run, so that a person has
	// one record an hour for a run, however they look at it.
	SurfaceRun Surface = "run"
	// SurfaceRunReplay is repeating a routine run on its inputs. The record comes
	// before the start, which cannot be taken back.
	SurfaceRunReplay Surface = "run_replay"
)

// quiet is how long one record stands for further reads of the same chat by the
// same person, in the same role and place. Opening a chat or an entry is
// recorded each minute, so paging through it is one record. Lists, searches and
// streams repeat by themselves and are recorded once an hour. A request to repeat
// a run never relies on an earlier record, see recordEach.
func (s Surface) quiet() time.Duration {
	switch s {
	case SurfaceMessages, SurfaceRunAudit, SurfaceJournalEntry:
		return time.Minute
	}
	return time.Hour
}

// OversightAction is the audit_logs action of these records, and
// RunOversightAction that of reading a routine run.
const (
	OversightAction    = "chat.oversight_read"
	RunOversightAction = "run.oversight_read"
)

// ErrOversightNotRecorded means nothing may be handed out.
var ErrOversightNotRecorded = errors.New("reading another person's chat could not be recorded")

// overseen is what was read: a chat, a journal entry whose chat is unknown, a
// routine run, or a start of one that still waits in the queue.
type overseen struct {
	Kind string `json:"k"`
	ID   string `json:"id"`
}

// oversightTargetsSQL lists the targets with the reader's current membership
// and the exact metadata of their record. The query, its text and the title of
// the chat are never part of it. Arguments: result, surface, targets,
// workspace, user.
const oversightTargetsSQL = `SELECT DISTINCT viewer.workspace_id AS workspace_id,viewer.user_id AS user_id,json_extract(t.value,'$.k') AS kind,json_extract(t.value,'$.id') AS id,
 json_object('result',?,'role',viewer.role,'surface',?) AS metadata
 FROM json_each(?) t JOIN workspace_members viewer ON viewer.workspace_id=? AND viewer.user_id=?
 JOIN users u ON u.id=viewer.user_id AND u.suspended_at IS NULL
 WHERE viewer.access_mode='trusted' AND viewer` + oversightRolesSQL

const recordedSQL = `EXISTS (SELECT 1 FROM audit_logs a WHERE a.entity_type=o.kind AND a.entity_id=o.id AND a.workspace_id=o.workspace_id
 AND a.user_id=o.user_id AND a.action=? AND a.metadata=o.metadata AND a.created_at>=?)`

// recordOversight returns only when every target has a record. Somebody who
// lost the role meanwhile has no membership to record, which is an error too.
func recordOversight(ctx context.Context, db *sql.DB, workspace, user, result string, surface Surface, targets []overseen) error {
	return recordReads(ctx, db, OversightAction, workspace, user, result, surface, targets)
}

// recorder is a database, or the transaction of a change whose answer says what
// the run says: both stand or neither.
type recorder interface {
	Queryer
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func recordReads(ctx context.Context, db recorder, action, workspace, user, result string, surface Surface, targets []overseen) error {
	if len(targets) == 0 {
		return nil
	}
	unique := map[overseen]bool{}
	for _, t := range targets {
		unique[t] = true
	}
	raw, err := json.Marshal(targets)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	since := tsformat.Format(now.Add(-surface.quiet()))
	args := []any{result, string(surface), string(raw), workspace, user, action, since}
	recorded := func() (bool, error) {
		var n int
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+oversightTargetsSQL+`) o WHERE `+recordedSQL, args...).Scan(&n)
		return n == len(unique), err
	}
	// Live delivery asks for every frame, so look before writing.
	if done, err := recorded(); err != nil || done {
		return err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at)
 SELECT 'c'||lower(hex(randomblob(16))),o.workspace_id,o.user_id,?,o.kind,o.id,o.metadata,? FROM (`+oversightTargetsSQL+`) o WHERE NOT `+recordedSQL,
		append([]any{action, tsformat.Format(now)}, args...)...); err != nil {
		return err
	}
	if done, err := recorded(); err != nil {
		return err
	} else if !done {
		return ErrOversightNotRecorded
	}
	return nil
}

// recordEach writes a record of its own for every target. No other record stands
// for it, not even one of the same request made at the same moment: two requests
// that start two runs leave two records, or the one without a record starts nothing.
func recordEach(ctx context.Context, db recorder, action, workspace, user, result string, surface Surface, targets []overseen) error {
	if len(targets) == 0 {
		return nil
	}
	raw, err := json.Marshal(targets)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at)
 SELECT 'c'||lower(hex(randomblob(16))),o.workspace_id,o.user_id,?,o.kind,o.id,o.metadata,? FROM (`+oversightTargetsSQL+`) o`,
		action, tsformat.Format(time.Now().UTC()), result, string(surface), string(raw), workspace, user)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != int64(len(targets)) {
		return ErrOversightNotRecorded
	}
	return nil
}

// ReadConversation decides whether a chat may be handed to a person now, and
// records it when only their role allows it. A sealed artifact chat keeps its
// own rule and record. workspace may be empty for a live channel, which names
// only the chat; trustedOnly refuses people who are a guest anywhere.
func ReadConversation(ctx context.Context, db *sql.DB, chatID, user, workspace string, surface Surface, trustedOnly bool) (bool, error) {
	if db == nil || chatID == "" || user == "" {
		return false, nil
	}
	query := `SELECT c.workspace_id,(` + OversightVisibleSQL + `),(` + personally(VisibleSQL) + `),(` + privateArtifactSourceSQL + `),COALESCE(c.created_by,'')<>'' AND c.created_by<>u.id,
  EXISTS (SELECT 1 FROM workspace_members viewer WHERE viewer.workspace_id=c.workspace_id AND viewer.user_id=u.id AND viewer.access_mode='trusted' AND viewer` + oversightRolesSQL + `)
 FROM chats c JOIN users u ON u.id=? AND u.suspended_at IS NULL
 JOIN workspaces w ON w.id=c.workspace_id AND w.deleted_at IS NULL
 JOIN agents a ON a.id=c.agent_id AND a.workspace_id=c.workspace_id AND a.deleted_at IS NULL
 WHERE c.id=?`
	args := append(append(Args(user), Args(user)...), user, chatID)
	if workspace != "" {
		query += ` AND c.workspace_id=?`
		args = append(args, workspace)
	}
	if trustedOnly {
		query += ` AND NOT EXISTS (SELECT 1 FROM workspace_members restricted WHERE restricted.user_id=u.id AND restricted.access_mode='restricted')`
	}
	var home string
	var readable, own, sealed, foreign, overseer bool
	err := db.QueryRowContext(ctx, query, args...).Scan(&home, &readable, &own, &sealed, &foreign, &overseer)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch {
	case !readable:
		if foreign && overseer {
			// The refusal stands whether or not it could be recorded.
			_ = recordOversight(ctx, db, home, user, "denied", surface, []overseen{{"chat", chatID}})
		}
		return false, nil
	case sealed:
		return CanReadArtifactConversation(ctx, db, chatID, user, home, trustedOnly)
	case own:
		return true, nil
	case !foreign:
		// No person opened it, but a routine started from a private chat works
		// on what was said there.
		var open bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM chats c WHERE c.id=? AND `+openMachineChatSQL+`)`, chatID).Scan(&open); err != nil || open {
			return err == nil, err
		}
	}
	if err := recordOversight(ctx, db, home, user, "allowed", surface, []overseen{{"chat", chatID}}); err != nil {
		return false, err
	}
	return true, nil
}

// CanOversee is CanReadInWorkspace for a read that ends in ReadConversation,
// which decides again and records it.
func CanOversee(ctx context.Context, db Queryer, chatID, user, workspace string) (bool, error) {
	if db == nil || chatID == "" || user == "" || workspace == "" {
		return false, nil
	}
	var allowed bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM chats c WHERE c.id=? AND c.workspace_id=? AND (`+OversightVisibleSQL+`))`,
		append([]any{chatID, workspace}, Args(user)...)...).Scan(&allowed)
	return allowed, err
}

func (j *JournalRelease) sourceChats(ctx context.Context, workspace string, ids []string) ([]overseen, error) {
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := j.query(ctx, `SELECT journal_entries.id,COALESCE((SELECT COALESCE(source.person,source.chat) FROM `+sourceSQL+`),'')`+wantedEntriesSQL, string(raw), workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []overseen
	for rows.Next() {
		var id, chat string
		if err := rows.Scan(&id, &chat); err != nil {
			return nil, err
		}
		if chat == "" {
			out = append(out, overseen{"journal_entry", id})
		} else {
			out = append(out, overseen{"chat", chat})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) != len(ids) {
		return nil, ErrOversightNotRecorded
	}
	return out, nil
}
