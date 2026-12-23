package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

/*
 * An App's owner lets one agent add content to that one App. The permission
 * (artifact_content_consents) covers dated entries of the collections it names
 * and nothing else: not the design, versions or sharing. It never widens what a person may do. Each use
 * checks again that the run answers a message its owner wrote in their own
 * private chat, that they still own the App, and the workspace's policy.
 */

const (
	auditActionArtifactContentGranted = "artifact.content_access_granted"
	// Written by the trigger of artifact_content_consents, whoever ends one.
	auditActionArtifactContentEnded = "artifact.content_access_ended"
	auditActionArtifactEntryAdded   = "artifact.entry_added"
	auditActionArtifactEntryChanged = "artifact.entry_changed"
	auditActionArtifactEntryShown   = "artifact.entry_shown"
	auditActionArtifactPhotoAdded   = "artifact.entry_photo_added"
	auditActionArtifactPhotoRemoved = "artifact.entry_photo_removed"
	auditActionArtifactEntryHidden  = "artifact.entry_hidden"
)

// journalArtifactContentAccess records that a person let an agent add content
// to an artifact, or ended that; payload.change is the audit action. When a
// permission ends with its cause (the owner left, the agent moved), that
// change has its own entry in the journal.
const journalArtifactContentAccess journal.EntryType = "artifact.content_access_changed"

var (
	errArtifactContentPolicy  = errors.New("the workspace does not allow this crew to change pages")
	errArtifactContentNoPlace = errors.New("this App shows no dated entries")
	errArtifactContentSession = errors.New("only the owner's own session allows an agent")
	errArtifactContentAgent   = errors.New("no such agent in this workspace")
)

const artifactContentPolicyText = "Your workspace doesn't allow this agent's crew to change pages. Ask an admin."

// artifactContentOpen: Apps and their data are on, and this workspace did not
// turn agent access off. It says nothing about any one agent.
func (h *PageHandler) artifactContentOpen(ctx context.Context, workspace string) bool {
	if workspace == "" || !h.artifactDataEnabled(context.WithValue(ctx, ctxWorkspaceID, workspace)) {
		return false
	}
	on, err := featureflags.IsEnabledDefaultOnWith(ctx, h.pageAuthReader(ctx), workspace, ArtifactAgentAccessModesFlag)
	return err == nil && on
}

// artifactContentPolicyAllows is the policy ceiling. A saved policy decides
// exactly as artifactAgentPolicyAllows, also when it is turned off; a workspace
// that never saved one allows its live crews, as for a Sheet in the chat.
func (h *PageHandler) artifactContentPolicyAllows(ctx context.Context, workspace, crew string) bool {
	return h.artifactContentOpen(ctx, workspace) && (h.artifactAgentPolicyAllows(ctx, workspace, crew) || h.artifactPolicyNeverSavedLiveCrew(ctx, workspace, crew))
}

// artifactRunInOwnPrivateChat: the chat is still private to the person whose
// message started the run, and with this agent.
func (h *PageHandler) artifactRunInOwnPrivateChat(ctx context.Context, a *artifactRunAuthority) bool {
	var own int
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT count(*) FROM chats WHERE id=? AND workspace_id=? AND created_by=? AND agent_id=? AND visibility='private'`,
		a.ChatID, a.WorkspaceID, a.HumanUserID, a.AgentID).Scan(&own)
	return err == nil && own == 1
}

// checkArtifactContentRun is what every content tool needs of its run, before
// any App is looked up.
func (h *PageHandler) checkArtifactContentRun(ctx context.Context, a *artifactRunAuthority) error {
	if a == nil || a.Unattended || h.checkOriginalUserArtifactRunPrincipal(ctx, a) != nil || !h.artifactRunInOwnPrivateChat(ctx, a) {
		return errArtifactProjectAccess
	}
	if _, err := h.validateArtifactPrincipalOriginalCredential(ctx, a, "pages:write"); err != nil {
		return errArtifactProjectAccess
	}
	// An approval of something else can keep the run's principal alive longer
	// (approvedRun); adding content ends with the hour of the message itself.
	var expiry string
	if err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT expires_at FROM artifact_run_principals WHERE run_id=?`, a.RunID).Scan(&expiry); err != nil {
		return errArtifactProjectAccess
	}
	if limit, err := time.Parse(time.RFC3339Nano, expiry); err != nil || !time.Now().Before(limit) { // tsformat:allow: parsing a stored expiry for time comparison; no timestamp is written
		return errArtifactProjectAccess
	}
	if role, err := h.liveContentHumanRole(ctx, a.WorkspaceID, a.HumanUserID); err != nil || role == "" {
		return errArtifactProjectAccess
	}
	if !h.artifactContentPolicyAllows(ctx, a.WorkspaceID, a.CrewID) {
		return errArtifactContentPolicy
	}
	return nil
}

// artifactContentPages lists the Apps of a person that show dated entries, with
// what the agent may add to. It reads inside tx.
func (h *PageHandler) artifactContentPages(ctx context.Context, tx *sql.Tx, workspace, owner, agent string) ([]artifactContentPage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.id,p.slug,p.name,COALESCE((SELECT c.collections_json FROM artifact_content_consents c WHERE c.page_id=p.id AND c.workspace_id=p.workspace_id AND c.agent_id=? AND c.granted_by_user_id=p.owner_user_id AND c.ended_at IS NULL),'[]')
		FROM pages p JOIN artifact_version_heads h ON h.page_id=p.id AND h.workspace_id=p.workspace_id AND h.content_type='artifact_project'
		WHERE p.workspace_id=? AND p.owner_user_id=? AND COALESCE(p.owner_crew_id,'')='' AND p.archived_at IS NULL ORDER BY p.updated_at DESC,p.id LIMIT 500`, agent, workspace, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []artifactContentPage
	for rows.Next() {
		var page artifactContentPage
		var collections string
		if err := rows.Scan(&page.ID, &page.Slug, &page.Name, &collections); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(collections), &page.granted); err != nil {
			return nil, err
		}
		found = append(found, page)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := found[:0]
	for _, page := range found {
		if page.Places, err = artifactEntryPlaces(ctx, tx, artifacts.VersionKey{WorkspaceID: workspace, PageID: page.ID}); err != nil {
			return nil, err
		}
		if len(page.Places) == 0 {
			continue
		}
		for _, place := range page.Places {
			if slices.Contains(page.granted, place.Collection) {
				page.Allowed = append(page.Allowed, place)
			}
		}
		out = append(out, page)
	}
	return out, nil
}

type artifactContentPage struct {
	ID, Slug, Name string
	// Places take entries now; Allowed are those the agent may add to.
	Places, Allowed []appkit.EntryPlace
	granted         []string
}

// open: there is something here the agent may not add to yet.
func (p artifactContentPage) open() bool { return len(p.Allowed) < len(p.Places) }

func artifactPlaceCollections(places []appkit.EntryPlace) []string {
	out := make([]string, len(places))
	for i, place := range places {
		out[i] = place.Collection
	}
	return out
}

// artifactEntryPlaces lists what takes entries in the version people see. An
// App without any, or not made of blocks, has none.
func artifactEntryPlaces(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey) ([]appkit.EntryPlace, error) {
	app, collections, err := artifacts.AppSourceTx(ctx, tx, k, 0)
	if errors.Is(err, artifacts.ErrVersionNotFound) || errors.Is(err, artifacts.ErrVersionInvalid) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	declared := map[string]bool{}
	for _, name := range collections {
		declared[name] = true
	}
	var places []appkit.EntryPlace
	for _, place := range appkit.EntryPlaces(app) {
		if declared[place.Collection] {
			places = append(places, place)
		}
	}
	return places, nil
}

// artifactContentOwner is the right to decide about an App's permissions: its
// owner, a person, signed in here. A token, also the owner's own, may be in the
// hands of an agent, so it cannot allow one.
func (h *PageHandler) artifactContentOwner(r *http.Request, k artifacts.VersionKey) artifacts.VersionAuthorize {
	owner := artifactPersonOnly(r, h.artifactProjectOwnerAuthority(r, k))
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		if AuthKindFromContext(ctx) != AuthKindSession {
			return "", errArtifactContentSession
		}
		return owner(ctx, tx)
	}
}

// grantArtifactContent stores the owner's permission for one agent, for the
// collections that take entries now, in the caller's transaction. Allowing
// again what is allowed changes nothing; one for more collections takes the
// place of the earlier one.
func (h *PageHandler) grantArtifactContent(ctx context.Context, tx *sql.Tx, r *http.Request, k artifacts.VersionKey, agent string, notes *auditNotes) error {
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	actor, err := h.artifactContentOwner(r, k)(ctx, tx)
	if err != nil {
		return err
	}
	var crew string
	err = tx.QueryRowContext(ctx, `SELECT crew_id FROM agents WHERE id=? AND workspace_id=? AND crew_id IS NOT NULL AND deleted_at IS NULL AND expired_at IS NULL`, agent, k.WorkspaceID).Scan(&crew)
	if errors.Is(err, sql.ErrNoRows) {
		return errArtifactContentAgent
	}
	if err != nil {
		return err
	}
	if !h.artifactContentPolicyAllows(ctx, k.WorkspaceID, crew) {
		return errArtifactContentPolicy
	}
	places, err := artifactEntryPlaces(ctx, tx, k)
	if err != nil {
		return err
	}
	if len(places) == 0 {
		return errArtifactContentNoPlace
	}
	collections := artifactPlaceCollections(places)
	var id, stored string
	err = tx.QueryRowContext(ctx, `SELECT id,collections_json FROM artifact_content_consents WHERE page_id=? AND agent_id=? AND ended_at IS NULL`, k.PageID, agent).Scan(&id, &stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	now := tsformat.Format(h.clock.Now())
	if err == nil {
		var granted []string
		if err := json.Unmarshal([]byte(stored), &granted); err != nil {
			return err
		}
		if !slices.ContainsFunc(collections, func(name string) bool { return !slices.Contains(granted, name) }) {
			return nil
		}
		if err := execOneRow(ctx, tx, `UPDATE artifact_content_consents SET ended_at=?,end_reason='replaced',ended_by_user_id=? WHERE id=? AND ended_at IS NULL`, now, actor, id); err != nil {
			return err
		}
	}
	list, err := json.Marshal(collections)
	if err != nil {
		return err
	}
	permission := generateCUID()
	if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_content_consents(id,workspace_id,page_id,agent_id,granted_by_user_id,granted_at,collections_json) VALUES(?,?,?,?,?,?,?)`,
		permission, k.WorkspaceID, k.PageID, agent, actor, now, string(list)); err != nil {
		return err
	}
	if err := h.auditArtifactChange(ctx, tx, k, actor, auditActionArtifactContentGranted, map[string]any{"agent_id": agent, "collections": collections}); err != nil {
		return err
	}
	return notes.keep(h.journalArtifactAccess(ctx, tx, k, journalArtifactContentAccess, "An agent may add content to an artifact", actor, auditActionArtifactContentGranted, map[string]any{"agent_id": agent, "permission_id": permission}))
}

func artifactContentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errArtifactContentPolicy):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": artifactContentPolicyText, "code": "content_policy"})
	case errors.Is(err, errArtifactContentNoPlace):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "This page has no list or table with a date to add entries to.", "code": "content_no_place"})
	case errors.Is(err, errArtifactContentSession):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Allow an agent while signed in to Crewship. A token cannot do it.", "code": "content_needs_session"})
	case errors.Is(err, errArtifactContentAgent):
		replyError(w, http.StatusNotFound, "agent not found")
	default:
		artifactDataError(w, err)
	}
}

// artifactContentAccessResponse is who can add content to one App.
type artifactContentAccessResponse struct {
	// CanAllow: the caller owns the App and may allow an agent.
	CanAllow bool                     `json:"can_allow"`
	Agents   []artifactContentAccess  `json:"agents"`
	Ended    []artifactContentStopped `json:"ended"`
}

type artifactContentAccess struct {
	AgentID   string `json:"agent_id"`
	Name      string `json:"name"`
	GrantedAt string `json:"granted_at"`
	// Blocked: the permission stands, but the workspace's policy forbids the crew.
	Blocked bool `json:"blocked"`
}

// artifactContentStopped is the last permission of an agent that has none now.
type artifactContentStopped struct {
	AgentID string `json:"agent_id"`
	Name    string `json:"name"`
	EndedAt string `json:"ended_at"`
	// Reason is withdrawn, owner_changed, owner_left, agent_removed,
	// agent_moved or restored; replaced never comes last.
	Reason string `json:"reason"`
	// Owner is who had allowed it.
	Owner string `json:"owner"`
}

// artifactContentManager is the right to see and end permissions: the owner
// and the workspace's administrators. isOwner says which.
func (h *PageHandler) artifactContentManager(r *http.Request, k artifacts.VersionKey, scope string, isOwner *bool) artifacts.VersionAuthorize {
	person := artifactPersonOnly(r, h.artifactProjectAuthority(r, k, false, false))
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		actor, err := person(ctx, tx)
		if err != nil {
			return "", err
		}
		if validateContentHumanCredential(r.WithContext(ctx), tx, scope) != nil {
			return "", errArtifactProjectAccess
		}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(owner_user_id,'')=? FROM pages WHERE id=? AND workspace_id=?`, actor, k.PageID, k.WorkspaceID).Scan(isOwner); err != nil {
			return "", err
		}
		if role, err := h.liveContentHumanRole(ctx, k.WorkspaceID, actor); err != nil || !*isOwner && !workspaceArtifactReader(role) {
			return "", errArtifactProjectAccess
		}
		return actor, nil
	}
}

// artifactContentChange runs change with the right to manage permissions and
// answers with who can add content after it, all in one transaction.
func (h *PageHandler) artifactContentChange(w http.ResponseWriter, r *http.Request, scope string, change func(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, actor string, notes *auditNotes) error) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	err := func() error {
		tx, err := h.db.BeginTx(r.Context(), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
		var isOwner bool
		var notes auditNotes
		actor, err := h.artifactContentManager(r, k, scope, &isOwner)(ctx, tx)
		if err != nil {
			return err
		}
		if change != nil {
			if err := change(ctx, tx, k, actor, &notes); err != nil {
				return err
			}
		}
		out, err := h.readArtifactContentAccess(ctx, tx, k)
		if err != nil {
			return err
		}
		out.CanAllow = isOwner && AuthKindFromContext(ctx) == AuthKindSession
		if err := tx.Commit(); err != nil {
			return err
		}
		notes.announce()
		writeJSON(w, http.StatusOK, out)
		return nil
	}()
	if err != nil {
		artifactContentError(w, err)
	}
}

func (h *PageHandler) readArtifactContentAccess(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey) (artifactContentAccessResponse, error) {
	out := artifactContentAccessResponse{Agents: []artifactContentAccess{}, Ended: []artifactContentStopped{}}
	rows, err := tx.QueryContext(ctx, `SELECT c.agent_id,a.name,COALESCE(a.crew_id,''),c.granted_at,COALESCE(c.ended_at,''),COALESCE(c.end_reason,''),COALESCE(NULLIF(TRIM(u.full_name),''),u.email)
		FROM artifact_content_consents c JOIN agents a ON a.id=c.agent_id JOIN users u ON u.id=c.granted_by_user_id
		WHERE c.workspace_id=? AND c.page_id=? ORDER BY c.ended_at IS NOT NULL,c.ended_at DESC,c.granted_at DESC,c.id LIMIT 200`, k.WorkspaceID, k.PageID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	seen, crews := map[string]bool{}, []string{}
	for rows.Next() {
		var agent, name, crew, granted, ended, reason, owner string
		if err := rows.Scan(&agent, &name, &crew, &granted, &ended, &reason, &owner); err != nil {
			return out, err
		}
		switch {
		case ended == "":
			out.Agents, crews = append(out.Agents, artifactContentAccess{AgentID: agent, Name: name, GrantedAt: granted}), append(crews, crew)
		case !seen[agent] && len(out.Ended) < 20:
			out.Ended = append(out.Ended, artifactContentStopped{AgentID: agent, Name: name, EndedAt: ended, Reason: reason, Owner: owner})
		}
		seen[agent] = true
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	for i := range out.Agents {
		out.Agents[i].Blocked = !h.artifactContentPolicyAllows(ctx, k.WorkspaceID, crews[i])
	}
	return out, nil
}

// GetArtifactContentAccess lists who can add content to an App.
func (h *PageHandler) GetArtifactContentAccess(w http.ResponseWriter, r *http.Request) {
	h.artifactContentChange(w, r, "pages:read", nil)
}

// PutArtifactContentAccess lets one agent add content to the caller's App.
func (h *PageHandler) PutArtifactContentAccess(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AgentID string `json:"agent_id"`
	}
	if !decodeArtifactProjectToolJSON(w, r, &body, 1<<10) {
		return
	}
	if strings.TrimSpace(body.AgentID) == "" {
		replyError(w, http.StatusBadRequest, "agent_id is required")
		return
	}
	h.artifactContentChange(w, r, "pages:write", func(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, _ string, notes *auditNotes) error {
		return h.grantArtifactContent(ctx, tx, r, k, body.AgentID, notes)
	})
}

// DeleteArtifactContentAccess ends an agent's permission for good. What it
// wrote stays. The audit entry is written by the table's own trigger.
func (h *PageHandler) DeleteArtifactContentAccess(w http.ResponseWriter, r *http.Request) {
	agent := r.URL.Query().Get("agent_id")
	if agent == "" {
		replyError(w, http.StatusBadRequest, "agent_id is required")
		return
	}
	h.artifactContentChange(w, r, "pages:write", func(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, actor string, notes *auditNotes) error {
		res, err := tx.ExecContext(ctx, `UPDATE artifact_content_consents SET ended_at=?,end_reason='withdrawn',ended_by_user_id=? WHERE workspace_id=? AND page_id=? AND agent_id=? AND ended_at IS NULL`,
			tsformat.Format(h.clock.Now()), actor, k.WorkspaceID, k.PageID, agent)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return notes.keep(h.journalArtifactAccess(ctx, tx, k, journalArtifactContentAccess, "An agent may no longer add content to an artifact", actor, auditActionArtifactContentEnded, map[string]any{"agent_id": agent, "reason": "withdrawn"}))
	})
}
