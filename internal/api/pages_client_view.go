package api

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

/*
 * What a client can call: /api/v1/client/{id}/… and nothing else. The routes
 * have no member sign-in in front of them, and no handler here reads one.
 */

type clientOpenResponse struct {
	Opened    bool   `json:"opened"`
	ExpiresAt string `json:"expires_at"`
}

type clientViewer struct {
	// Kind is client, or public for anyone with the link, who has no name and
	// never answers.
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	CanAnswer bool   `json:"can_answer"`
}

type clientSourceFile struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	MediaType string `json:"media_type"`
}

type clientAttachment struct {
	artifacts.AttachedFile
	Inline bool `json:"inline"`
	// URL is for the reader of this response only.
	URL string `json:"url"`
}

type clientAppResponse struct {
	// Name is what the approved version calls the App. Renaming the App changes
	// it only with the next approval.
	Name string `json:"name"`
	// SharedBy is the workspace; a public link does not tell it.
	SharedBy string `json:"shared_by,omitempty"`
	// Release goes back with every save.
	Release     int64              `json:"release"`
	Version     int64              `json:"version"`
	Files       []clientSourceFile `json:"files"`
	Attachments []clientAttachment `json:"attachments"`
	Drawings    []clientAppDrawing `json:"drawings"`
	Forms       []string           `json:"forms"`
	Viewer      clientViewer       `json:"viewer"`
	// ExpiresAt is left out for a public link, which has no end.
	ExpiresAt string `json:"expires_at,omitempty"`
}

type clientDocument struct {
	ID    string         `json:"id"`
	Value map[string]any `json:"value"`
	// DoneIn names the collections in which a task is ticked. The server looks,
	// because a client gets no ID to look with.
	DoneIn []string `json:"done_in,omitempty"`
	// Author is set for an entry of a diary, and is always the team.
	Author *clientAuthor `json:"author,omitempty"`
	// Photos of the row, when the approved App shows them.
	Photos []clientPhoto `json:"photos,omitempty"`
}

type clientPhoto struct {
	Alt       string          `json:"alt"`
	MediaType string          `json:"media_type"`
	Large     clientPhotoCopy `json:"large"`
	Small     clientPhotoCopy `json:"small"`
}

type clientPhotoCopy struct {
	artifactEntryPhotoCopy
	// URL is for the reader of this response only.
	URL string `json:"url"`
}

// clientFileAddress is where a client reads the file, drawing or photo with
// this digest.
func clientFileAddress(client string) func(sha256 string) string {
	return func(sha256 string) string { return "/api/v1/client/" + client + "/files/" + sha256 }
}

type clientAuthor struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type clientCollection struct {
	Collection string           `json:"collection"`
	Documents  []clientDocument `json:"documents"`
}

type clientDataResponse struct {
	Release     int64              `json:"release"`
	Collections []clientCollection `json:"collections"`
}

type clientSentResponse struct {
	Sent     bool `json:"sent"`
	Repeated bool `json:"repeated"`
}

type clientClosedResponse struct {
	Closed bool `json:"closed"`
}

type clientLinkAskedResponse struct {
	Accepted bool `json:"accepted"`
}

func setClientHeaders(w http.ResponseWriter) {
	setPublicPageHeaders(w)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
}

// clientOwnRequest accepts a write only from the client page of this server.
// Unlike the general check of origins, a request without Origin is refused:
// every browser sends it with a write, and no other program writes here.
func clientOwnRequest(w http.ResponseWriter, r *http.Request) bool {
	setClientHeaders(w)
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	origin := strings.TrimRight(strings.TrimSpace(r.Header.Get("Origin")), "/")
	if kind != "application/json" || r.Header.Get(clientHeaderName) != "1" || !originAllowed(origin, expectedSelfOrigin(r)) {
		replyCode(w, http.StatusForbidden, "client_origin", "This request did not come from the page of the link.")
		return false
	}
	return true
}

// clientOverHTTPS reports whether the browser talks to this server over HTTPS.
// The origin has been checked, so its scheme is that of the page.
func clientOverHTTPS(r *http.Request) bool {
	origin, err := url.Parse(r.Header.Get("Origin"))
	return RequestScheme(r) == "https" || err == nil && origin.Scheme == "https"
}

// clientLocalHost reports a server reached inside its own network, where a
// link may be opened without HTTPS.
func clientLocalHost(r *http.Request) bool {
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return strings.EqualFold(host, "localhost") || ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

func readClientBody(w http.ResponseWriter, r *http.Request, limit int64, out any, fields ...string) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		replyCode(w, http.StatusRequestEntityTooLarge, "client_too_long", "This is too long. Shorten it; nothing was saved.")
		return false
	}
	if artifacts.DecodeDataJSON(raw, out, fields...) != nil {
		replyCode(w, http.StatusBadRequest, "client_request_invalid", "The request is not valid. Nothing was saved.")
		return false
	}
	return true
}

// OpenClientLink exchanges the token of a link, and its access code, for a
// cookie that works for this one recipient.
func (h *PageHandler) OpenClientLink(w http.ResponseWriter, r *http.Request) {
	if !clientOwnRequest(w, r) || !h.admitClient(w, h.clients.openIP, clientNetwork(r)) {
		return
	}
	secure := clientOverHTTPS(r)
	if !secure && !clientLocalHost(r) {
		replyCode(w, http.StatusBadRequest, "https_required", "This link works only over HTTPS. Ask the person who sent it for the right address.")
		return
	}
	var p struct {
		Token string `json:"token"`
		Code  string `json:"code"`
	}
	id := r.PathValue("id")
	if !readClientBody(w, r, 4<<10, &p, "token", "code") {
		return
	}
	hash := hashPagePublicToken(p.Token)
	// Which of the two links this is; both comparisons always run.
	match := func(a clientAccess) (next bool, ok bool) {
		now := h.clock.Now()
		current := subtle.ConstantTimeCompare([]byte(hash), []byte(a.tokenHash)) == 1 && a.expires.After(now)
		next = subtle.ConstantTimeCompare([]byte(hash), []byte(a.nextHash)) == 1 && a.nextExpires.After(now)
		return next && !current, current || next
	}
	var before clientAccess
	err := h.clientSnapshot(r, id, func(a clientAccess) error {
		before = a
		if _, ok := match(a); !ok {
			return errClientLink
		}
		return nil
	})
	if err != nil {
		h.clientError(w, "open client link", err)
		return
	}
	// Only the holder of the link uses up the tries of this client. A stranger
	// with a wrong token has those of the address of the network, above.
	if !h.admitClient(w, h.clients.open, id) {
		return
	}
	if before.codeHash != "" {
		if p.Code == "" {
			replyCode(w, http.StatusUnauthorized, "client_code_required", "Enter the access code you were given.")
			return
		}
		if !h.admitClient(w, h.clients.code, id) {
			return
		}
		matches, admitted := h.clientCodeMatches(before.codeHash, p.Code, id)
		if !admitted {
			w.Header().Set("Retry-After", "1")
			replyCode(w, http.StatusTooManyRequests, "client_limit", "Too many tries at once. Try again in a moment.")
			return
		}
		if !matches {
			replyCode(w, http.StatusUnauthorized, "client_code_wrong", "This access code is not right.")
			return
		}
	}
	session, sessionHash, err := mintPagePublicToken()
	if err != nil {
		h.clientError(w, "open client link", err)
		return
	}
	now := h.clock.Now()
	var expires time.Time
	err = h.clientWrite(r, id, func(ctx context.Context, tx *sql.Tx) (clientAccess, error) { return h.clientStanding(ctx, tx, id) },
		func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
			next, ok := match(a)
			if !ok || a.codeHash != before.codeHash {
				return errClientLink
			}
			expires = a.expires
			if next {
				// The recipient has the link asked for by e-mail: it takes the place
				// of the one before, whose sign-ins end.
				expires = a.nextExpires
				if err := execOneRow(ctx, tx, `UPDATE artifact_client_recipients SET token_hash=next_token_hash,expires_at=next_expires_at,next_token_hash=NULL,next_expires_at=NULL WHERE id=?`, id); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_client_sessions WHERE recipient_id=?`, id); err != nil {
					return err
				}
			}
			if limit := now.Add(clientSessionTTL); limit.Before(expires) {
				expires = limit
			}
			stamp := tsformat.Format(now)
			// Tapping the link again on one device is not another device. The
			// cookie proves nothing here but which sign-in of this client ends.
			if cookie, err := r.Cookie(clientCookieName); err == nil {
				if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_client_sessions WHERE token_hash=? AND recipient_id=?`, hashPagePublicToken(cookie.Value), id); err != nil {
					return err
				}
			}
			// The oldest device gives way, so a forwarded link has an end too.
			if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_client_sessions WHERE recipient_id=?1 AND (expires_at<=?2 OR token_hash NOT IN (SELECT token_hash FROM artifact_client_sessions WHERE recipient_id=?1 ORDER BY created_at DESC,token_hash LIMIT ?3))`, id, stamp, clientMaxSessions-1); err != nil {
				return err
			}
			if err := execOneRow(ctx, tx, `INSERT INTO artifact_client_sessions(token_hash,recipient_id,created_at,expires_at) VALUES(?,?,?,?)`, sessionHash, id, stamp, tsformat.Format(expires)); err != nil {
				return err
			}
			return h.recordClientVisit(ctx, tx, r, a, "sign_in")
		})
	if err != nil {
		h.clientError(w, "open client link", err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: clientCookieName, Value: session, Path: "/api/v1/client/" + id + "/", Expires: expires, MaxAge: int(expires.Sub(now).Seconds()), HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode})
	writeJSON(w, http.StatusOK, clientOpenResponse{Opened: true, ExpiresAt: expires.UTC().Format(time.RFC3339)})
}

// clientSnapshot reads the standing of recipient id without a sign-in.
func (h *PageHandler) clientSnapshot(r *http.Request, id string, fn func(clientAccess) error) error {
	tx, err := h.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	a, err := h.clientStanding(r.Context(), tx, id)
	if err != nil {
		return err
	}
	return fn(a)
}

// recordClientVisit notes that the link is in use, and roughly from where.
func (h *PageHandler) recordClientVisit(ctx context.Context, tx *sql.Tx, r *http.Request, a clientAccess, how string) error {
	if err := execOneRow(ctx, tx, `UPDATE artifact_client_recipients SET last_seen_at=? WHERE id=?`, tsformat.Format(h.clock.Now()), a.id); err != nil {
		return err
	}
	return h.auditArtifactChange(ctx, tx, a.k, a.actor(), auditActionClientOpened, map[string]any{"recipient_id": a.id, "how": how, "network": networkHint(clientIP(r))})
}

// CloseClientLink signs this device out.
func (h *PageHandler) CloseClientLink(w http.ResponseWriter, r *http.Request) {
	if !clientOwnRequest(w, r) {
		return
	}
	id := r.PathValue("id")
	if cookie, err := r.Cookie(clientCookieName); err == nil {
		if _, err = h.db.ExecContext(r.Context(), `DELETE FROM artifact_client_sessions WHERE token_hash=? AND recipient_id=?`, hashPagePublicToken(cookie.Value), id); err != nil {
			h.clientError(w, "close client link", err)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: clientCookieName, Path: "/api/v1/client/" + id + "/", MaxAge: -1, HttpOnly: true, Secure: clientOverHTTPS(r), SameSite: http.SameSiteStrictMode})
	}
	writeJSON(w, http.StatusOK, clientClosedResponse{Closed: true})
}

// GetClientApp is the approved release: the declaration of the App and the
// files it may show.
func (h *PageHandler) GetClientApp(w http.ResponseWriter, r *http.Request) {
	setClientHeaders(w)
	var out clientAppResponse
	var seen time.Time
	public := false
	err := h.clientOrPublicRead(w, r, h.clients.read, h.clients.publicRead, func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
		seen, public = a.lastSeen, a.public
		drawings, err := releasedDrawings(ctx, tx, a.k, a.release)
		if err != nil {
			return err
		}
		out, err = clientAppOf(ctx, tx, a, drawings, clientFileAddress(a.id))
		return err
	})
	if err == nil && !public && seen.UTC().Format(time.DateOnly) != h.clock.Now().UTC().Format(time.DateOnly) {
		// A device stays signed in for weeks, so its visits are noted by day.
		err = h.clientChange(r, func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
			return h.recordClientVisit(ctx, tx, r, a, "visit")
		})
	}
	h.replyClient(w, "read client app", err, out)
}

// clientAppOf is what a client of a is given of the App. The owner's preview is
// made here too, so it can't show anything else. A drawing without a
// PDF is left out, which only a preview can have. address is where a file is.
func clientAppOf(ctx context.Context, tx *sql.Tx, a clientAccess, drawings []clientDrawing, address func(sha256 string) string) (out clientAppResponse, err error) {
	manifest, err := artifacts.ReadVersionTx(ctx, tx, a.k, a.version)
	if err != nil {
		return out, err
	}
	attached, err := a.attachments(ctx, tx)
	if err != nil {
		return out, err
	}
	source := manifest.Files[appkit.EntryPoint]
	if source.Content, err = a.app(source.Content); err != nil {
		return out, err
	}
	out = clientAppResponse{Name: appkit.Title(source.Content), SharedBy: a.workspace, Release: a.release, Version: a.version, Forms: a.forms, Attachments: []clientAttachment{}, Drawings: []clientAppDrawing{},
		Files:  []clientSourceFile{{appkit.EntryPoint, string(source.Content), source.MediaType}},
		Viewer: clientViewer{Kind: "client", Name: a.name, CanAnswer: !a.answersClosed}, ExpiresAt: a.expires.UTC().Format(time.RFC3339)}
	if a.public {
		out.SharedBy, out.Forms, out.Viewer, out.ExpiresAt = "", []string{}, clientViewer{Kind: "public"}, ""
	}
	// The App names the collections it shows; the declaration of the
	// others stays with the team.
	if named := appkit.UseOf(source.Content).Named; len(named) > 0 {
		declared, err := json.Marshal(map[string]any{"schema_version": 1, "collections": named})
		if err != nil {
			return out, err
		}
		out.Files = append(out.Files, clientSourceFile{"dashboard.json", string(declared), "application/json"})
	}
	for _, file := range attached {
		out.Attachments = append(out.Attachments, clientAttachment{file, artifactFileInlineTypes[file.MediaType], address(file.SHA256)})
	}
	for _, d := range drawings {
		if d.State != "ready" || slices.Contains(a.without, d.Path) {
			continue
		}
		out.Drawings = append(out.Drawings, clientAppDrawing{d.Path, *d.PDF, d.Unchecked, d.Missing, address(d.PDF.SHA256)})
	}
	return out, nil
}

// errClientAnswered: the response has been written inside the transaction.
var errClientAnswered = errors.New("client request answered")

func (h *PageHandler) replyClient(w http.ResponseWriter, op string, err error, out any) {
	switch {
	case errors.Is(err, errClientAnswered):
	case err != nil:
		h.clientError(w, op, err)
	default:
		writeJSON(w, http.StatusOK, out)
	}
}

func (a clientAccess) attachments(ctx context.Context, tx *sql.Tx) ([]artifacts.AttachedFile, error) {
	files, err := artifacts.VersionFilesTx(ctx, tx, a.k, a.version)
	return slices.DeleteFunc(files, func(f artifacts.AttachedFile) bool {
		return !slices.Contains(a.files, f.Path) || slices.Contains(a.without, f.Path)
	}), err
}

// GetClientFile serves an approved file of the release, its copy of the PDF of
// a drawing, or a photo of a row the client sees.
func (h *PageHandler) GetClientFile(w http.ResponseWriter, r *http.Request) {
	setClientHeaders(w)
	var k artifacts.VersionKey
	var file artifacts.AttachedFile
	var pdf *drawingPDF
	done := func() {}
	defer func() { done() }()
	err := h.clientOrPublicRead(w, r, h.clients.files, h.clients.publicFiles, func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
		files, err := a.attachments(ctx, tx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(files, func(f artifacts.AttachedFile) bool { return f.SHA256 == r.PathValue("sha256") })
		if i < 0 {
			if pdf, err = releasedDrawing(ctx, tx, a, r.PathValue("sha256"), func() error {
				release, ok := h.acquireClientDrawing(a, clientNetwork(r))
				if !ok {
					w.Header().Set("Retry-After", "5")
					replyCode(w, http.StatusTooManyRequests, "client_limit", "Too many drawings are being read at once. Try again in a moment.")
					return errClientAnswered
				}
				done = release
				return nil
			}); err == nil && pdf == nil {
				k = a.k
				file, err = clientPhotoFile(ctx, tx, a, r.PathValue("sha256"))
			}
			return err
		}
		k, file = a.k, files[i]
		return nil
	})
	if err != nil {
		h.replyClient(w, "read client file", err, nil)
		return
	}
	if pdf != nil {
		// Without a deadline, in tests only, the sending just takes as long as it takes.
		controller := http.NewResponseController(w)
		_ = controller.SetWriteDeadline(time.Now().Add(clientDrawingWindow))
		serveDrawingPDF(w, r, *pdf, cacheNothing)
		// The connection may serve other requests.
		_ = controller.SetWriteDeadline(time.Time{})
		return
	}
	h.serveArtifactFile(w, r, k, file, cacheNothing)
}

// GetClientData serves the approved fields of the live data.
func (h *PageHandler) GetClientData(w http.ResponseWriter, r *http.Request) {
	setClientHeaders(w)
	var out clientDataResponse
	err := h.clientOrPublicRead(w, r, h.clients.read, h.clients.publicRead, func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
		var err error
		out, err = clientAppData(ctx, tx, a, clientFileAddress(a.id))
		return err
	})
	h.replyClient(w, "read client data", err, out)
}

// clientAppData is clientData for the version of a. address is where a photo is.
func clientAppData(ctx context.Context, tx *sql.Tx, a clientAccess, address func(sha256 string) string) (clientDataResponse, error) {
	manifest, err := artifacts.ReadVersionTx(ctx, tx, a.k, a.version)
	if err != nil {
		return clientDataResponse{}, err
	}
	source := manifest.Files[appkit.EntryPoint].Content
	use, err := a.use(source)
	if err != nil {
		return clientDataResponse{}, err
	}
	a.view = a.fields(use)
	return clientData(ctx, tx, a, use, clientTeamName(appkit.Language(source)), address)
}

// clientPhotoFile finds a photo by its digest among those clientData gives.
func clientPhotoFile(ctx context.Context, tx *sql.Tx, a clientAccess, sha256 string) (artifacts.AttachedFile, error) {
	manifest, err := artifacts.ReadVersionTx(ctx, tx, a.k, a.version)
	if err != nil {
		return artifacts.AttachedFile{}, err
	}
	use, err := a.use(manifest.Files[appkit.EntryPoint].Content)
	if err != nil {
		return artifacts.AttachedFile{}, err
	}
	var collections []string
	for name, shown := range use.Collections {
		if _, approved := a.view[name]; approved && shown.Photos {
			collections = append(collections, name)
		}
	}
	return artifacts.ShownPhotoTx(ctx, tx, a.k, collections, sha256)
}

// clientData copies the approved fields out of each document and nothing else:
// no nested value, author, run or time. Photos go with a row when the approved
// version shows them in its cards. The ID of a document is given only
// when app.json names it; the others are counted. Of an entry that waits
// for the owner they get the form approved last, or nothing, and nothing says so.
func clientData(ctx context.Context, tx *sql.Tx, a clientAccess, use appkit.Use, team string, address func(sha256 string) string) (clientDataResponse, error) {
	out := clientDataResponse{Release: a.release, Collections: []clientCollection{}}
	names := make([]string, 0, len(a.view))
	for name := range a.view {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		shown, ok := use.Collections[name]
		if !ok {
			continue
		}
		collection := clientCollection{Collection: name, Documents: []clientDocument{}}
		done, err := clientDone(ctx, tx, a.k, shown.Done)
		if err != nil {
			return out, err
		}
		photos := map[string][]artifacts.EntryPhoto{}
		if shown.Photos {
			if photos, err = artifacts.ClientPhotosTx(ctx, tx, a.k, name); err != nil {
				return out, err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,value_json FROM artifact_client_documents WHERE workspace_id=? AND page_id=? AND collection=? ORDER BY id`, a.k.WorkspaceID, a.k.PageID, name)
		if err != nil {
			return out, err
		}
		for count := 1; rows.Next(); count++ {
			var id, raw string
			var value map[string]any
			if err = rows.Scan(&id, &raw); err != nil {
				break
			}
			named := slices.Contains(shown.Documents, id)
			if !named && !shown.Rows {
				continue
			}
			if err = json.Unmarshal([]byte(raw), &value); err != nil {
				break
			}
			// No document can have an ID with this sign.
			document := clientDocument{ID: fmt.Sprintf("#%d", count), Value: map[string]any{}}
			if named {
				document.ID = id
			}
			for _, state := range shown.Done {
				if done[state][id] {
					document.DoneIn = append(document.DoneIn, state)
				}
			}
			if shown.Diary {
				document.Author = &clientAuthor{Name: team, Kind: "member"}
			}
			for _, p := range projectEntryPhotos(artifacts.DataDocument{Photos: photos[id]}).Photos {
				document.Photos = append(document.Photos, clientPhoto{p.Alt, p.MediaType, clientPhotoCopy{p.Large, address(p.Large.SHA256)}, clientPhotoCopy{p.Small, address(p.Small.SHA256)}})
			}
			for _, field := range a.view[name] {
				switch v := value[field].(type) {
				case string, float64, bool:
					document.Value[field] = v
				}
			}
			collection.Documents = append(collection.Documents, document)
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return out, err
		}
		out.Collections = append(out.Collections, collection)
	}
	return out, nil
}

// clientDone reads which tasks are ticked, by collection of states and task.
func clientDone(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, states []string) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	for _, state := range states {
		out[state] = map[string]bool{}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM artifact_client_documents WHERE workspace_id=? AND page_id=? AND collection=? AND json_type(value_json,'$.done')='true'`, k.WorkspaceID, k.PageID, state)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			out[state][id] = true
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GetClientForm returns the client's own draft and what was sent last.
func (h *PageHandler) GetClientForm(w http.ResponseWriter, r *http.Request) {
	setClientHeaders(w)
	var out clientFormResponse
	err := h.clientRead(r, func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
		if !h.admitClient(w, h.clients.read, a.id) {
			return errClientAnswered
		}
		form, err := a.form(ctx, tx, r.PathValue("form"))
		if err != nil {
			return err
		}
		saved, err := loadAnswers(ctx, tx, a.k, respondent{recipient: a.id}, form.ID)
		out = saved.response(form.ID, false)
		return err
	})
	h.replyClient(w, "read client form", err, out)
}

func (h *PageHandler) SaveClientDraft(w http.ResponseWriter, r *http.Request) {
	h.saveClientForm(w, r, h.clients.draft, false)
}

func (h *PageHandler) SendClientForm(w http.ResponseWriter, r *http.Request) {
	h.saveClientForm(w, r, h.clients.send, true)
}

func (h *PageHandler) saveClientForm(w http.ResponseWriter, r *http.Request, limit *pagePublicLimiter, send bool) {
	if !clientOwnRequest(w, r) || !h.admitClientSession(w, r, limit) {
		return
	}
	var p clientFormSave
	if !readClientBody(w, r, artifactFormMaxBody, &p, "release", "revision", "key", "values") {
		return
	}
	if p.Release < 1 || p.Revision < 0 || send != artifactFormKey.MatchString(p.Key) || !send && p.Key != "" {
		h.clientError(w, "", artifacts.ErrDataInvalid)
		return
	}
	var out clientFormResponse
	var notify string
	err := h.clientChange(r, func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
		if saved, repeated, err := repeatedAnswers(ctx, tx, a.k, respondent{recipient: a.id}, r.PathValue("form"), p); err != nil || repeated {
			out = saved
			return err
		}
		if a.release != p.Release {
			return errClientRelease
		}
		form, err := a.form(ctx, tx, r.PathValue("form"))
		if err != nil {
			return err
		}
		if a.answersClosed {
			return errClientClosed
		}
		var sent bool
		if out, sent, err = h.storeAnswers(ctx, tx, a.k, respondent{recipient: a.id}, form, a.version, p); err != nil || !sent {
			return err
		}
		if err = h.auditArtifactChange(ctx, tx, a.k, a.actor(), auditActionClientAnswersSent, map[string]any{"recipient_id": a.id, "form": form.ID, "version": a.version, "release": a.release}); err != nil {
			return err
		}
		notify = a.owner
		return h.tellOwner(ctx, tx, a, clientInboxSource)
	})
	if err == nil {
		h.noticeSent(notify, "client_answers")
	}
	h.replyClient(w, "save client form", err, out)
}

// What the source ID of a notice about a client starts with.
const (
	clientInboxSource  = "client-answers:"
	clientInboxMessage = "client-message:"
)

// tellOwner puts one notice of a kind per client and App into the owner's
// Inbox. The next one of the kind refreshes it. It names the App and the client
// and quotes nothing, because an Inbox can be forwarded to other channels.
func (h *PageHandler) tellOwner(ctx context.Context, tx *sql.Tx, a clientAccess, source string) error {
	title, body, subkind := "%s sent answers in %s", "Open the App to read them.", "client_answers"
	if source == clientInboxMessage {
		title, body, subkind = "%s sent a message in %s", "Open the App to read and answer it.", "client_message"
	}
	return inbox.UpsertTx(ctx, tx, h.logger, inbox.Item{
		WorkspaceID: a.k.WorkspaceID, Kind: inbox.KindMessage, SourceID: source + a.id + ":" + a.owner, TargetUserID: a.owner,
		Title: fmt.Sprintf(title, a.name, a.pageName), BodyMD: body,
		SenderType: "system", SenderName: "Artifacts",
		Payload: map[string]any{"subkind": subkind, "page_id": a.k.PageID, "recipient_id": a.id, "url": artifactCanonicalURL(a.k.PageID, a.k.WorkspaceID) + "&clients=1"},
	})
}

// noticeSent refreshes the open Inbox of owner after a commit.
func (h *PageHandler) noticeSent(owner, source string) {
	if owner != "" && h.hub != nil {
		h.hub.BroadcastChannel("user", owner, "inbox.updated", map[string]string{"source": source})
	}
}

// admitClientSession checks the sign-in before a body is read and counts the
// write. What the write rests on is checked again in its transaction.
func (h *PageHandler) admitClientSession(w http.ResponseWriter, r *http.Request, limit *pagePublicLimiter) bool {
	err := h.clientRead(r, func(_ context.Context, _ *sql.Tx, a clientAccess) error {
		if !h.admitClient(w, limit, a.id) {
			return errClientAnswered
		}
		return nil
	})
	if err != nil {
		h.replyClient(w, "admit client", err, nil)
	}
	return err == nil
}

func (h *PageHandler) ListClientMessages(w http.ResponseWriter, r *http.Request) {
	setClientHeaders(w)
	var out clientMessagesResponse
	err := h.clientRead(r, func(ctx context.Context, tx *sql.Tx, a clientAccess) (err error) {
		if !h.admitClient(w, h.clients.read, a.id) {
			return errClientAnswered
		}
		out.Messages, err = listClientMessages(ctx, tx, a.k, a.id, "client")
		return err
	})
	h.replyClient(w, "read client messages", err, out)
}

func (h *PageHandler) SendClientMessage(w http.ResponseWriter, r *http.Request) {
	if !clientOwnRequest(w, r) || !h.admitClientSession(w, r, h.clients.message) {
		return
	}
	var p clientMessageRequest
	if !readClientBody(w, r, clientMessageBody, &p, "key", "body") {
		return
	}
	if !artifactFormKey.MatchString(p.Key) {
		h.clientError(w, "", artifacts.ErrDataInvalid)
		return
	}
	var fresh bool
	var notify string
	err := h.clientChange(r, func(ctx context.Context, tx *sql.Tx, a clientAccess) (err error) {
		if fresh, err = h.addClientMessage(ctx, tx, a.k, a.id, "", p); err != nil || !fresh {
			return err
		}
		if err = h.auditArtifactChange(ctx, tx, a.k, a.actor(), auditActionClientMessage, map[string]any{"recipient_id": a.id}); err != nil {
			return err
		}
		notify = a.owner
		return h.tellOwner(ctx, tx, a, clientInboxMessage)
	})
	if err == nil {
		h.noticeSent(notify, "client_message")
	}
	h.replyClient(w, "send client message", err, clientSentResponse{Sent: true, Repeated: !fresh})
}
