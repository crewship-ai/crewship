package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

/*
 * Client links: a person without an account opens exactly one App. The
 * recipient is lasting, the link and the sign-ins change on it. A client has
 * no role and no grant: everything a client gets rests on the right of the
 * person who owns the App, sent the link and approved what it shows, and that
 * right is checked again in the transaction of every request.
 */

const clientLinksFlag = "artifact_client_links"

const (
	clientCookieName    = "crewship_client"
	clientHeaderName    = "X-Crewship-Client"
	clientSessionTTL    = 30 * 24 * time.Hour
	clientMaxSessions   = 20
	clientMaxRecipients = 50
	clientMaxMessages   = 500
	// clientOwnMessages of them can be the client's, so the team can always answer.
	clientOwnMessages   = 400
	clientMessageLength = 2000
	clientMessageBody   = 16 << 10
	clientActorPrefix   = "client:"
)

const (
	auditActionClientRelease       = "artifact.client_release_approved"
	auditActionClientLinkCreated   = "artifact.client_link_created"
	auditActionClientLinkRenewed   = "artifact.client_link_renewed"
	auditActionClientLinkAsked     = "artifact.client_link_requested"
	auditActionClientLinkRevoked   = "artifact.client_link_revoked"
	auditActionClientErased        = "artifact.client_data_erased"
	auditActionClientAnswersClosed = "artifact.client_answers_closed"
	auditActionClientAnswersOpened = "artifact.client_answers_opened"
	auditActionClientOpened        = "artifact.client_link_opened"
	auditActionClientAnswersSent   = "artifact.client_answers_sent"
	auditActionClientMessage       = "artifact.client_message_sent"
	auditActionClientAnswersRead   = "artifact.client_answers_read"
)

// journalArtifactClientAccess records each change of what somebody outside the
// workspace can reach, also of one entry; payload.change is the audit action.
const journalArtifactClientAccess journal.EntryType = "artifact.client_access_changed"

const clientAccessSummary = "Client access to an artifact changed"

var (
	errClientLink     = errors.New("client link not available")
	errClientStale    = errors.New("client answers changed on another device")
	errClientRelease  = errors.New("client release changed")
	errClientClosed   = errors.New("client answers are closed")
	errClientMessages = errors.New("client message limit reached")
)

type clientLimits struct {
	open, openIP, code, read, files, draft, send, message *pagePublicLimiter
	// ask is per address of the network, askMail per client who was found.
	ask, askMail *pagePublicLimiter
	// issue is per member who sends links.
	issue *pagePublicLimiter
	// Whoever reads by a public link counts by the address of the network, with
	// IPv6 by the site around it too, and all of them together by the link.
	publicRead, publicFiles publicLimits
}

// clientNetworksKept bounds the memory of one limit by network, about 5 MB.
const clientNetworksKept = 20000

// clientNetwork is whom a limit counts a visitor as: an IPv4 address, or the
// /64 of an IPv6 address, because one connection has all of that.
func clientNetwork(r *http.Request) string {
	ip := clientIP(r)
	address, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	if address = address.Unmap(); address.Is4() {
		return address.String()
	}
	prefix, err := address.WithZone("").Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}

// clientSite is the /48 of an IPv6 visitor, empty for others: one connection
// can come with many networks of /64.
func clientSite(r *http.Request) string {
	address, err := netip.ParseAddr(clientIP(r))
	if err != nil || !address.Unmap().Is6() {
		return ""
	}
	prefix, err := address.WithZone("").Prefix(48)
	if err != nil {
		return ""
	}
	return prefix.String()
}

func newClientLimits() clientLimits {
	per := func(hour, burst int) *pagePublicLimiter {
		return newPagePublicLimiter(func() int { return hour }, burst)
	}
	// Counts by the address of the network, which nobody has to have proven.
	network := func(hour, burst int) *pagePublicLimiter {
		l := per(hour, burst)
		l.most = clientNetworksKept
		return l
	}
	return clientLimits{
		open: per(20, 10), openIP: network(60, 20), code: per(pagePublicPasswordAttemptsPerHour, pagePublicPasswordBurst),
		read: per(1200, 0), files: per(2000, 0), draft: per(600, 60), send: per(30, 10), message: per(30, 10),
		ask: network(20, 5), askMail: per(3, 2), issue: per(100, 40),
		publicRead: publicLimits{network(6000, 0), network(12000, 0), per(60000, 0)}, publicFiles: publicLimits{network(12000, 0), network(12000, 0), per(120000, 0)},
	}
}

// clientAccess is what a request of a client rests on, read in its transaction.
type clientAccess struct {
	k                    artifacts.VersionKey
	id, name             string
	tokenHash, nextHash  string
	codeHash             string
	expires, nextExpires time.Time
	answersClosed        bool
	lastSeen             time.Time
	release, version     int64
	view                 map[string][]string
	forms, files         []string
	workspace, owner     string
	// pageName is what the team calls the App now; clients get the name in the
	// release.
	pageName string
	// public: anyone with the link asks, not a recipient; id is then the
	// address, and without names files that only recipients get.
	public  bool
	without []string
}

func (a clientAccess) actor() string { return clientActorPrefix + a.id }

func (h *PageHandler) clientLinksEnabled(ctx context.Context, workspace string) bool {
	on, err := featureflags.IsEnabledWith(ctx, h.pageAuthReader(ctx), workspace, clientLinksFlag)
	return err == nil && on && h.artifactProjectEnabled(context.WithValue(ctx, ctxWorkspaceID, workspace))
}

// clientStanding reads recipient id and checks that its App may be shown to it
// now: not revoked, not private, not archived, and owned by the person who sent the link and
// approved the release, who may still share it. It says nothing about who asks.
func (h *PageHandler) clientStanding(ctx context.Context, tx *sql.Tx, id string) (a clientAccess, err error) {
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	var token, next, nextExpires, code, closed, seen sql.NullString
	var expires, view, forms, files string
	err = tx.QueryRowContext(ctx, `SELECT c.id,c.name,c.workspace_id,c.page_id,c.token_hash,c.next_token_hash,c.next_expires_at,c.code_hash,c.expires_at,c.answers_closed_at,c.last_seen_at,
			rel.release,rel.version,rel.view_json,rel.forms_json,rel.files_json,p.name,w.name,p.owner_user_id
		FROM artifact_client_recipients c
		JOIN pages p ON p.id=c.page_id AND p.workspace_id=c.workspace_id AND p.private_audience=0 AND p.archived_at IS NULL AND COALESCE(p.owner_crew_id,'')=''
		JOIN artifact_version_heads hd ON hd.page_id=p.id AND hd.workspace_id=p.workspace_id AND hd.content_type='artifact_project' AND hd.shared_version>0
		JOIN workspaces w ON w.id=p.workspace_id AND w.deleted_at IS NULL
		JOIN artifact_client_releases rel ON rel.page_id=p.id AND rel.approved_by_user_id=p.owner_user_id
		WHERE c.id=? AND c.revoked_at IS NULL AND c.issued_by_user_id=p.owner_user_id`, id).Scan(
		&a.id, &a.name, &a.k.WorkspaceID, &a.k.PageID, &token, &next, &nextExpires, &code, &expires, &closed, &seen,
		&a.release, &a.version, &view, &forms, &files, &a.pageName, &a.workspace, &a.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return a, errClientLink
	}
	if err != nil {
		return a, err
	}
	if !h.clientLinksEnabled(ctx, a.k.WorkspaceID) {
		return a, errClientLink
	}
	if err = h.clientOwnerLive(ctx, a); err != nil {
		return a, err
	}
	a.tokenHash, a.nextHash, a.codeHash, a.answersClosed = token.String, next.String, code.String, closed.Valid
	a.expires, a.nextExpires, a.lastSeen = parsePageTime(expires), parsePageTime(nextExpires.String), parsePageTime(seen.String)
	return a, errors.Join(json.Unmarshal([]byte(view), &a.view), json.Unmarshal([]byte(forms), &a.forms), json.Unmarshal([]byte(files), &a.files))
}

// clientOwnerLive checks that the owner, on whose right a rests, still has it.
func (h *PageHandler) clientOwnerLive(ctx context.Context, a clientAccess) error {
	_, err := h.liveContentHumanRole(ctx, a.k.WorkspaceID, a.owner)
	if errors.Is(err, sql.ErrNoRows) {
		return errClientLink
	}
	return err
}

// clientSession is clientStanding for a request signed in to exactly this
// recipient. The path names the recipient and the cookie proves it; nothing of
// a member's session is looked at.
func (h *PageHandler) clientSession(ctx context.Context, tx *sql.Tx, r *http.Request) (clientAccess, error) {
	cookie, err := r.Cookie(clientCookieName)
	if err != nil || cookie.Value == "" {
		return clientAccess{}, errClientLink
	}
	a, err := h.clientStanding(ctx, tx, r.PathValue("id"))
	if err != nil {
		return a, err
	}
	var expires string
	err = tx.QueryRowContext(ctx, `SELECT expires_at FROM artifact_client_sessions WHERE token_hash=? AND recipient_id=?`, hashPagePublicToken(cookie.Value), a.id).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return a, errClientLink
	}
	if now := h.clock.Now(); err == nil && (!parsePageTime(expires).After(now) || !a.expires.After(now)) {
		return a, errClientLink
	}
	return a, err
}

// clientOrPublicRead runs fn for a signed-in client, or for anyone when the
// request has no sign-in and the path names a public link. An address that is
// unknown, off or not in force answers the same.
func (h *PageHandler) clientOrPublicRead(w http.ResponseWriter, r *http.Request, limit *pagePublicLimiter, public publicLimits, fn func(ctx context.Context, tx *sql.Tx, a clientAccess) error) error {
	if _, err := r.Cookie(clientCookieName); err == nil {
		return h.clientRead(r, func(ctx context.Context, tx *sql.Tx, a clientAccess) error {
			if !h.admitClient(w, limit, a.id) {
				return errClientAnswered
			}
			return fn(ctx, tx, a)
		})
	}
	// Before anything is looked up, so guessing addresses is limited too.
	if !h.admitClient(w, public.ip, clientNetwork(r)) {
		return errClientAnswered
	}
	if site := clientSite(r); site != "" && !h.admitClient(w, public.site, site) {
		return errClientAnswered
	}
	tx, err := h.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	a, err := h.publicStanding(ctx, tx, r.PathValue("id"))
	if err != nil {
		return err
	}
	if !h.admitClient(w, public.link, a.id) {
		return errClientAnswered
	}
	return fn(ctx, tx, a)
}

// clientRead runs fn on one snapshot with the check of the session.
func (h *PageHandler) clientRead(r *http.Request, fn func(ctx context.Context, tx *sql.Tx, a clientAccess) error) error {
	tx, err := h.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	a, err := h.clientSession(ctx, tx, r)
	if err != nil {
		return err
	}
	return fn(ctx, tx, a)
}

// clientWrite runs fn under the writer fence of artifacts, with check before
// and after it in the same transaction.
func (h *PageHandler) clientWrite(r *http.Request, id string, check func(context.Context, *sql.Tx) (clientAccess, error), fn func(ctx context.Context, tx *sql.Tx, a clientAccess) error) error {
	var k artifacts.VersionKey
	// Only which App to lock for; check decides everything else.
	err := h.db.QueryRowContext(r.Context(), `SELECT workspace_id,page_id FROM artifact_client_recipients WHERE id=?`, id).Scan(&k.WorkspaceID, &k.PageID)
	if errors.Is(err, sql.ErrNoRows) {
		return errClientLink
	}
	if err != nil {
		return err
	}
	ctx := context.WithValue(r.Context(), ctxWorkspaceID, k.WorkspaceID)
	var access clientAccess
	err = h.artifactProjectStore(ctx).WithWriteFence(ctx, k, func(ctx context.Context, tx *sql.Tx) (string, error) {
		a, err := check(ctx, tx)
		if err == nil && a.k != k {
			err = errClientLink
		}
		access = a
		return a.actor(), err
	}, func(tx *sql.Tx) error {
		return fn(context.WithValue(ctx, pageAuthReaderKey{}, tx), tx, access)
	})
	if errors.Is(err, artifacts.ErrDisabled) || errors.Is(err, artifacts.ErrVersionAuthority) {
		return errClientLink
	}
	return err
}

// clientChange is clientWrite for a signed-in client.
func (h *PageHandler) clientChange(r *http.Request, fn func(ctx context.Context, tx *sql.Tx, a clientAccess) error) error {
	return h.clientWrite(r, r.PathValue("id"), func(ctx context.Context, tx *sql.Tx) (clientAccess, error) {
		return h.clientSession(ctx, tx, r)
	}, fn)
}

// auditClientAccess records a change of who outside the workspace reaches the
// App, in the audit log and in the chained journal of the same transaction.
// Every member may read the journal, so fields hold no names: the recipient by
// ID only. The returned func runs after commit.
func (h *PageHandler) auditClientAccess(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, actor, action string, fields map[string]any) (func(), error) {
	if err := h.auditArtifactChange(ctx, tx, k, actor, action, fields); err != nil {
		return nil, err
	}
	return h.journalArtifactAccess(ctx, tx, k, journalArtifactClientAccess, clientAccessSummary, actor, action, fields)
}

// journalArtifactAccess appends a change of who may see or do what to the
// chained journal, on the transaction that makes it.
func (h *PageHandler) journalArtifactAccess(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, entryType journal.EntryType, summary, actor, action string, fields map[string]any) (func(), error) {
	payload := map[string]any{"page_id": k.PageID, "change": action}
	for name, value := range fields {
		payload[name] = value
	}
	entry := journal.Entry{WorkspaceID: k.WorkspaceID, Type: entryType, Severity: journal.SeverityNotice,
		ActorType: journal.ActorUser, ActorID: strings.TrimPrefix(actor, "user:"), Summary: summary, Payload: payload}
	if strings.HasPrefix(actor, clientActorPrefix) {
		entry.ActorType, entry.ActorID = journal.ActorSystem, ""
	} else if agent, ok := strings.CutPrefix(actor, "agent:"); ok {
		agent, run, _ := strings.Cut(agent, ":")
		entry.ActorType, entry.ActorID, entry.TraceID = journal.ActorAgent, agent, run
	}
	return appendAuthorizationAudit(ctx, tx, h.journal, entry)
}

// auditNotes keeps what the journal has to announce once the change is
// committed.
type auditNotes []func()

func (n *auditNotes) keep(note func(), err error) error {
	if err == nil && note != nil {
		*n = append(*n, note)
	}
	return err
}

func (n auditNotes) announce() {
	for _, note := range n {
		note()
	}
}

// admitClient answers 429 when key has used up l.
func (h *PageHandler) admitClient(w http.ResponseWriter, l *pagePublicLimiter, key string) bool {
	ok, wait := l.Allow(h.clock.Now(), key)
	if !ok {
		w.Header().Set("Retry-After", fmt.Sprint(pages.RetryAfterSeconds(wait)))
		replyCode(w, http.StatusTooManyRequests, "client_limit", "Too many tries. Wait a moment and try again; nothing was saved.")
	}
	return ok
}

func (h *PageHandler) clientError(w http.ResponseWriter, op string, err error) {
	var invalid *appkit.FormError
	switch {
	case errors.Is(err, errClientLink):
		// Whether the server sends e-mail is the same for every link, so it tells nothing about this one.
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "This link is not available.", "code": "client_link_unavailable", "new_link_by_email": h.clientMailReady()})
	case errors.Is(err, artifacts.ErrVersionNotFound):
		replyCode(w, http.StatusNotFound, "client_not_found", "This is not part of the App.")
	case errors.As(err, &invalid):
		replyFormInvalid(w, invalid)
	case errors.Is(err, errClientRelease):
		replyCode(w, http.StatusConflict, "client_release_changed", "This App has changed. Load it again and check your answers; nothing was saved.")
	case errors.Is(err, errClientStale):
		replyCode(w, http.StatusConflict, "client_answers_changed", "These answers were changed on another device. Load them again; nothing was saved.")
	case errors.Is(err, errClientClosed):
		replyCode(w, http.StatusConflict, "client_answers_closed", "Answers are closed. Nothing was saved.")
	case errors.Is(err, errClientMessages):
		replyCode(w, http.StatusConflict, "client_messages_full", "There is no room for more messages. Nothing was sent.")
	case errors.Is(err, artifacts.ErrDataInvalid):
		replyCode(w, http.StatusBadRequest, "client_request_invalid", "The request is not valid. Nothing was saved.")
	case artifactStorageRefusal(w, err):
	default:
		replyInternalError(w, h.logger, op, err)
	}
}

func replyFormInvalid(w http.ResponseWriter, invalid *appkit.FormError) {
	lines := make([]string, len(invalid.Problems))
	for i, p := range invalid.Problems {
		lines[i] = strings.TrimSpace(p.Field + " " + p.Message)
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Nothing was saved: " + strings.Join(lines, "; ") + ".", "code": "form_invalid", "problems": invalid.Problems})
}

// clientCodeMatches compares an access code. The amount of work done at once
// is bounded like that of public page passwords.
func (h *PageHandler) clientCodeMatches(hash, code, target string) (matches, admitted bool) {
	release, ok := h.clientCodes.acquire(target)
	if !ok {
		return false, false
	}
	defer release()
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(code)) == nil, true
}

// A drawing is held in memory (at most cadcraft.MaxPlot) while it is sent. More
// at once are refused, and a sending ends after clientDrawingWindow, so slow
// readers can't fill the memory or keep the places of others.
const (
	clientDrawingsAtOnce    = 32
	clientDrawingsPerClient = 4
	clientDrawingWindow     = 5 * time.Minute

	// Of these, one public link and all of them together take only a part, so a
	// link that is passed around leaves places for the others and for clients.
	publicDrawingsPerLink = 8
	publicDrawingsAtOnce  = 16
)

func newClientDrawingAdmission() *pagePasswordAdmission {
	return newPagePasswordAdmission(config.PublicPagePasswordsConfig{MaxConcurrent: clientDrawingsAtOnce, MaxConcurrentPerTarget: clientDrawingsPerClient})
}

func newPublicDrawingAdmission() *pagePasswordAdmission {
	return newPagePasswordAdmission(config.PublicPagePasswordsConfig{MaxConcurrent: publicDrawingsAtOnce, MaxConcurrentPerTarget: publicDrawingsPerLink})
}

// acquireClientDrawing takes a place for one drawing: of the client, or of the
// visitor from network and of the public link.
func (h *PageHandler) acquireClientDrawing(a clientAccess, network string) (func(), bool) {
	if !a.public {
		return h.clientPDFs.acquire(a.id)
	}
	link, ok := h.publicPDFs.acquire(a.id)
	if !ok {
		return nil, false
	}
	visitor, ok := h.clientPDFs.acquire("network " + network)
	if !ok {
		link()
		return nil, false
	}
	return func() { visitor(); link() }, true
}

func newClientCodeAdmission() *pagePasswordAdmission {
	limits, _ := (config.PublicPagePasswordsConfig{}).Resolve()
	return newPagePasswordAdmission(limits)
}

// ── Answers of one respondent ──────────────────────────────────────────────

// respondent is who fills in a form: a recipient of a link or a member. The
// server knows which from the way the request came.
type respondent struct{ recipient, member string }

func (p respondent) column() (string, string) {
	if p.recipient != "" {
		return "recipient_id", p.recipient
	}
	return "member_user_id", p.member
}

type storedAnswers struct {
	id                       string
	revision                 int64
	draft, sent, questions   sql.NullString
	savedAt, sentAt, sentKey sql.NullString
	sentVersion              sql.NullInt64
}

func loadAnswers(ctx context.Context, q pageAuthQueryer, k artifacts.VersionKey, who respondent, form string) (s storedAnswers, err error) {
	column, id := who.column()
	err = q.QueryRowContext(ctx, `SELECT id,revision,draft_json,draft_saved_at,sent_json,sent_questions,sent_version,sent_at,sent_key
		FROM artifact_client_answers WHERE workspace_id=? AND page_id=? AND form_id=? AND `+column+`=?`, k.WorkspaceID, k.PageID, form, id).
		Scan(&s.id, &s.revision, &s.draft, &s.savedAt, &s.sent, &s.questions, &s.sentVersion, &s.sentAt, &s.sentKey)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return s, err
}

type clientQuestion struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	Kind  string `json:"kind"`
}

type clientSentAnswers struct {
	SentAt  string          `json:"sent_at"`
	Version int64           `json:"version"`
	Values  json.RawMessage `json:"values"`
	// Questions are the questions as they were worded when this was sent.
	Questions json.RawMessage `json:"questions"`
}

type clientFormResponse struct {
	Form string `json:"form"`
	// Revision goes back with the next save.
	Revision     int64              `json:"revision"`
	Draft        json.RawMessage    `json:"draft"`
	DraftSavedAt string             `json:"draft_saved_at,omitempty"`
	Sent         *clientSentAnswers `json:"sent"`
	// Repeated: this very request had been saved before.
	Repeated bool `json:"repeated,omitempty"`
}

func (s storedAnswers) sentAnswers() *clientSentAnswers {
	if !s.sent.Valid {
		return nil
	}
	return &clientSentAnswers{SentAt: s.sentAt.String, Version: s.sentVersion.Int64, Values: json.RawMessage(s.sent.String), Questions: json.RawMessage(s.questions.String)}
}

func (s storedAnswers) response(form string, repeated bool) clientFormResponse {
	out := clientFormResponse{Form: form, Revision: s.revision, Sent: s.sentAnswers(), Repeated: repeated}
	if s.draft.Valid {
		out.Draft, out.DraftSavedAt = json.RawMessage(s.draft.String), s.savedAt.String
	}
	return out
}

type clientFormSave struct {
	// Release is what a client has on screen, Version what a member has.
	Release  int64          `json:"release"`
	Version  int64          `json:"version"`
	Revision int64          `json:"revision"`
	Key      string         `json:"key"`
	Values   map[string]any `json:"values"`
}

// sentKeyOf names one try to send: the key and the values as they came, so it
// can be found again when the form or the version is another one by then.
func sentKeyOf(p clientFormSave) (string, error) {
	values, err := artifacts.MarshalDataJSON(p.Values)
	return hashPagePublicToken(p.Key + "\n" + string(values)), err
}

// repeatedAnswers finds the answers that this very request sent before: the
// reply was lost. It comes before every reason to refuse a new one.
func repeatedAnswers(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, who respondent, form string, p clientFormSave) (out clientFormResponse, repeated bool, err error) {
	if p.Key == "" {
		return out, false, nil
	}
	key, err := sentKeyOf(p)
	if err != nil {
		return out, false, err
	}
	was, err := loadAnswers(ctx, tx, k, who, form)
	if err != nil || was.sentKey.String != key {
		return out, false, err
	}
	return was.response(form, true), true, nil
}

// storeAnswers saves a draft, or sends the answers when p.Key is set. It runs
// in the transaction that checked the respondent, after repeatedAnswers. sent
// reports new answers.
func (h *PageHandler) storeAnswers(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, who respondent, form appkit.Form, version int64, p clientFormSave) (out clientFormResponse, sent bool, err error) {
	var row map[string]any
	if p.Key == "" {
		row, err = form.Draft(p.Values)
	} else {
		row, err = form.Row(p.Values, h.clock.Now())
		delete(row, appkit.FormSentAt)
	}
	if err != nil {
		return out, false, err
	}
	values, err := artifacts.MarshalDataJSON(row)
	if err != nil {
		return out, false, err
	}
	now, key := tsformat.Format(h.clock.Now()), ""
	if p.Key != "" {
		if key, err = sentKeyOf(p); err != nil {
			return out, false, err
		}
	}
	was, err := loadAnswers(ctx, tx, k, who, form.ID)
	if err != nil {
		return out, false, err
	}
	// The reply to the first try was lost: it says again what is saved.
	if key == "" && was.revision == p.Revision+1 && was.draft.Valid && was.draft.String == string(values) {
		return was.response(form.ID, true), false, nil
	}
	if was.revision != p.Revision {
		return out, false, errClientStale
	}
	column, id := who.column()
	if was.id == "" {
		was.id = generateCUID()
		if err = execOneRow(ctx, tx, `INSERT INTO artifact_client_answers(id,workspace_id,page_id,`+column+`,form_id,revision) VALUES(?,?,?,?,?,1)`, was.id, k.WorkspaceID, k.PageID, id, form.ID); err != nil {
			return out, false, err
		}
	}
	if key == "" {
		err = execOneRow(ctx, tx, `UPDATE artifact_client_answers SET revision=?,draft_json=?,draft_saved_at=? WHERE id=?`, p.Revision+1, string(values), now, was.id)
	} else {
		questions := make([]clientQuestion, len(form.Fields))
		for i, field := range form.Fields {
			questions[i] = clientQuestion{field.Name, field.Label, field.Kind}
		}
		asked, marshalErr := artifacts.MarshalDataJSON(questions)
		if marshalErr != nil {
			return out, false, marshalErr
		}
		err = execOneRow(ctx, tx, `UPDATE artifact_client_answers SET revision=?,draft_json=NULL,draft_saved_at=NULL,sent_json=?,sent_questions=?,sent_version=?,sent_at=?,sent_key=? WHERE id=?`,
			p.Revision+1, string(values), string(asked), version, now, key, was.id)
	}
	if err != nil {
		return out, false, err
	}
	saved, err := loadAnswers(ctx, tx, k, who, form.ID)
	return saved.response(form.ID, false), key != "", err
}

// ── Messages with one recipient ────────────────────────────────────────────

type clientMessage struct {
	ID string `json:"id"`
	// AuthorKind is client or member. The server sets it from the way the
	// message came, and nobody can choose it.
	AuthorKind string `json:"author_kind"`
	AuthorName string `json:"author_name"`
	Body       string `json:"body"`
	CreatedAt  string `json:"created_at"`
}

type clientMessagesResponse struct {
	Messages []clientMessage `json:"messages"`
}

// clientTeamName is what a client reads for the people behind the App.
func clientTeamName(lang string) string {
	if lang == "cs" {
		return "Tým"
	}
	return "Team"
}

// clientAppLanguage is the language of what clients see now.
func clientAppLanguage(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey) (string, error) {
	source, err := releasedApp(ctx, tx, k)
	return appkit.Language(source), err
}

// releasedApp is the app.json that clients see now, empty without a release.
func releasedApp(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey) ([]byte, error) {
	var version int64
	err := tx.QueryRowContext(ctx, `SELECT version FROM artifact_client_releases WHERE page_id=? AND workspace_id=?`, k.PageID, k.WorkspaceID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	manifest, err := artifacts.ReadVersionTx(ctx, tx, k, version)
	return manifest.Files[appkit.EntryPoint].Content, err
}

// listClientMessages reads the messages with one client. reader is client, or
// the standing of a member: only the client and the owner read the address of a
// client without a name.
func listClientMessages(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, recipient, reader string) (out []clientMessage, err error) {
	out = []clientMessage{}
	lang, err := clientAppLanguage(ctx, tx, k)
	if err != nil {
		return nil, err
	}
	// A member without a name is the team; an address is never given out.
	rows, err := tx.QueryContext(ctx, `SELECT m.id,m.author_kind,CASE WHEN m.author_kind<>'client' THEN COALESCE(NULLIF(trim(u.full_name),''),?) WHEN c.name=c.email AND ? NOT IN ('client','owner') THEN ? ELSE c.name END,m.body,m.created_at
		FROM artifact_client_messages m JOIN artifact_client_recipients c ON c.id=m.recipient_id LEFT JOIN users u ON u.id=m.author_user_id
		WHERE m.workspace_id=? AND m.page_id=? AND m.recipient_id=? ORDER BY m.created_at,m.rowid`, clientTeamName(lang), reader, clientWithoutName, k.WorkspaceID, k.PageID, recipient)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m clientMessage
		if err = rows.Scan(&m.ID, &m.AuthorKind, &m.AuthorName, &m.Body, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type clientMessageRequest struct {
	Key  string `json:"key"`
	Body string `json:"body"`
}

// addClientMessage saves a message once, however often it is sent. member is
// empty for a message of the client.
func (h *PageHandler) addClientMessage(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, recipient, member string, p clientMessageRequest) (fresh bool, err error) {
	body, problem := appkit.LongText(p.Body, clientMessageLength)
	if problem != nil {
		return false, &appkit.FormError{Problems: []appkit.FormProblem{{Field: "body", Code: problem.Code, Message: problem.Message, Limit: problem.Limit}}}
	}
	if body == "" {
		return false, &appkit.FormError{Problems: []appkit.FormProblem{{Field: "body", Code: "required", Message: "is required"}}}
	}
	id := "cm-" + hashPagePublicToken(strings.Join([]string{recipient, member, p.Key, body}, "\n"))[:40]
	var used, own int
	var known bool
	if err = tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER (WHERE author_kind='client'),COALESCE(max(id=?),0) FROM artifact_client_messages WHERE recipient_id=?`, id, recipient).Scan(&used, &own, &known); err != nil || known {
		return false, err
	}
	if used >= clientMaxMessages || member == "" && own >= clientOwnMessages {
		return false, errClientMessages
	}
	kind := "client"
	if member != "" {
		kind = "member"
	}
	err = execOneRow(ctx, tx, `INSERT INTO artifact_client_messages(id,workspace_id,page_id,recipient_id,author_kind,author_user_id,body,created_at) VALUES(?,?,?,?,?,NULLIF(?,''),?,?)`,
		id, k.WorkspaceID, k.PageID, recipient, kind, member, body, tsformat.Format(h.clock.Now()))
	return err == nil, err
}

// clientForm finds an approved form in the approved version.
func (a clientAccess) form(ctx context.Context, tx *sql.Tx, name string) (appkit.Form, error) {
	if !slices.Contains(a.forms, name) {
		return appkit.Form{}, artifacts.ErrVersionNotFound
	}
	return answersForm(ctx, tx, a.k, a.version, name)
}

// answersForm finds a form in a saved version that keeps answers per person.
func answersForm(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, version int64, name string) (appkit.Form, error) {
	manifest, err := artifacts.ReadVersionTx(ctx, tx, k, version)
	if err != nil {
		return appkit.Form{}, err
	}
	form, ok := appkit.FindForm(manifest.Files[appkit.EntryPoint].Content, name)
	if !ok || !form.Answers || manifest.EntryPoint != appkit.EntryPoint {
		return appkit.Form{}, artifacts.ErrVersionNotFound
	}
	return form, nil
}
