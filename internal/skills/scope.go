package skills

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Who may see and change a skill (migration 20261217183356).
//
//   - BUNDLED, workspace_id NULL: ships with the binary. Every workspace sees
//     it; no workspace changes it.
//   - workspace_id set: the owning workspace sees and changes it; no other
//     workspace sees it at all.
//   - workspace_id NULL and not BUNDLED: an older row the upgrade could not
//     attribute to one workspace. The workspaces whose agents hold it see it;
//     no workspace changes it.

// VisibleSQL is the predicate for "this workspace may see the skill". It
// expects the skills table aliased as s and takes VisibleArgs.
const VisibleSQL = `(s.workspace_id = ? OR (s.workspace_id IS NULL AND (s.source = 'BUNDLED' OR EXISTS (
	SELECT 1 FROM agent_skills vis_h JOIN agents vis_a ON vis_a.id = vis_h.agent_id
	 WHERE vis_h.skill_id = s.id AND vis_a.workspace_id = ?))))`

// VisibleArgs are the arguments VisibleSQL takes for one workspace.
func VisibleArgs(workspaceID string) []any { return []any{workspaceID, workspaceID} }

// ErrSkillOwnedElsewhere is returned when a write names a skill (by slug) that
// this workspace does not own. Names are unique across the instance, so the
// caller has to pick another one.
var ErrSkillOwnedElsewhere = errors.New("skill name already in use")

// OwnedElsewhereError says which slug was refused.
type OwnedElsewhereError struct{ Slug string }

func (e *OwnedElsewhereError) Error() string {
	return fmt.Sprintf("a skill named %q already exists and is not this workspace's to change; pick a different name", e.Slug)
}

func (e *OwnedElsewhereError) Unwrap() error { return ErrSkillOwnedElsewhere }

// CountUnowned reports how many non-bundled skills have no owning workspace.
// The upgrade leaves a skill unowned rather than guess between workspaces;
// an operator decides where each belongs.
func CountUnowned(ctx context.Context, db *sql.DB) (int, error) {
	var n int
	err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM skills WHERE workspace_id IS NULL AND source != 'BUNDLED'`).Scan(&n)
	return n, err
}
