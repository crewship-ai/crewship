package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	stdmaps "maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

/*
 * A public link: anyone who has the address reads the release that the owner
 * approved for clients, without a sign-in. It gives the App, its data and its
 * files; forms, answers and messages stay with people who have a link of their
 * own. Like theirs, it rests on the right of the owner, checked with every
 * request.
 */

const publicLinksFlag = "artifact_public_links"

const (
	auditActionPublicLinkOn  = "artifact.public_link_on"
	auditActionPublicLinkOff = "artifact.public_link_off"
	// auditActionPublicLinkFiles: files kept from the public were confirmed.
	auditActionPublicLinkFiles = "artifact.public_link_files_confirmed"
)

// errPublicSignIn: an agent may hold a token of the owner, so only a person in
// the web decides what everyone may read.
var errPublicSignIn = errors.New("a public link needs a person who is signed in")

var errPublicNothing = errors.New("nothing for the public to see")

// site is a wider network than ip, for IPv6 only.
type publicLimits struct{ ip, site, link *pagePublicLimiter }

// publicLinksEnabled: a public link shows what was approved for clients, so it
// also needs client links.
func (h *PageHandler) publicLinksEnabled(ctx context.Context, workspace string) bool {
	on, err := featureflags.IsEnabledWith(ctx, h.pageAuthReader(ctx), workspace, publicLinksFlag)
	return err == nil && on && h.clientLinksEnabled(ctx, workspace)
}

// publicStanding is clientStanding for anyone who has the address id.
func (h *PageHandler) publicStanding(ctx context.Context, tx *sql.Tx, id string) (clientAccess, error) {
	a := clientAccess{public: true, answersClosed: true}
	var view, files, without string
	err := tx.QueryRowContext(ctx, `SELECT rel.public_id,rel.workspace_id,rel.page_id,rel.release,rel.version,rel.view_json,rel.files_json,rel.public_without_json,p.owner_user_id
		FROM artifact_client_releases rel
		JOIN pages p ON p.id=rel.page_id AND p.workspace_id=rel.workspace_id AND p.owner_user_id=rel.approved_by_user_id AND p.private_audience=0 AND p.archived_at IS NULL AND COALESCE(p.owner_crew_id,'')=''
		JOIN artifact_version_heads hd ON hd.page_id=p.id AND hd.workspace_id=p.workspace_id AND hd.content_type='artifact_project' AND hd.shared_version>0
		JOIN workspaces w ON w.id=p.workspace_id AND w.deleted_at IS NULL
		WHERE rel.public_id=?`, id).Scan(&a.id, &a.k.WorkspaceID, &a.k.PageID, &a.release, &a.version, &view, &files, &without, &a.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return a, errClientLink
	}
	if err != nil {
		return a, err
	}
	if !h.publicLinksEnabled(ctx, a.k.WorkspaceID) {
		return a, errClientLink
	}
	if err = h.clientOwnerLive(ctx, a); err != nil {
		return a, err
	}
	return a, errors.Join(json.Unmarshal([]byte(view), &a.view), json.Unmarshal([]byte(files), &a.files), json.Unmarshal([]byte(without), &a.without))
}

// app is app.json as the reader of a gets it: it names no field and no form
// that was not approved, and for the public no form at all.
func (a clientAccess) app(source []byte) ([]byte, error) {
	shown, ok := appkit.ForReader(source, a.reader())
	switch {
	case ok:
		return shown, nil
	case a.public:
		return nil, errClientLink
	}
	return appkit.WithoutBlocks(source), nil
}

func (a clientAccess) reader() appkit.Reader {
	reader := appkit.Reader{Fields: a.view, Forms: a.forms, Without: a.without}
	if a.public {
		reader.Forms = nil
	}
	return reader
}

// use is what the blocks this reader gets show.
func (a clientAccess) use(source []byte) (appkit.Use, error) {
	shown, err := a.app(source)
	if err != nil {
		return appkit.Use{}, err
	}
	use := appkit.UseOf(shown)
	// Without the form that fills a diary, its entries still say that the team
	// wrote them.
	all := appkit.UseOf(source).Collections
	for name, collection := range use.Collections {
		collection.Diary = all[name].Diary
		use.Collections[name] = collection
	}
	return use, nil
}

// fields are the approved fields. The public gets those its blocks show: an
// approval can also hold fields that only a form uses.
func (a clientAccess) fields(use appkit.Use) map[string][]string {
	if !a.public {
		return a.view
	}
	out := map[string][]string{}
	for name, fields := range a.view {
		if shown, ok := use.Collections[name]; ok {
			out[name] = slices.DeleteFunc(slices.Clone(fields), func(field string) bool { return !slices.Contains(shown.Fields, field) })
		}
	}
	return out
}

// ── The members' side ──────────────────────────────────────────────────────

type publicLinkResponse struct {
	// Enabled: the workspace allows public links.
	Enabled bool `json:"enabled"`
	// State is off, on, or paused: it opens nothing now, because the App is
	// archived or public links are not allowed, and works again after that.
	State string `json:"state"`
	// Release is what the owner approved for clients; the link shows it.
	Release int64 `json:"release,omitempty"`
	// URL is the address, a path when the server does not know its own.
	URL        string `json:"url,omitempty"`
	TurnedOnAt string `json:"turned_on_at,omitempty"`
	// Shows is what anyone with the link sees, or would see. It is left out
	// without an approved release.
	Shows *publicLinkShows `json:"shows,omitempty"`
	// Unconfirmed are approved files that can show where they were made. Clients
	// get them; anyone with the link only after the owner confirms them again.
	Unconfirmed []string `json:"unconfirmed,omitempty"`
}

type publicLinkShows struct {
	Release int64 `json:"release"`
	Version int64 `json:"version"`
	Lists   int   `json:"lists"`
	// Pictures are attached files; photos of entries come on top of them.
	Pictures int `json:"pictures"`
	// Documents are the paths of all other files, drawings among them.
	Documents []string `json:"documents"`
	// AgentEntries are entries in the data that an agent wrote last and clients
	// see. What an agent writes while the link is on waits for the owner.
	AgentEntries int `json:"agent_entries"`
	// IncompleteData: the last refresh of a chart did not finish.
	IncompleteData bool `json:"incomplete_data"`
}

func (h *PageHandler) publicLinkURL(id string) string {
	link := "/c/" + url.PathEscape(id)
	if h.clientBase != nil {
		return h.clientBase.String() + link
	}
	return link
}

// readPublicLink reads the state of the link and what it shows. The access is
// that of the public, for the release approved by the owner of today.
func (h *PageHandler) readPublicLink(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey) (out publicLinkResponse, a clientAccess, err error) {
	out = publicLinkResponse{Enabled: h.publicLinksEnabled(ctx, k.WorkspaceID), State: "off"}
	a = clientAccess{k: k, public: true}
	var id, at sql.NullString
	var view, files, without string
	var archived bool
	err = tx.QueryRowContext(ctx, `SELECT r.public_id,r.public_at,r.release,r.version,r.view_json,r.files_json,r.public_without_json,p.archived_at IS NOT NULL
		FROM artifact_client_releases r JOIN pages p ON p.id=r.page_id AND p.owner_user_id=r.approved_by_user_id AND COALESCE(p.owner_crew_id,'')='' WHERE r.page_id=? AND r.workspace_id=?`, k.PageID, k.WorkspaceID).
		Scan(&id, &at, &a.release, &a.version, &view, &files, &without, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return out, a, nil
	}
	if err = errors.Join(err, json.Unmarshal([]byte(view), &a.view), json.Unmarshal([]byte(files), &a.files), json.Unmarshal([]byte(without), &a.without)); err != nil {
		return out, a, err
	}
	out.Release = a.release
	if id.Valid {
		a.id = id.String
		out.State, out.URL, out.TurnedOnAt = "on", h.publicLinkURL(id.String), at.String
		if archived || !out.Enabled {
			out.State = "paused"
		}
		out.Unconfirmed = a.without
	} else {
		a.without = nil // turning it on asks about every file
	}
	manifest, err := artifacts.ReadVersionTx(ctx, tx, k, a.version)
	if err != nil {
		return out, a, err
	}
	use, err := a.use(manifest.Files[appkit.EntryPoint].Content)
	if errors.Is(err, errClientLink) { // only forms
		return out, a, nil
	}
	if err != nil {
		return out, a, err
	}
	shows := publicLinkShows{Release: a.release, Version: a.version, Documents: []string{}}
	for name, fields := range a.fields(use) {
		if len(fields) == 0 {
			continue
		}
		collection, only := use.Collections[name], []byte("[]")
		if collection.Rows {
			shows.Lists++
		} else if only, err = json.Marshal(collection.Documents); err != nil {
			return out, a, err
		}
		var entries int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_client_documents WHERE workspace_id=? AND page_id=? AND collection=? AND by_agent AND (? OR id IN (SELECT value FROM json_each(?)))`,
			k.WorkspaceID, k.PageID, name, collection.Rows, string(only)).Scan(&entries); err != nil {
			return out, a, err
		}
		shows.AgentEntries += entries
	}
	attached, err := a.attachments(ctx, tx)
	if err != nil {
		return out, a, err
	}
	for _, file := range attached {
		if strings.HasPrefix(file.MediaType, "image/") && artifactFileInlineTypes[file.MediaType] {
			shows.Pictures++
		} else {
			shows.Documents = append(shows.Documents, file.Path)
		}
	}
	drawings, err := releasedDrawings(ctx, tx, k, a.release)
	if err != nil {
		return out, a, err
	}
	for _, drawing := range drawings {
		if !slices.Contains(a.without, drawing.Path) {
			shows.Documents = append(shows.Documents, drawing.Path)
		}
	}
	if shows.IncompleteData, err = artifacts.NewDataStore(h.db, artifacts.DataOptionsFromEnv()).ChartIncompleteTx(ctx, tx, k, a.version); err != nil {
		return out, a, err
	}
	slices.Sort(shows.Documents)
	shows.Documents = slices.Compact(shows.Documents)
	out.Shows = &shows
	return out, a, nil
}

// GetPublicLink says whether anyone with the link can read the App.
func (h *PageHandler) GetPublicLink(w http.ResponseWriter, r *http.Request) {
	k, ok := h.clientMemberStart(w, r, true, h.clientReaders)
	if !ok {
		return
	}
	var out publicLinkResponse
	err := h.clientMemberDo(r, k, h.clientReaders(r, k), func(ctx context.Context, tx *sql.Tx, _ string) (err error) {
		out, _, err = h.readPublicLink(ctx, tx, k)
		return err
	})
	if err != nil {
		h.publicLinkError(w, "read public link", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type publicLinkRequest struct {
	// Release is the approved release the owner has looked at.
	Release int64 `json:"release"`
	// AcceptLocation names files that anyone may get although they can show
	// where they were made. What was accepted for clients does not count.
	AcceptLocation []string `json:"accept_location"`
}

// publicLinkReady reads the link before it is turned on, or before files kept
// from the public are confirmed.
func (h *PageHandler) publicLinkReady(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, release int64) (publicLinkResponse, clientAccess, error) {
	var app clientMailApp
	if err := h.clientReady(ctx, tx, k, &app); err != nil {
		return publicLinkResponse{}, clientAccess{}, err
	}
	out, a, err := h.readPublicLink(ctx, tx, k)
	switch {
	case err != nil:
	case a.release != release:
		err = errClientRelease
	case out.Shows == nil && len(a.without) == 0:
		err = errPublicNothing
	}
	return out, a, err
}

// TurnOnPublicLink makes a new address for the approved release. While the link
// is on it only confirms the files that are kept from the public.
func (h *PageHandler) TurnOnPublicLink(w http.ResponseWriter, r *http.Request) {
	k, ok := h.clientMemberStart(w, r, false, h.clientOwnerAuthority)
	if !ok {
		return
	}
	if !h.publicLinksEnabled(r.Context(), k.WorkspaceID) {
		replyCode(w, http.StatusNotFound, "public_links_disabled", "Public links are not turned on in this workspace.")
		return
	}
	if !artifactPersonSignedIn(r) {
		h.publicLinkError(w, "", errPublicSignIn)
		return
	}
	var p publicLinkRequest
	if !decodeArtifactProjectToolJSON(w, r, &p, 1<<20) {
		return
	}
	var files []artifacts.AttachedFile
	err := h.clientMemberDo(r, k, h.clientOwnerAuthority(r, k), func(ctx context.Context, tx *sql.Tx, _ string) error {
		_, a, err := h.publicLinkReady(ctx, tx, k, p.Release)
		if err != nil {
			return err
		}
		if a.id != "" && len(a.without) == 0 {
			return nil // on, and nothing to confirm
		}
		a.without = nil
		files, err = a.attachments(ctx, tx)
		return err
	})
	var out publicLinkResponse
	var notes auditNotes
	if err == nil {
		// A release can be older than the check of its files, and accepting one for
		// clients does not accept it for everyone. Files of a version never change,
		// so they are read outside the transaction.
		err = h.withClientPictures(r.Context(), k, files, false, p.AcceptLocation, func(_ []artifacts.AttachedFile, accepted []string) error {
			return h.clientMemberDo(r, k, h.clientOwnerAuthority(r, k), func(ctx context.Context, tx *sql.Tx, actor string) (err error) {
				out, err = h.turnOnPublicLink(ctx, tx, k, actor, p.Release, accepted, &notes)
				return err
			})
		})
	}
	if err != nil {
		h.publicLinkError(w, "turn on public link", err)
		return
	}
	notes.announce()
	writeJSON(w, http.StatusOK, out)
}

func (h *PageHandler) turnOnPublicLink(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, actor string, release int64, accepted []string, notes *auditNotes) (publicLinkResponse, error) {
	out, a, err := h.publicLinkReady(ctx, tx, k, release)
	if err != nil || a.id != "" && len(a.without) == 0 {
		return out, err
	}
	action, id := auditActionPublicLinkOn, strings.ToLower(rand.Text())
	if a.id != "" {
		action, id = auditActionPublicLinkFiles, a.id
	} else if err = h.chartsReady(ctx, tx, k, a.version, 0); err != nil {
		return out, err
	}
	if err = execOneRow(ctx, tx, `UPDATE artifact_client_releases SET public_id=?,public_at=COALESCE(public_at,?),public_without_json='[]' WHERE page_id=? AND workspace_id=? AND release=?`,
		id, tsformat.Format(h.clock.Now()), k.PageID, k.WorkspaceID, release); err != nil {
		return out, err
	}
	if out, a, err = h.readPublicLink(ctx, tx, k); err != nil {
		return out, err
	}
	if out.Shows == nil {
		return out, errPublicNothing
	}
	// The address stays out of the log: it is all that is needed to read. Every
	// member reads the journal, so the names of files are only in the audit log.
	counts := map[string]any{"release": release, "version": a.version, "documents": len(out.Shows.Documents), "pictures": out.Shows.Pictures}
	names := stdmaps.Clone(counts)
	if len(accepted) > 0 {
		counts["location_accepted"], names["location_accepted"] = len(accepted), accepted
	}
	if err = h.auditArtifactChange(ctx, tx, k, actor, action, names); err != nil {
		return out, err
	}
	return out, notes.keep(h.journalArtifactAccess(ctx, tx, k, journalArtifactClientAccess, clientAccessSummary, actor, action, counts))
}

// TurnOffPublicLink forgets the address, for good and with the next request.
func (h *PageHandler) TurnOffPublicLink(w http.ResponseWriter, r *http.Request) {
	k, ok := h.clientMemberStart(w, r, true, h.clientKeeperAuthority)
	if !ok {
		return
	}
	var out publicLinkResponse
	var notes auditNotes
	err := h.clientMemberDo(r, k, h.clientKeeperAuthority(r, k), func(ctx context.Context, tx *sql.Tx, actor string) error {
		ended, err := endPublicLinks(ctx, tx, `workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID)
		if err != nil {
			return err
		}
		if ended > 0 {
			if err = notes.keep(h.auditClientAccess(ctx, tx, k, actor, auditActionPublicLinkOff, map[string]any{})); err != nil {
				return err
			}
		}
		out, _, err = h.readPublicLink(ctx, tx, k)
		return err
	})
	if err != nil {
		h.publicLinkError(w, "turn off public link", err)
		return
	}
	notes.announce()
	writeJSON(w, http.StatusOK, out)
}

// endPublicLinks turns off the public links of the releases that where selects.
func endPublicLinks(ctx context.Context, tx *sql.Tx, where string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, `UPDATE artifact_client_releases SET public_id=NULL,public_at=NULL,public_without_json='[]' WHERE public_id IS NOT NULL AND (`+where+`)`, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (h *PageHandler) publicLinkError(w http.ResponseWriter, op string, err error) {
	var pictures *clientPicturesError
	switch {
	case errors.Is(err, errPublicNothing):
		replyCode(w, http.StatusConflict, "public_link_nothing", "This App has only forms, and a public link leaves them out. Nothing was made public.")
	case errors.Is(err, errClientRelease):
		replyCode(w, http.StatusConflict, "public_link_changed", "Another version was approved for clients meanwhile. Look at it first; nothing was made public.")
	case errors.Is(err, errClientReleaseMissing):
		replyCode(w, http.StatusConflict, "client_release_missing", "Approve what clients can see first. A public link shows the same.")
	case errors.As(err, &pictures):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Some files can show where they were made. Confirm those with can_accept for everyone who has the link. For the others, approve what clients see again and remove the location or leave them out. Nothing was made public.", "code": "public_link_pictures", "pictures": pictures.pictures})
	default:
		h.clientMemberError(w, op, err)
	}
}
