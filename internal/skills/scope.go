package skills

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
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
// Only live agents count: a soft-deleted agent's assignment shows nothing.
const VisibleSQL = `(s.workspace_id = ? OR (s.workspace_id IS NULL AND (s.source = 'BUNDLED' OR EXISTS (
	SELECT 1 FROM agent_skills vis_h JOIN agents vis_a ON vis_a.id = vis_h.agent_id
	 WHERE vis_h.skill_id = s.id AND vis_a.workspace_id = ? AND vis_a.deleted_at IS NULL))))`

// VisibleArgs are the arguments VisibleSQL takes for one workspace.
func VisibleArgs(workspaceID string) []any { return []any{workspaceID, workspaceID} }

// ErrSkillOwnedElsewhere is returned when a write names a skill this workspace
// may not create or change: the name or slug is taken by a skill it does not
// own, or is reserved for a skill that ships with Crewship. Names are unique
// across the instance, so the caller has to pick another one. The message is
// the same in every case and says nothing about who holds the name.
var ErrSkillOwnedElsewhere = errors.New("skill name already in use")

// OwnedElsewhereError says which slug was refused.
type OwnedElsewhereError struct{ Slug string }

func (e *OwnedElsewhereError) Error() string {
	return NameTakenDetail(e.Slug)
}

// NameTakenDetail is the one message every refused skill name gets.
func NameTakenDetail(slug string) string {
	return fmt.Sprintf("a skill named %q already exists; pick a different name", slug)
}

// reservedSlugs holds the slugs of the skills that ship with Crewship. The
// bundled package registers them at start, including ones the catalogue has
// not seeded yet, so no workspace can take a name a bundled skill needs.
var reservedSlugs sync.Map

// ReserveSlugs marks slugs as belonging to skills that ship with Crewship.
func ReserveSlugs(slugs ...string) {
	for _, s := range slugs {
		reservedSlugs.Store(strings.ToLower(s), true)
	}
}

// ReservedName reports whether a workspace may not use this slug or vendor:
// the slug of a skill that ships with Crewship, or the "crewship" vendor.
func ReservedName(slug, vendor string) bool {
	if strings.EqualFold(strings.TrimSpace(vendor), "crewship") {
		return true
	}
	_, ok := reservedSlugs.Load(strings.ToLower(slug))
	return ok
}

// IsNameConflict reports whether err is SQLite refusing a duplicate skill
// name or slug.
func IsNameConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed: skills.name") ||
		strings.Contains(msg, "UNIQUE constraint failed: skills.slug")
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
