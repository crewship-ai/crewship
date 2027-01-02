package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/access"
)

// guestSharedArtifactFrom is the whole of a Guest's reach into artifacts: one
// artifact project whose shared version is pinned, on a page that is not a
// private audience, through a live Read (or Comment) grant that names the
// Guest's own account. A grant to everyone in the workspace, to a crew or to a
// folder never reaches a Guest, and neither does any other version, the
// history, the comments or a sibling page. The directory uses only the
// resolved workspace ID. Only admission from a link also accepts its slug.
const guestSharedArtifactFrom = ` FROM pages p
 JOIN workspaces w ON w.id=p.workspace_id AND w.deleted_at IS NULL
 JOIN workspace_members m ON m.workspace_id=w.id AND m.user_id=?
 JOIN users u ON u.id=m.user_id AND u.suspended_at IS NULL
 JOIN artifact_version_heads hd ON hd.workspace_id=p.workspace_id AND hd.page_id=p.id
  AND hd.content_type='artifact_project' AND hd.shared_version>0
 WHERE p.private_audience=0 AND p.owner_user_id<>m.user_id
  AND COALESCE(p.owner_user_id,'')<>'' AND COALESCE(p.owner_crew_id,'')=''
  AND EXISTS(SELECT 1 FROM page_grant_verdicts v WHERE v.page_id=p.id
   AND v.subject_type='user' AND v.subject_id=m.user_id AND v.level IN ('read','comment')
   AND v.issuer_standing=1 AND v.retired_at IS NULL)`

// sharedArtifactCatalog projects the same live grant as the pin read, even
// when there is no private runtime for Page actions. Never load Page bodies.
func (h *PageHandler) sharedArtifactCatalog(ctx context.Context, user, workspace string, firstOnly bool) ([]restrictedPage, error) {
	ctx = context.WithValue(ctx, ctxWorkspaceID, workspace)
	if !h.artifactProjectEnabled(ctx) {
		return nil, nil
	}
	query := `SELECT p.id,p.slug,p.name,hd.shared_version` + guestSharedArtifactFrom + ` AND w.id=?`
	if firstOnly {
		query += ` LIMIT 1`
	} else {
		query += ` ORDER BY p.name COLLATE NOCASE,p.id`
	}
	rows, err := h.db.QueryContext(ctx, query, user, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []restrictedPage
	for rows.Next() {
		entry := restrictedPage{Actions: []restrictedPageAction{}}
		if err := rows.Scan(&entry.ID, &entry.Slug, &entry.Name, &entry.SharedVersion); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// guestSharedArtifactReader reports whether user may read the shared version
// of pageID in workspace as a Guest. It is asked again inside the artifact
// store's writer fence, so a grant revoked after admission still denies.
func guestSharedArtifactReader(ctx context.Context, q pageAuthQueryer, workspace, pageID, user string) (bool, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT p.id`+guestSharedArtifactFrom+` AND w.id=? AND p.id=?`, user, workspace, pageID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// restrictedSharedArtifact admits a Guest to the shared version of one
// artifact project that was shared with them by name. Admission only: the
// handler checks the same grant again under its writer fence and serves the
// shared pin alone, without comments.
var restrictedSharedArtifact = restrictedRule{check: func(m *AuthMiddleware, _ access.Store, r *http.Request, userID string) error {
	workspace := r.URL.Query().Get("workspace_id")
	if workspace == "" {
		workspace = r.Header.Get("X-Workspace-ID")
	}
	column, ref := "slug", r.PathValue("slug")
	if strings.HasPrefix(ref, "@") {
		column, ref = "id", strings.TrimPrefix(ref, "@")
		if !immutablePageReferenceID.MatchString(ref) {
			return access.ErrDenied
		}
	}
	if workspace == "" || ref == "" {
		return access.ErrDenied
	}
	var id string
	return m.db.QueryRowContext(r.Context(), `SELECT p.id`+guestSharedArtifactFrom+` AND (w.id=? OR w.slug=?) AND p.`+column+`=?`, userID, workspace, workspace, ref).Scan(&id)
}}
