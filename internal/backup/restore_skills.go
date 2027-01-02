package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// skillsComingBack are the bundle's own skills that are not on this server.
func skillsComingBack(ctx context.Context, tx *sql.Tx, dump *DBDump) (ids []string, err error) {
	keys := primaryKeys{}
	for _, row := range dump.Tables["skills"] {
		if rowString(row, "source") == "BUNDLED" {
			continue
		}
		here, err := hereToday(ctx, tx, keys, "skills", row)
		if err != nil {
			return nil, err
		}
		if !here {
			ids = append(ids, rowString(row, "id"))
		}
	}
	return ids, nil
}

// ownReturningSkills gives a skill that came back without an owner to the
// workspace. Older versions told whose a skill is by the agents that hold it,
// and those assignments do not come back: nobody would see the skill, and
// nobody could use its name.
func ownReturningSkills(ctx context.Context, tx *sql.Tx, ids []string, workspace string) error {
	if len(ids) == 0 || workspace == "" {
		return nil
	}
	columns, err := tableColumns(ctx, tx, "skills")
	if err != nil {
		return fmt.Errorf("backup: look for the owner of a skill: %w", err)
	}
	if !columns["workspace_id"] {
		return nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE skills SET workspace_id=? WHERE workspace_id IS NULL AND source!='BUNDLED'
		AND id IN (SELECT value FROM json_each(?)) AND NOT EXISTS(SELECT 1 FROM agent_skills h WHERE h.skill_id=skills.id)`, workspace, string(list)); err != nil {
		return fmt.Errorf("backup: give a returned skill to its workspace: %w", err)
	}
	return nil
}
