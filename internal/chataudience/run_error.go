package chataudience

import (
	"context"
	"encoding/json"
)

// RunErrorsWithheld names those of the runs whose error text the viewer may not
// read. The journal entries of a run hold that text, so the rule of the journal
// decides.
func RunErrorsWithheld(ctx context.Context, db Queryer, workspace, userID string, runs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(runs) == 0 {
		return out, nil
	}
	ids, err := json.Marshal(runs)
	if err != nil {
		return nil, err
	}
	args := append([]any{workspace, string(ids)}, JournalTextWithheldArgs(userID)...)
	args = append(append(args, workspace, string(ids)), JournalTextWithheldArgs(userID)...)
	var found string
	if err := db.QueryRowContext(ctx, `SELECT json_group_array(run) FROM (
 SELECT journal_entries.trace_id AS run FROM journal_entries WHERE journal_entries.workspace_id=? AND journal_entries.trace_id IN (SELECT value FROM json_each(?)) AND `+JournalTextWithheldSQL+`
 UNION SELECT journal_entries.run_id FROM journal_entries WHERE journal_entries.workspace_id=? AND journal_entries.run_id IN (SELECT value FROM json_each(?)) AND `+JournalTextWithheldSQL+`)`, args...).Scan(&found); err != nil {
		return nil, err
	}
	var withheld []string
	if err := json.Unmarshal([]byte(found), &withheld); err != nil {
		return nil, err
	}
	for _, id := range withheld {
		out[id] = true
	}
	return out, nil
}
