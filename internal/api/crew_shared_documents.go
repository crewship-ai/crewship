package api

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/crewship-ai/crewship/internal/database/accessreads"
)

// Crew content access to a document made from a file shared in a chat.
//
// The Page belongs to the person who uploaded the file. A ready
// crew_shared_documents row is the workspace's grant of the document's
// content to the crew named on it, independent of the uploader:
//
//   - a member of that crew (crew_members, now) reads it: latest version and
//     history;
//   - a member whose workspace role is not VIEWER also edits it: the edit
//     lease, publishing a version and restoring one;
//   - nothing else. Rename, move, delete, grants, sharing a version and
//     delegating to an agent stay with the Page's owner, because this access
//     is consulted only by the native Craft authority, never by the Page
//     routes;
//   - guests (restricted members) are not reached: the native authority
//     refuses them before this is asked (liveContentHumanRole);
//   - a private Page is never crew content, whatever the row says.
//
// Membership is read live in the caller's transaction, so removing someone
// from the crew ends their access at their next operation.

// crewContentQuerier is satisfied by *sql.Tx and *sql.DB.
type crewContentQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// crewContentWriteRoles are the workspace roles whose crew membership lends
// edit. VIEWER is read-only by its role (owner decision 2026-12-08).
var crewContentWriteRoles = map[string]bool{"OWNER": true, "ADMIN": true, "MANAGER": true, "MEMBER": true}

const crewDocumentAccessQuery accessreads.Query = `SELECT 1 FROM crew_shared_documents d
		JOIN pages p ON p.id = d.page_id AND p.workspace_id = d.workspace_id AND p.private_audience = 0
		JOIN crews c ON c.id = d.crew_id AND c.workspace_id = d.workspace_id AND c.deleted_at IS NULL
		JOIN crew_members cm ON cm.crew_id = d.crew_id AND cm.user_id = ?
		JOIN workspace_members wm ON wm.workspace_id = d.workspace_id AND wm.user_id = cm.user_id AND wm.access_mode = 'trusted'
		WHERE d.page_id = ? AND d.workspace_id = ? AND d.state = 'ready'
		  AND NOT EXISTS (SELECT 1 FROM workspace_members g WHERE g.user_id = cm.user_id AND g.access_mode = 'restricted')`

// crewSharedContentAccess answers what a person may do with the content of
// pageID by crew membership alone. role is the caller's live workspace role.
// A restricted (guest) member gets nothing through the crew.
func crewSharedContentAccess(ctx context.Context, q crewContentQuerier, workspaceID, pageID, userID, role string) (read, write bool, err error) {
	if workspaceID == "" || pageID == "" || userID == "" || role == "" {
		return false, false, nil
	}
	var one int
	err = crewDocumentAccessQuery.Row(ctx, q, userID, pageID, workspaceID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, crewContentWriteRoles[strings.ToUpper(role)], nil
}

// pageIsCrewShared reports whether pageID is a crew's shared document, ready
// or still being made. An agent never writes such a document directly: it
// proposes, and a person applies the proposal.
func pageIsCrewShared(ctx context.Context, q crewContentQuerier, workspaceID, pageID string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM crew_shared_documents WHERE page_id = ? AND workspace_id = ?`, pageID, workspaceID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// crewSharedPagesFor lists the ready crew documents of crews viewer is in,
// as candidates for a listing; crewSharedContentAccess decides each one.
func crewSharedPagesFor(ctx context.Context, db pageAuthQueryer, workspaceID string, viewer *pageViewer) (map[string]bool, error) {
	out := map[string]bool{}
	if viewer == nil || viewer.UserID == "" || viewer.Role == "" {
		return out, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT d.page_id FROM crew_shared_documents d
		JOIN crew_members cm ON cm.crew_id = d.crew_id AND cm.user_id = ?
		JOIN workspace_members wm ON wm.workspace_id = d.workspace_id AND wm.user_id = cm.user_id AND wm.access_mode = 'trusted'
		WHERE d.workspace_id = ? AND d.state = 'ready'`, viewer.UserID, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
