package chataudience

import (
	"context"
	"database/sql"
)

// This is a projection of existing source audiences (questions, approvals,
// chats), not a new grant. Retired
// sources keep their host-written classification after canonical hard deletion.
var DecisionJournalReadSQL = DecisionJournalEntrySQL + ` AND ` + JournalTextReadSQL

// DecisionJournalEntrySQL is what is left of it for a viewer who ReadsJournal.
// Its arguments are DecisionJournalEntryArgs.
var DecisionJournalEntrySQL = `(` + VerifiedTextJournalReadSQL + `) AND NOT (` + RetiredRunApprovalSourceSQL + `) AND NOT (journal_entries.entry_type='approval.source_retired' AND journal_entries.actor_type='system') AND NOT EXISTS (SELECT 1 FROM approvals_queue aq WHERE aq.workspace_id=journal_entries.workspace_id AND aq.id=CASE WHEN json_valid(journal_entries.refs) THEN json_extract(journal_entries.refs,'$.approval_id') END AND (` + VerifiedRunApprovalSourceSQL + `) AND NOT (` + VerifiedRunApprovalReadSQL + `))`

func DecisionJournalReadArgs(user string) []any {
	return append(DecisionJournalEntryArgs(user), readsSourceArgs(user)...)
}

func DecisionJournalEntryArgs(user string) []any {
	return append(VerifiedTextReadArgs(user), VerifiedRunApprovalReadArgs(user)...)
}

// ReadsJournal reports whether the viewer reads the text of every entry of the
// workspace right now. The answer is for one request, not for a stream.
func ReadsJournal(ctx context.Context, db Queryer, workspace, user string) (bool, error) {
	var all bool
	err := db.QueryRowContext(ctx, `SELECT `+readsJournalSQL+` FROM (SELECT ? AS workspace_id) journal_entries`, user, workspace).Scan(&all)
	return all, err
}

func CanReadDecisionJournal(ctx context.Context, db Queryer, workspace, id, user string) (bool, error) {
	var allowed bool
	args := append(DecisionJournalReadArgs(user), workspace, id)
	err := db.QueryRowContext(ctx, `SELECT `+DecisionJournalReadSQL+` FROM journal_entries WHERE workspace_id=? AND id=?`, args...).Scan(&allowed)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return allowed, err
}
