package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Sharing a version of a private artifact ends its privacy: the folder, earlier
// grants and links kept from before then apply at once. The owner is shown who
// that lets in and confirms exactly that list (review_token); the share itself
// works the list out again in its own transaction and refuses when it differs.

const (
	artifactShareSeesShared = "shared"
	artifactShareSeesLatest = "latest"
	artifactShareSeesAll    = "all"
	// artifactShareSeesName: the Page is listed for them, its contents stay closed.
	artifactShareSeesName = "name"
)

// artifactShareLinksOffReason marks the links a share takes back.
const artifactShareLinksOffReason = "shared_without_links"

type artifactShareOpening struct {
	// EndsPrivate is false for an artifact that is not private: nothing to review.
	EndsPrivate   bool  `json:"ends_private"`
	Version       int64 `json:"version"`
	LatestVersion int64 `json:"latest_version"`
	// Subjects cannot open the artifact today and can once it is shared.
	Subjects []artifactShareOpeningSubject `json:"subjects"`
	// WithheldCrews: crews the caller may not see may get in too.
	WithheldCrews   bool `json:"withheld_crews"`
	WithheldCanEdit bool `json:"withheld_can_edit"`
	// Folder is the artifact's folder, while the caller may see it.
	Folder string `json:"folder,omitempty"`
	// FolderAgents is the folder's rule for the agents of its crew: none, read or propose.
	FolderAgents string `json:"folder_agents"`
	// Links from before that would work again. They are taken back unless kept.
	PublicLinks     []artifactShareLink `json:"public_links"`
	ClientLinks     []artifactShareLink `json:"client_links"`
	KeepPublicLinks bool                `json:"keep_public_links"`
	KeepClientLinks bool                `json:"keep_client_links"`
	ReviewToken     string              `json:"review_token,omitempty"`
	// Warnings are findings about a shared App made of blocks (app.json).
	Warnings []appkit.Problem `json:"warnings,omitempty"`
}

type artifactShareOpeningSubject struct {
	SubjectType string `json:"subject_type"`
	Label       string `json:"label"`
	// Sees is which version a person reads: shared or latest. Empty for a crew and an agent.
	// name: only that the Page exists, for anyone a workbook does not open to.
	Sees       string `json:"sees,omitempty"`
	CanEdit    bool   `json:"can_edit"`
	CanComment bool   `json:"can_comment"`
	// ViaFolder: only the folder lets them in; otherwise something on the artifact does.
	ViaFolder bool `json:"via_folder"`
}

type artifactShareLink struct {
	Label     string `json:"label,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// artifactShareLinks is the identity and content of every link that would work,
// for the digest and for taking back the others.
type artifactShareLinks struct {
	PageTokens, Clients []string
	Public              string
	Exact               []any
}

type artifactShareRequest struct {
	BaseVersion     *int64 `json:"base_version"`
	Version         int64  `json:"version"`
	DryRun          bool   `json:"dry_run"`
	Confirm         bool   `json:"confirm"`
	ReviewToken     string `json:"review_token"`
	KeepPublicLinks bool   `json:"keep_public_links"`
	KeepClientLinks bool   `json:"keep_client_links"`
}

func (p artifactShareRequest) valid() bool {
	if p.BaseVersion == nil || p.Version < 1 || p.DryRun && (p.Confirm || p.ReviewToken != "") {
		return false
	}
	return p.Confirm == (p.ReviewToken != "") && (p.DryRun || p.Confirm || !p.KeepPublicLinks && !p.KeepClientLinks)
}

var (
	errArtifactShareReviewed       = errors.New("artifact share reviewed")
	errArtifactShareReviewStale    = errors.New("artifact share review is stale")
	errArtifactShareReviewRequired = errors.New("artifact share needs a review")
)

// artifactShareReview works out, inside the share's own transaction, who can
// open the artifact once p is done. Nothing it writes stays.
func (h *PageHandler) artifactShareReview(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, p artifactShareRequest, actor string) (*artifactShareOpening, artifactShareLinks, error) {
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	var links artifactShareLinks
	out := &artifactShareOpening{Version: p.Version, Subjects: []artifactShareOpeningSubject{}, FolderAgents: folderAgentAccessNone,
		PublicLinks: []artifactShareLink{}, ClientLinks: []artifactShareLink{}, KeepPublicLinks: p.KeepPublicLinks, KeepClientLinks: p.KeepClientLinks}
	var found bool
	if err := tx.QueryRowContext(ctx, `SELECT h.latest_version,EXISTS(SELECT 1 FROM artifact_versions v WHERE v.workspace_id=h.workspace_id AND v.page_id=h.page_id AND v.version=?)
		FROM artifact_version_heads h WHERE h.workspace_id=? AND h.page_id=?`, p.Version, k.WorkspaceID, k.PageID).Scan(&out.LatestVersion, &found); err != nil {
		return nil, links, err
	}
	if out.LatestVersion != *p.BaseVersion {
		return nil, links, artifacts.ErrVersionConflict
	}
	if !found {
		return nil, links, artifacts.ErrVersionNotFound
	}
	links, err := h.shareReview(ctx, tx, k, out, actor, shareReviewRules{Operation: "share-private-artifact", Base: *p.BaseVersion,
		Share: func(ctx context.Context) error {
			_, err := tx.ExecContext(ctx, `UPDATE artifact_version_heads SET shared_version=? WHERE page_id=? AND workspace_id=?`, p.Version, k.PageID, k.WorkspaceID)
			return err
		},
		Sees: func(ctx context.Context, rec *pageRecord, user string, knows func(string) bool) (string, bool, error) {
			return h.artifactShareSees(ctx, tx, k, rec, user, knows)
		}})
	if err != nil {
		return nil, links, err
	}
	return out, links, nil
}

// shareReviewRules is what one way of sharing adds to the common review.
type shareReviewRules struct {
	Operation string
	Base      int64
	// Editor is the member this share names, so a review for one is not used for another.
	Editor string
	// Share makes the changes of the share besides ending the privacy.
	Share func(context.Context) error
	// Sees is which version one person reads afterwards, "" for none.
	Sees func(ctx context.Context, rec *pageRecord, user string, knows func(crewID string) bool) (string, bool, error)
	// PeopleOnly: contents open to named people alone, never to a crew or an agent.
	PeopleOnly bool
}

// shareReview fills out with who can open the private Page once it is shared
// by these rules. It leaves out alone when the Page is not private.
func (h *PageHandler) shareReview(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, out *artifactShareOpening, actor string, rules shareReviewRules) (artifactShareLinks, error) {
	var links artifactShareLinks
	rec, err := h.loadPageForRead(ctx, k.WorkspaceID, "@"+k.PageID)
	if err != nil {
		return links, err
	}
	if !rec.PrivateAudience {
		return links, nil
	}
	out.EndsPrivate = true
	role, err := h.liveContentHumanRole(ctx, k.WorkspaceID, actor)
	if err != nil {
		return links, err
	}
	viewer, err := h.loadViewer(ctx, k.WorkspaceID, actor)
	if err != nil {
		return links, err
	}
	viewer.Role = role
	folderAgents, err := h.artifactShareFolder(ctx, tx, k.WorkspaceID, rec, viewer, out)
	if err != nil {
		return links, err
	}

	// The answer comes from the state sharing leaves behind, by the rules that
	// read it, and is undone before anything is decided.
	if _, err = tx.ExecContext(ctx, `SAVEPOINT artifact_share_review`); err != nil {
		return links, err
	}
	complete, err := h.artifactShareAfter(ctx, tx, k, rules, viewer, out, &links)
	if _, undo := tx.ExecContext(ctx, `ROLLBACK TO artifact_share_review`); undo != nil {
		return links, errors.Join(err, undo)
	}
	if _, undo := tx.ExecContext(ctx, `RELEASE artifact_share_review`); undo != nil {
		return links, errors.Join(err, undo)
	}
	if err != nil {
		return links, err
	}
	// The digest covers what the caller is not told, too: a change among hidden
	// people makes the review stale like any other, without saying why. The
	// pages_version ties it to this period of privacy: returning an artifact to
	// private always moves it (ReturnPageToPrivate).
	token, err := pageReviewToken(struct {
		Operation, Actor, Workspace, Page, Owner, Folder, Editor string
		PagesVersion, Base, Version                              int64
		Shown                                                    *artifactShareOpening
		Complete, FolderAgents, Links                            any
	}{rules.Operation, actor, k.WorkspaceID, k.PageID, rec.OwnerUserID, rec.FolderID, rules.Editor, rec.PagesVersion, rules.Base, out.Version, out, complete, folderAgents, links.Exact})
	if err != nil {
		return links, err
	}
	out.ReviewToken = token
	return links, nil
}

// artifactShareFolder names the folder and its rule for agents, and returns the
// agents the rule covers.
func (h *PageHandler) artifactShareFolder(ctx context.Context, tx *sql.Tx, wsID string, rec *pageRecord, viewer *pageViewer, out *artifactShareOpening) ([]string, error) {
	if rec.FolderID == "" {
		return nil, nil
	}
	folder, err := h.loadFolderByID(ctx, rec.FolderID)
	if err != nil {
		return nil, err
	}
	visible, _, err := h.folderVisibleTo(ctx, wsID, viewer, folder)
	if err != nil {
		return nil, err
	}
	if visible {
		out.Folder = folder.Name
	}
	var level string
	err = tx.QueryRowContext(ctx, `SELECT f.agent_access FROM page_folders f JOIN crews c ON c.id=f.owner_crew_id AND c.workspace_id=f.workspace_id AND c.deleted_at IS NULL WHERE f.id=? AND f.workspace_id=?`, rec.FolderID, wsID).Scan(&level)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (level == folderAgentAccessNone || !h.artifactRunModesOn(ctx, wsID)) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.FolderAgents = level
	return artifactShareStrings(ctx, tx, `SELECT a.id FROM agents a JOIN page_folders f ON f.owner_crew_id=a.crew_id AND f.workspace_id=a.workspace_id WHERE f.id=? AND a.deleted_at IS NULL ORDER BY a.id`, rec.FolderID)
}

func artifactShareStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

type artifactShareAccess struct {
	Subject pageAccessSubjectWire
	Sees    string
	Members []string
}

// artifactShareAfter runs inside the savepoint: it shares, and asks who reads.
func (h *PageHandler) artifactShareAfter(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, rules shareReviewRules, viewer *pageViewer, out *artifactShareOpening, links *artifactShareLinks) ([]artifactShareAccess, error) {
	if _, err := tx.ExecContext(ctx, `UPDATE pages SET private_audience=0 WHERE id=? AND workspace_id=?`, k.PageID, k.WorkspaceID); err != nil {
		return nil, err
	}
	if err := rules.Share(ctx); err != nil {
		return nil, err
	}
	rec, err := h.loadPageForRead(ctx, k.WorkspaceID, "@"+k.PageID)
	if err != nil {
		return nil, err
	}
	// What is told is worked out as if nobody were in a crew the caller is not in:
	// neither a name nor a right in it can give such a membership away.
	knows := func(crew string) bool { return canRole(viewer.Role, "manage") || viewer.Crews[crew] }
	shown, err := h.catalogAccessSnapshotKnowing(ctx, k.WorkspaceID, rec, viewer, knows)
	if err != nil {
		return nil, err
	}
	out.WithheldCrews = shown.Withheld
	for _, s := range shown.Subjects {
		// The owner and the administrators read a private artifact already.
		if s.SubjectID == pageAccessWithheld || s.SubjectID == rec.OwnerUserID {
			continue
		}
		direct, inherited := pageAccessPermissions{}, pageAccessPermissions{}
		for _, source := range s.Sources {
			if source.Inherited {
				inherited.include(source.Permissions)
			} else {
				direct.include(source.Permissions)
			}
		}
		row := artifactShareOpeningSubject{SubjectType: s.SubjectType, Label: s.Label, CanEdit: s.EffectivePermissions.Edit, CanComment: s.EffectivePermissions.Comment, ViaFolder: !direct.Read}
		switch s.SubjectType {
		case pageSubjectUser:
			sees, guest, err := rules.Sees(ctx, rec, s.SubjectID, knows)
			if err != nil {
				return nil, err
			}
			if sees == "" || sees == artifactShareSeesAll {
				continue
			}
			row.Sees, row.CanEdit, row.CanComment = sees, sees == artifactShareSeesLatest, row.CanComment && !guest
		case pageSubjectCrew:
			// Who shares may not read the folder's list of crews: that one they
			// are not in is on it is only said without a name.
			if inherited.Read && !knows(s.SubjectID) {
				out.WithheldCrews, out.WithheldCanEdit = true, out.WithheldCanEdit || inherited.Edit
				row.CanEdit, row.CanComment = direct.Edit, direct.Comment
				if !direct.Read {
					continue
				}
			}
		}
		if !s.EffectivePermissions.Read && row.Sees == "" {
			continue
		}
		if rules.PeopleOnly && s.SubjectType != pageSubjectUser {
			row.Sees, row.CanEdit, row.CanComment = artifactShareSeesName, false, false
		}
		out.Subjects = append(out.Subjects, row)
	}
	// The complete list with no crew hidden, only for the token.
	full, err := h.catalogAccessSnapshot(ctx, k.WorkspaceID, rec, &pageViewer{UserID: viewer.UserID, Role: "OWNER", Crews: viewer.Crews})
	if err != nil {
		return nil, err
	}
	complete := make([]artifactShareAccess, 0, len(full.Subjects))
	for _, s := range full.Subjects {
		access := artifactShareAccess{Subject: s}
		switch s.SubjectType {
		case pageSubjectUser:
			if access.Sees, _, err = rules.Sees(ctx, rec, s.SubjectID, nil); err != nil {
				return nil, err
			}
			if access.Sees == "" {
				continue
			}
		case pageSubjectCrew:
			// Two crews with the same rights swap a member without a change above.
			if access.Members, err = artifactShareStrings(ctx, tx, `SELECT user_id FROM crew_members WHERE crew_id=? ORDER BY user_id`, s.SubjectID); err != nil {
				return nil, err
			}
		}
		complete = append(complete, access)
	}
	return complete, h.artifactShareLiveLinks(ctx, tx, k, out, links)
}

// artifactShareSees is which version one person reads, "" for none, decided by
// the checks that serve the artifact (artifactProjectAuthority). With knows,
// only the crews it says yes to count.
func (h *PageHandler) artifactShareSees(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, rec *pageRecord, user string, knows func(crewID string) bool) (string, bool, error) {
	if user == rec.OwnerUserID {
		return artifactShareSeesAll, false, nil
	}
	role, err := h.liveContentHumanRole(ctx, k.WorkspaceID, user)
	if errors.Is(err, sql.ErrNoRows) {
		guest, err := guestSharedArtifactReader(ctx, tx, k.WorkspaceID, k.PageID, user)
		if err != nil || !guest {
			return "", false, err
		}
		return artifactShareSeesShared, true, nil
	}
	if err != nil {
		return "", false, err
	}
	if workspaceArtifactReader(role) {
		return artifactShareSeesAll, false, nil
	}
	viewer, err := h.loadViewer(ctx, k.WorkspaceID, user)
	if err != nil {
		return "", false, err
	}
	viewer.Role = role
	if knows != nil {
		for crew := range viewer.Crews {
			if !knows(crew) {
				delete(viewer.Crews, crew)
			}
		}
	}
	allowed, err := h.canSeePage(ctx, k.WorkspaceID, rec, nil, viewer)
	if err != nil || !allowed {
		return "", false, err
	}
	if h.artifactProjectHumanEditor(ctx, k, rec, viewer) {
		return artifactShareSeesLatest, false, nil
	}
	return artifactShareSeesShared, false, nil
}

// artifactShareLiveLinks lists the links that would open the artifact, by the
// checks that open them. An expired or revoked one is never among them.
func (h *PageHandler) artifactShareLiveLinks(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, out *artifactShareOpening, links *artifactShareLinks) error {
	links.PageTokens, links.Clients = []string{}, []string{}
	rows, err := tx.QueryContext(ctx, `SELECT t.id,t.token_hash,COALESCE(t.password_hash,''),t.expires_at,t.show_provenance,t.created_by_user_id FROM page_public_tokens t
		JOIN pages p ON p.id=t.page_id JOIN users creator ON creator.id=t.created_by_user_id AND creator.suspended_at IS NULL
		JOIN workspace_members standing ON standing.workspace_id=p.workspace_id AND standing.user_id=t.created_by_user_id
		WHERE t.page_id=? AND t.revoked_at IS NULL AND t.expires_at>? ORDER BY t.id`, k.PageID, tsformat.Format(h.clock.Now()))
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, hash, password, expires, by string
		var provenance int
		if err = rows.Scan(&id, &hash, &password, &expires, &provenance, &by); err != nil {
			rows.Close()
			return err
		}
		links.PageTokens = append(links.PageTokens, id)
		links.Exact = append(links.Exact, []any{"page", id, hash, password, expires, provenance, by})
		out.PublicLinks = append(out.PublicLinks, artifactShareLink{ExpiresAt: expires})
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var public sql.NullString
	var release string
	err = tx.QueryRowContext(ctx, `SELECT public_id,json_array(release,version,view_json,forms_json,files_json,public_without_json,approved_by_user_id) FROM artifact_client_releases WHERE page_id=? AND workspace_id=?`, k.PageID, k.WorkspaceID).Scan(&public, &release)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if public.Valid {
		_, err = h.publicStanding(ctx, tx, public.String)
		if err != nil && !errors.Is(err, errClientLink) {
			return err
		}
		if err == nil {
			links.Public = public.String
			links.Exact = append(links.Exact, []any{"public", public.String, release})
			out.PublicLinks = append(out.PublicLinks, artifactShareLink{})
		}
	}
	clients, err := artifactShareStrings(ctx, tx, `SELECT id FROM artifact_client_recipients WHERE page_id=? AND workspace_id=? AND revoked_at IS NULL ORDER BY id`, k.PageID, k.WorkspaceID)
	if err != nil {
		return err
	}
	for _, id := range clients {
		standing, err := h.clientStanding(ctx, tx, id)
		if errors.Is(err, errClientLink) || err == nil && !standing.expires.After(h.clock.Now()) {
			continue
		}
		if err != nil {
			return err
		}
		var name, email, expires, exact string
		if err = tx.QueryRowContext(ctx, `SELECT name,email,expires_at,json_array(token_hash,next_token_hash,next_expires_at,code_hash,answers_closed_at,issued_by_user_id) FROM artifact_client_recipients WHERE id=?`, id).Scan(&name, &email, &expires, &exact); err != nil {
			return err
		}
		links.Clients = append(links.Clients, id)
		links.Exact = append(links.Exact, []any{"client", id, name, email, expires, exact, release})
		label := name
		if label == "" {
			label = email
		} else {
			label += " (" + email + ")"
		}
		out.ClientLinks = append(out.ClientLinks, artifactShareLink{Label: label, ExpiresAt: expires})
	}
	return nil
}

// artifactShareEndLinks takes back every link the owner did not choose to keep.
// Those the review did not list go in any case. The returned funcs run after
// the commit.
func (h *PageHandler) artifactShareEndLinks(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, p artifactShareRequest, links artifactShareLinks, actor, stamp string) ([]func(), error) {
	keep := func(kept bool, ids []string) string {
		if !kept {
			return "[]"
		}
		raw, _ := json.Marshal(ids)
		return string(raw)
	}
	var notify []func()
	note := func(kind journal.EntryType, change, summary string, count int64) error {
		if count == 0 {
			return nil
		}
		publish, err := appendAuthorizationAudit(ctx, tx, h.journal, journal.Entry{WorkspaceID: k.WorkspaceID, Type: kind, Severity: journal.SeverityNotice,
			ActorType: journal.ActorUser, ActorID: actor, Summary: summary,
			Payload: map[string]any{"page_id": k.PageID, "change": change, "count": count, "reason": artifactShareLinksOffReason}})
		if err == nil && publish != nil {
			notify = append(notify, publish)
		}
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE page_public_tokens SET revoked_at=? WHERE page_id=? AND revoked_at IS NULL AND id NOT IN (SELECT value FROM json_each(?))`, stamp, k.PageID, keep(p.KeepPublicLinks, links.PageTokens))
	if err != nil {
		return nil, err
	}
	ended, err := res.RowsAffected()
	if err == nil {
		err = note(journalPageLinkRevoked, "revoked", "Public links revoked: the artifact was shared without them", ended)
	}
	if err != nil {
		return nil, err
	}
	if !p.KeepPublicLinks || links.Public == "" {
		if ended, err = endPublicLinks(ctx, tx, `page_id=?`, k.PageID); err == nil {
			err = note(journalArtifactClientAccess, auditActionPublicLinkOff, "Public link turned off: the artifact was shared without it", ended)
		}
		if err != nil {
			return nil, err
		}
	}
	if ended, err = endClientLinks(ctx, tx, stamp, `page_id=? AND id NOT IN (SELECT value FROM json_each(?))`, k.PageID, keep(p.KeepClientLinks, links.Clients)); err == nil {
		err = note(journalArtifactClientAccess, auditActionClientLinkRevoked, "Client links revoked: the artifact was shared without them", ended)
	}
	return notify, err
}
