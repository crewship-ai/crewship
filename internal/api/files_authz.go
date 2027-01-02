package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/files/authz"
)

// fileAccess is one request's view of a crew's files: who the caller is
// (authz.Principal without the per-item grant), the grants the caller holds
// in this crew, and the chat-audience gate. Every crew file route builds one
// and asks it, so the web API and the CLI (which calls the same routes) get
// the same answer from internal/files/authz.
type fileAccess struct {
	crewID string
	base   authz.Principal
	grants []fileGrant
	gate   *attachmentGate
}

type fileGrant struct {
	key   string
	level authz.Level
}

// loadFileAccess loads the caller's standing in crewID: workspace role, crew
// membership and per-crew role, the token's ceiling and unexpired grants.
func loadFileAccess(r *http.Request, db *sql.DB, crewID string) (*fileAccess, error) {
	return loadFileAccessFrom(r, db, db, crewID)
}

// loadFileAccessFrom is loadFileAccess reading through q, which may be a
// transaction. The audience of chat files is still read from db.
func loadFileAccessFrom(r *http.Request, db *sql.DB, q pageAuthQueryer, crewID string) (*fileAccess, error) {
	ctx := r.Context()
	fa := &fileAccess{
		crewID: crewID,
		base: authz.Principal{
			Kind:          authz.Person,
			WorkspaceRole: strings.ToUpper(RoleFromContext(ctx)),
			TokenCeiling:  tokenCeiling(r),
		},
		gate: newAttachmentGate(r, db),
	}
	user := UserFromContext(ctx)
	if user == nil || user.ID == "" {
		return fa, nil
	}
	var role sql.NullString
	err := q.QueryRowContext(ctx,
		"SELECT role FROM crew_members WHERE crew_id = ? AND user_id = ? LIMIT 1", crewID, user.ID).Scan(&role)
	switch {
	case err == nil:
		fa.base.CrewMember = true
		fa.base.CrewRole = strings.ToUpper(role.String)
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	rows, err := q.QueryContext(ctx,
		`SELECT storage_key, level, expires_at FROM crew_file_grants
		 WHERE crew_id = ? AND user_id = ? AND workspace_id = ?`, crewID, user.ID, WorkspaceIDFromContext(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now().UTC()
	for rows.Next() {
		var key, level string
		var expires sql.NullString
		if err := rows.Scan(&key, &level, &expires); err != nil {
			return nil, err
		}
		if expires.Valid && expires.String != "" {
			if t, perr := time.Parse(time.RFC3339Nano, expires.String); perr == nil && !t.After(now) { // tsformat:allow: parsed and compared in Go, never ordered in SQL
				continue
			}
		}
		fa.grants = append(fa.grants, fileGrant{key: key, level: authz.ParseLevel(level)})
	}
	return fa, rows.Err()
}

// tokenCeiling caps what a restricted CLI token may do with crew files. A
// session or an unrestricted token has no cap. A token that may write crews or
// agents is an Editor at most; only workspace administration manages.
func tokenCeiling(r *http.Request) authz.Level {
	if r.Context().Value(ctxTokenScopes) == nil {
		return authz.None
	}
	switch {
	case hasScope(r, "*"):
		return authz.None
	case hasScope(r, "workspace:admin"):
		return authz.Manager
	case canScope(r.Context(), "crews:write") || canScope(r.Context(), "agents:write"):
		return authz.Editor
	}
	return authz.Viewer
}

func hasScope(r *http.Request, scope string) bool {
	for _, s := range TokenScopesFromContext(r.Context()) {
		if s == scope {
			return true
		}
	}
	return false
}

// reaches reports whether the caller may use this crew's files at all: a
// workspace OWNER or ADMIN, a crew member, or a holder of a grant inside it.
func (fa *fileAccess) reaches() bool {
	wr := fa.base.WorkspaceRole
	return wr == "OWNER" || wr == "ADMIN" || fa.base.CrewMember || len(fa.grants) > 0
}

// grantOnly reports a caller who reaches the crew through grants alone: they
// see the granted items and what lies beneath them, nothing else.
func (fa *fileAccess) grantOnly() bool {
	wr := fa.base.WorkspaceRole
	return wr != "OWNER" && wr != "ADMIN" && !fa.base.CrewMember
}

// grantFor is the highest level a grant gives on key: one on the key itself
// or on a folder above it.
func (fa *fileAccess) grantFor(key string) authz.Level {
	best := authz.None
	for _, g := range fa.grants {
		if (key == g.key || strings.HasPrefix(key, g.key+"/")) && g.level > best {
			best = g.level
		}
	}
	return best
}

// underGrant reports whether key is a granted item or lies beneath one.
func (fa *fileAccess) underGrant(key string) bool { return fa.grantFor(key) != authz.None }

// principal is the caller for one item.
func (fa *fileAccess) principal(key string) authz.Principal {
	p := fa.base
	p.Grant = fa.grantFor(key)
	if fa.grantOnly() {
		// Outside the crew a grant is all there is; nothing above it counts.
		p.CrewMember = false
	}
	return p
}

// place classifies key and resolves whether the caller is in the audience of
// the chat that owns it (attachments, chat runs).
func (fa *fileAccess) place(key string, isDir bool) (authz.Place, error) {
	pl := authz.Classify(fa.crewID, key)
	if pl.Kind == authz.AgentHome && pl.Root && !isDir && !strings.HasPrefix(key, "crews/") {
		pl = authz.CrewRootFile()
	}
	if (pl.Kind == authz.ChatAttachments || pl.Kind == authz.Runs) && !pl.Root {
		in, err := fa.gate.allows(fa.crewID, key)
		if err != nil {
			return pl, err
		}
		pl.InAudience = in
	}
	return pl, nil
}

// decide answers one action on one item.
func (fa *fileAccess) decide(a authz.Action, key string, isDir bool) (authz.Decision, error) {
	if fa.grantOnly() && !fa.underGrant(key) {
		// Outside what was shared, the item does not exist for the grantee.
		return authz.Decision{Code: authz.CodeNotFound, Reason: "File not found"}, nil
	}
	pl, err := fa.place(key, isDir)
	if err != nil {
		return authz.Decision{}, err
	}
	return authz.Decide(fa.principal(key), a, pl), nil
}

// actions lists what the caller may do with one item.
func (fa *fileAccess) actions(key string, isDir bool) ([]authz.Action, authz.Place, error) {
	if fa.grantOnly() && !fa.underGrant(key) {
		return nil, authz.Place{Kind: authz.Outside}, nil
	}
	pl, err := fa.place(key, isDir)
	if err != nil {
		return nil, pl, err
	}
	return authz.Allowed(fa.principal(key), pl), pl, nil
}

// contentKey turns a content-route path ("<crewId>/…" or "shared/…") into the
// storage key the listing uses.
func contentKey(crewID, p string) string {
	if p == "shared" || strings.HasPrefix(p, "shared/") {
		return "crews/" + crewID + "/" + p
	}
	return p
}

// fileItemID is an item's id: stable while the item stays at its path. A move
// or rename is a new id; the Activity log links the two.
func fileItemID(crewID, key string) string {
	sum := sha256.Sum256([]byte(crewID + "\x00" + key))
	return "f_" + base64.RawURLEncoding.EncodeToString(sum[:12])
}

// replyFileDecision writes a denial in the status a client and a script can
// act on: 404 where the item's existence is not the caller's to learn, 403
// with the code and reason otherwise.
func replyFileDecision(w http.ResponseWriter, d authz.Decision) {
	if d.NotFound() {
		replyError(w, http.StatusNotFound, "File not found")
		return
	}
	replyCode(w, http.StatusForbidden, d.Code, d.Reason)
}

// requireFileReach loads the caller's access and refuses one who may not use
// the crew's files at all, as requireCrewReach did.
func requireFileReach(w http.ResponseWriter, r *http.Request, db *sql.DB, crewID string) (*fileAccess, bool) {
	fa, err := loadFileAccess(r, db, crewID)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Failed to check crew access")
		return nil, false
	}
	if !fa.reaches() {
		replyCode(w, http.StatusForbidden, "crew_members_only", crewMembersOnlyMessage)
		return nil, false
	}
	return fa, true
}

// requireFileAction refuses the request unless the caller may do a on key.
func (fa *fileAccess) require(w http.ResponseWriter, a authz.Action, key string, isDir bool) bool {
	d, err := fa.decide(a, key, isDir)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Failed to check file access")
		return false
	}
	if !d.Allow {
		replyFileDecision(w, d)
		return false
	}
	return true
}

// requireContent is require for a content-route path ("<crewId>/…" or
// "shared/…"). A path that names none of the crew's places is refused with
// the 400 crewshipd has always answered it with.
func (fa *fileAccess) requireContent(w http.ResponseWriter, a authz.Action, p string) bool {
	key := contentKey(fa.crewID, p)
	if authz.Classify(fa.crewID, key).Kind == authz.Outside {
		replyError(w, http.StatusBadRequest, "Invalid file path")
		return false
	}
	return fa.require(w, a, key, false)
}

// annotate drops the listing entries the caller may not read and gives each
// remaining one its id, place and allowed actions. Entries are crewshipd
// FileInfo objects; one without a readable path is dropped, not guessed at.
func (fa *fileAccess) annotate(files any) ([]any, error) {
	list, ok := files.([]any)
	if !ok {
		return []any{}, nil
	}
	out := make([]any, 0, len(list))
	for _, item := range list {
		entry, _ := item.(map[string]any)
		key, _ := entry["path"].(string)
		if entry == nil || key == "" {
			continue
		}
		isDir, _ := entry["is_dir"].(bool)
		acts, pl, err := fa.actions(key, isDir)
		if err != nil {
			return nil, err
		}
		if !containsAction(acts, authz.Read) {
			continue
		}
		names := make([]string, len(acts))
		for i, a := range acts {
			names[i] = string(a)
		}
		entry["id"] = fileItemID(fa.crewID, key)
		entry["place"] = string(pl.Kind)
		entry["actions"] = names
		out = append(out, entry)
	}
	return out, nil
}

func containsAction(list []authz.Action, a authz.Action) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

// folderActionsHeader carries the listed folder's own actions, so a client can
// offer Upload and New folder for the folder it shows. The body stays the
// array it always was.
const folderActionsHeader = "X-Crewship-Folder-Actions"

func (fa *fileAccess) setFolderActions(w http.ResponseWriter, key string) {
	acts, pl, err := fa.actions(key, true)
	if err != nil {
		return
	}
	names := make([]string, len(acts))
	for i, a := range acts {
		names[i] = string(a)
	}
	w.Header().Set(folderActionsHeader, strings.Join(names, ","))
	w.Header().Set("X-Crewship-Folder-Place", string(pl.Kind))
}
