package chataudience

import "context"

// An automation fills the inputs of its run from the journal entry that fired
// it, so the run is read with that entry. The registry looks the entry up when
// it queues the run and keeps the answer in the metadata of the pending row,
// which only the host writes. The run points to that row, and the row back to
// the run: the metadata of the run alone can be changed by its own steps.

// TriggerEventKey and PendingIDKey are the metadata keys of that link.
const (
	TriggerEventKey = "trigger_event"
	PendingIDKey    = "pending_id"
)

// TriggerEvent is what is known about the entry that fired an automation. Chat
// is the one whose readers decide when the entry is not Open to the workspace.
type TriggerEvent struct {
	ID   string `json:"id"`
	Open bool   `json:"open"`
	Chat string `json:"chat,omitempty"`
}

func triggerEventSQL(pending, field string) string {
	return `CASE WHEN ` + pending + `.triggered_via='automation' AND json_valid(` + pending + `.metadata_json) THEN json_extract(` + pending + `.metadata_json,'$.` + TriggerEventKey + `.` + field + `') END`
}

// firedEventSQL is that field of the entry behind a run an automation started.
func firedEventSQL(run, field string) string {
	return `(SELECT ` + triggerEventSQL("fired", field) + ` FROM pending_runs fired WHERE fired.id=CASE WHEN json_valid(` + run + `.metadata_json) THEN json_extract(` + run + `.metadata_json,'$.` + PendingIDKey + `') END
 AND +fired.workspace_id=` + run + `.workspace_id AND +fired.fired_run_id=` + run + `.id)`
}

// closedEventStartSQL is a start that hands on an entry not open to the
// workspace, or may do so. A person, a webhook, a wake check, an issue and an
// agent's call start a run without an event. An automation has to prove that its
// event is open, and a schedule that it exists or was planned: a queued run of an
// automation was once written down as planned. Any other start proves nothing.
var closedEventStartSQL = `CASE root.triggered_via
 WHEN 'automation' THEN COALESCE(` + firedEventSQL("root", "open") + `,0)<>1
 WHEN 'schedule' THEN NOT ` + plannedStartSQL + `
 WHEN 'manual' THEN 0 WHEN 'webhook' THEN 0 WHEN 'wake_check' THEN 0 WHEN 'issue' THEN 0 WHEN 'call_pipeline' THEN 0
 ELSE 1 END`

// RunStartedByClosedEvent reports whether an automation started the run, or the
// one it was called or repeated from, for an entry that is not open to the
// workspace. So it does when that first run cannot be found.
func RunStartedByClosedEvent(ctx context.Context, db Queryer, workspaceID, runID string) (bool, error) {
	var closed bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT `+startOfRunSQL(closedEventStartSQL, "asked.id", "asked.workspace_id")+`
 FROM pipeline_runs asked WHERE asked.id=? AND asked.workspace_id=?),1)`, runID, workspaceID).Scan(&closed)
	return closed, err
}

// RunStartKnown reports whether the entry behind the run, or behind the one it was
// called or repeated from, is on record. Without it nothing is known about the
// start of a run that RunStartedByClosedEvent holds back.
func RunStartKnown(ctx context.Context, db Queryer, workspaceID, runID string) (bool, error) {
	var known bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT `+startOfRunSQL(`COALESCE(`+firedEventSQL("root", "id")+`,'')<>''`, "asked.id", "asked.workspace_id")+`
 FROM pipeline_runs asked WHERE asked.id=? AND asked.workspace_id=?),0)`, runID, workspaceID).Scan(&known)
	return known, err
}

// Audience is who reads the entry: everybody in the workspace, or the readers of
// the chat it returns. Neither means nothing is proven. An open entry with a chat
// names one that is not open: everybody sees the entry, but not that name (see
// journal.WithholdText).
func (t JournalText) Audience(ctx context.Context, db Queryer) (open bool, chat string, err error) {
	entry, text, err := t.IsOpen(ctx, db)
	if err != nil {
		return false, "", err
	}
	open = entry && text
	if id, _ := t.Refs["approval_id"].(string); open && id != "" {
		own, _, err := RunApprovalJournalSource(ctx, db, t.WorkspaceID, id)
		if err != nil {
			return false, "", err
		}
		open = !own
	}
	if id, _ := t.Refs["escalation_id"].(string); open && id != "" {
		own, err := VerifiedTextJournalSource(ctx, db, t.WorkspaceID, id)
		if err != nil {
			return false, "", err
		}
		open = !own
	}
	if open {
		named, err := t.NamesClosedChat(ctx, db)
		if err != nil || !named {
			return err == nil, "", err
		}
		return true, t.namedChat(), nil
	}
	// The chat of a private artifact stays closed to the roles that read others.
	err = t.query(ctx, db, `COALESCE((SELECT COALESCE((SELECT c.id FROM chats c WHERE c.id=source.chat AND c.workspace_id=journal_entries.workspace_id AND NOT (`+NoPrivateArtifactContextSQL+`)),source.person) FROM `+sourceSQL+`),'')`, &chat)
	return false, chat, err
}

// PendingRunReadSQL is a queued start whose inputs the viewer may read. pending
// names the table in the enclosing query. A start somebody asked for, a webhook
// and a planned one belong to the workspace. Its arguments are
// PendingRunReadArgs.
func PendingRunReadSQL(pending string) string {
	event := triggerEventSQL(pending, "chat")
	return `(COALESCE(` + pending + `.invoking_user_id,'')<>'' OR COALESCE(` + pending + `.triggered_via,'') IN ('webhook','schedule')
 OR COALESCE(` + triggerEventSQL(pending, "open") + `,0)=1 OR ` + chatTextReadSQL(pending+".workspace_id", event, event) + `)`
}

func PendingRunReadArgs(userID string) []any { return chatTextReadArgs(userID) }
