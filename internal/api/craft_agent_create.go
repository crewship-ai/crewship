package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// An agent creates a Craft document (craft_create, docs/specs/craft-native.md).
//
// It follows an App an agent creates (CreateArtifactProject): the run of a
// person's own message in their private chat makes a document that person owns,
// private to them, recorded in artifact_project_origins. The agent gets nothing
// the person does not have, and sharing stays with the person. The first
// version is the application's empty document, or a file the run may read
// (/output/<agent>/ and /crew/shared/), published through the same checks,
// limits and engine validation as a person's own upload.

const (
	craftCreateNameRunes = 120
	// craftCreateSlugPrefix starts the slug of a document an agent created.
	craftCreateSlugPrefix = "craft-"
)

// agentCreatedPublication is the server's own first version of a document an
// agent creates; initializeFrom accepts nothing else for such a Page.
type agentCreatedPublication struct {
	manager *craftNativeAgentManager
	run     artifactRunAuthority
	pageID  string
	version int64 // set once published
	// from checks, in the transaction that stores the first version, the right
	// to the document this one is made from, and records there what was made of
	// it; refusal is its answer.
	from    craftCreateFrom
	refusal error
	// confirmed: the person confirmed the call that makes it, and the run may
	// have ended since.
	confirmed bool
}

// craftCreateFrom is agentCreatedPublication.from. It names the version the new
// document was made from, for the audit, or nil.
type craftCreateFrom func(ctx context.Context, tx *sql.Tx, pageID string, version int64) (*craftMadeFrom, error)

// craftCreated is what the agent, the CLI and the chat card get.
type craftCreated struct {
	Status  string `json:"status"`
	PageID  string `json:"page_id"`
	Slug    string `json:"slug"`
	App     string `json:"app"`
	Name    string `json:"name"`
	Format  string `json:"format"`
	Version int64  `json:"version"`
	URL     string `json:"url"`
	// Existing: this request had already made the document.
	Existing bool `json:"existing,omitempty"`
	// MadeFrom and Stored: the Word version a PDF was made from, and how the
	// PDF compares with it.
	MadeFrom *craftMadeFrom  `json:"made_from,omitempty"`
	Stored   json.RawMessage `json:"stored,omitempty"`
	// Start saves the agent the calls that would look the same things up; it is
	// left out when the engine is not ready.
	Start *craftCreateStart `json:"start,omitempty"`
}

// craftCreateStart is craftagent.Start with the kind guide's short note.
type craftCreateStart struct {
	*craftagent.Start
	Note string `json:"note,omitempty"`
}

// craftCreateStartWait bounds the reading for Start: the document is made
// already, and its card must not wait for a slow engine.
const craftCreateStartWait = 20 * time.Second

// craftCreateStart reads the new document as the agent's own first calls
// would, with the same checks and records. A failure only leaves it out.
func (m *craftNativeAgentManager) craftCreateStart(r *http.Request, a *artifactRunAuthority, made *craftCreated) *craftCreateStart {
	timed, cancel := context.WithTimeout(r.Context(), craftCreateStartWait)
	defer cancel()
	svc, bound, adapter, ctx, refusal := m.bindCraftAgent(r.WithContext(timed), a, made.PageID)
	if refusal != nil {
		return nil
	}
	start, err := svc.Start(ctx, adapter, bound)
	if err != nil || start == nil {
		return nil
	}
	return &craftCreateStart{Start: start, Note: kindguide.StartNote(made.App)}
}

// valuelessContext keeps a request's cancellation and none of its values.
type valuelessContext struct{ context.Context }

func (valuelessContext) Value(any) any { return nil }

// craftCreateHumanContext is the context of the person a run acts for, with
// their own original credential and nothing of the agent's request but which
// run it is.
func craftCreateHumanContext(ctx context.Context, workspace string, source auth.OriginalCredential) context.Context {
	user := &AuthUser{ID: source.UserID, OriginalCredential: &source}
	if source.Kind == AuthKindSession {
		user.SessionID = source.ID
	} else {
		user.TokenID = source.ID
	}
	out := context.WithValue(context.Context(valuelessContext{ctx}), ctxUser, user)
	out = context.WithValue(out, ctxAuthKind, source.Kind)
	out = context.WithValue(out, ctxWorkspaceID, workspace)
	if run, ok := ctx.Value(artifactRunSignInKey{}).(artifactRunSignIn); ok && run.userID == source.UserID {
		out = context.WithValue(out, artifactRunSignInKey{}, run)
	}
	return auth.WithOriginalCredential(out, source)
}

func craftCreateRefuse(reason string, detail any) error {
	return craftagent.Refuse(reason, detail)
}

// craftCreateSignInEnded: the sign-in the message was sent with no longer
// holds. The general hint lists every condition, and an agent then blames the
// chat; only a new message helps here.
func craftCreateSignInEnded() error {
	refusal := craftagent.Refuse(craftagent.ReasonCreateDenied, map[string]string{"why": "sign_in"})
	refusal.Hint = "The sign-in this message was sent with is no longer valid. Tell the person that, and ask them to send the message again: you can then make the document. Do not blame their chat or their rights."
	return refusal
}

// craftCreateAuthority is everything a run needs to create a document of app,
// read inside tx. It is checked before any work, when the Page is made and
// again in the transaction that stores the first version.
func (m *craftNativeAgentManager) craftCreateAuthority(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, app string) (auth.OriginalCredential, error) {
	var none auth.OriginalCredential
	if a == nil || a.Unattended || a.HumanUserID == "" || a.ChatID == "" || a.MessageID == "" {
		return none, craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "no_person"})
	}
	pagesH := m.human.pages
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if !pagesH.craftAgentModesOn(ctx, a.WorkspaceID) {
		if !chatSheetSwitchOpen(ctx, tx, pagesH.instanceAgents, a.WorkspaceID) {
			return none, craftCreateRefuse(craftagent.ReasonFeatureOff, nil)
		}
		ctx = withChatSheetRun(ctx, a.WorkspaceID)
	}
	if err := pagesH.checkOriginalUserArtifactRunPrincipal(ctx, a); err != nil {
		if originalCredentialAdmissionError(err) {
			return none, craftCreateSignInEnded()
		}
		return none, craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "no_person"})
	}
	if !pagesH.artifactRunInOwnPrivateChat(ctx, a) {
		return none, craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "not_private_chat"})
	}
	origin, err := resolveCraftRun(ctx, tx, a.RunID, a.AgentID, a.WorkspaceID)
	if err != nil || origin.HumanAuthority == nil || origin.ChatID != a.ChatID || origin.TriggerMessageID != a.MessageID {
		return none, craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "no_person"})
	}
	source := origin.HumanAuthority.OriginalCredential()
	if source.UserID != a.HumanUserID {
		return none, craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "no_person"})
	}
	if _, err := pagesH.validateArtifactPrincipalOriginalCredential(ctx, a, "pages:write"); err != nil {
		return none, craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "sign_in"})
	}
	if withdrawn, err := runCreationWithdrawn(ctx, tx, a.RunID); err != nil {
		return none, err
	} else if withdrawn {
		return none, craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "request_withdrawn"})
	}
	if !pagesH.artifactChatSheetPolicyAllows(ctx, a.WorkspaceID, a.CrewID) {
		return none, craftCreateRefuse(craftagent.ReasonAgentPolicy, nil)
	}
	question, err := craftMessageIsQuestion(ctx, tx, a)
	if err != nil {
		return none, err
	}
	if question {
		return none, craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "question"})
	}
	if err := craftCreateRole(ctx, tx, a); err != nil {
		return none, err
	}
	return source, m.craftCreateApp(ctx, tx, a.WorkspaceID, app)
}

// craftCreateRole: the person's own right to create, as for their own upload.
func craftCreateRole(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority) error {
	var caps sql.NullString
	var role string
	err := tx.QueryRowContext(ctx, `SELECT capabilities, role FROM workspace_members WHERE workspace_id=? AND user_id=? AND access_mode='trusted'`, a.WorkspaceID, a.HumanUserID).Scan(&caps, &role)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil || !canRole(role, "create") && !HasCapability(resolveCapabilitiesFromRow(caps, role), CapabilityPageCreate) {
		return craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "role"})
	}
	return nil
}

// craftCreateApp refuses an application that is not installed, not turned on
// or not open to agents, and says which.
func (m *craftNativeAgentManager) craftCreateApp(ctx context.Context, tx *sql.Tx, workspace, app string) error {
	unavailable := func(why string) error {
		return craftCreateRefuse(craftagent.ReasonAppUnavailable, map[string]string{"app": app, "name": craftAppLabel(app), "why": why})
	}
	profile, installed := m.documents.creationProfile(app)
	if !installed || app == craftapps.Sheet && !m.documents.workbookSheets() {
		return unavailable("not_installed")
	}
	if _, ok := craftapps.Lookup(app); !ok || !m.chatRunAccepts(ctx, tx, workspace, app) {
		return unavailable("no_agent_tools")
	}
	if profile.ChatSheetPreviewOnly {
		return unavailable("read_only")
	}
	if !m.human.apps.in(tx).allows(ctx, app, craftapps.OpCreate) {
		return unavailable("turned_off")
	}
	if !m.human.apps.agentsAllowWith(ctx, tx, app, craftapps.OpCreate) {
		return unavailable("agents_turned_off")
	}
	return nil
}

// craftMessageIsQuestion: the person's message asks about a page ("Ask in
// chat"), which changes nothing. A Craft document merely open beside the chat
// is recorded without a version and is no question.
func craftMessageIsQuestion(ctx context.Context, q pageAuthQueryer, a *artifactRunAuthority) (asked bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_agent_message_documents d WHERE d.message_id=? AND d.workspace_id=? AND d.source=?
  AND (d.version IS NOT NULL OR NOT EXISTS(SELECT 1 FROM craft_native_documents n WHERE n.page_id=d.page_id AND n.workspace_id=d.workspace_id)))
 OR EXISTS(SELECT 1 FROM page_question_holds h WHERE h.message_id=? AND h.workspace_id=? AND h.source=?)`,
		a.MessageID, a.WorkspaceID, craftMessageDocumentOpen, a.MessageID, a.WorkspaceID, craftMessageDocumentOpen).Scan(&asked)
	return asked, err
}

// craftCreateParams is the digest of what a create request asks for.
func craftCreateParams(app, name, source string) string {
	params, _ := json.Marshal([]string{app, name, source})
	digest := sha256.Sum256(params)
	return hex.EncodeToString(digest[:])
}

// craftCreateName is the name people see: without the file's extension, one
// line, at most craftCreateNameRunes.
func craftCreateName(name, app string) string {
	name = strings.Join(strings.FieldsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if ext := filepath.Ext(name); ext != "" && craftapps.ChatFileApplication(name) == app {
		name = strings.TrimSpace(strings.TrimSuffix(name, ext))
	}
	if r := []rune(name); len(r) > craftCreateNameRunes {
		name = strings.TrimSpace(string(r[:craftCreateNameRunes]))
	}
	return name
}

// craftAgentCreate serves op create.
func (m *craftNativeAgentManager) craftAgentCreate(w http.ResponseWriter, r *http.Request, a *artifactRunAuthority, req craftAgentToolsRequest) {
	out, err := m.createCraftDocument(r, a, req)
	if err != nil {
		var refusal *craftagent.Refusal
		if !errors.As(err, &refusal) {
			slog.Warn("craft agent create failed", "run_id", a.RunID, "error", err)
			refusal = craftagent.Refuse(craftagent.ReasonUncertain, nil)
		}
		replyCraftAgentRefusal(w, refusal)
		return
	}
	status := http.StatusCreated
	if out.Existing {
		status = http.StatusOK
	}
	out.Start = m.craftCreateStart(r, a, out)
	writeJSON(w, status, out)
}

func (m *craftNativeAgentManager) createCraftDocument(r *http.Request, a *artifactRunAuthority, req craftAgentToolsRequest) (*craftCreated, error) {
	ctx := r.Context()
	if m.documents == nil || m.human.clock == nil {
		return nil, craftCreateRefuse(craftagent.ReasonFeatureOff, nil)
	}
	known, ok := craftapps.ByAlias(req.App)
	if !ok {
		var names []string
		for _, app := range craftapps.Apps() {
			names = append(names, app.Alias)
		}
		return nil, craftCreateRefuse(craftagent.ReasonInvalid, map[string]any{"need": "app", "one_of": names})
	}
	app := known.ID
	name := craftCreateName(req.Name, app)
	if name == "" && req.Source != "" {
		name = craftCreateName(path.Base(req.Source), app)
	}
	if name == "" {
		return nil, craftCreateRefuse(craftagent.ReasonInvalid, map[string]string{"need": "name"})
	}
	if !craftagent.ValidRequestID(req.RequestID) {
		return nil, craftCreateRefuse(craftagent.ReasonInvalid, map[string]string{"need": "request_id"})
	}
	if req.FromDoc != "" {
		if app != craftapps.PDF || req.Source != "" || len(req.FromDoc) > 128 {
			return nil, craftCreateRefuse(craftagent.ReasonInvalid, map[string]string{"need": "from_doc", "why": "from_doc makes a pdf from a Word document, without source"})
		}
		return m.createPDFFromWord(r, a, name, req)
	}
	paramsSHA := craftCreateParams(app, name, req.Source)

	return m.makeCraftDocument(ctx, a, app, name, req.RequestID, paramsSHA, req.Source != "", nil, func() ([]byte, func(), error) {
		return m.craftCreateBytes(r, a, app, req.Source)
	})
}

// CreateCopy makes a document from the result of a write that would have lost
// something of the one it was read from (craftagent.Copies).
func (h *craftAgentHost) CreateCopy(ctx context.Context, b craftagent.Binding, name, callSHA256 string, content []byte, answer craftagent.Outcome) (craftagent.Copy, error) {
	if err := h.authorised(ctx); err != nil {
		return craftagent.Copy{}, err
	}
	if name = craftCreateName(name, b.Document.App); name == "" {
		return craftagent.Copy{}, craftCreateRefuse(craftagent.ReasonInvalid, map[string]string{"need": "copy_as"})
	}
	// A request id of a copy counts for its original, and never meets one of craft_create.
	id := sha256.Sum256([]byte(b.Document.PageID + "|" + answer.RequestID))
	// The copy needs all that saving over the original needs, up to the
	// transaction that stores it.
	write := context.WithValue(ctx, craftNativeAgentDirectWriteKey{}, true)
	original := func(ctx context.Context, tx *sql.Tx, pageID string, version int64) (*craftMadeFrom, error) {
		if _, err := h.m.authorize(write, tx, h.e.grant.Scope, "write"); err != nil {
			return nil, craftAgentStoreRefusal(err)
		}
		if err := h.pictures.allowed(ctx, tx, b, pageID, answer.RequestID, callSHA256); err != nil {
			return nil, err
		}
		answer.Copy = &craftagent.Copy{PageID: pageID, Slug: craftCreateSlug(pageID), Name: name, Version: version, URL: artifactProjectURL(pageID, b.WorkspaceID, 0)}
		if err := craftAgentLedgerCopiedTx(ctx, tx, b, answer); err != nil {
			slog.Error("craft agent copy: request not finished", "page_id", b.Document.PageID, "run_id", b.RunID, "error", err)
			return nil, craftagent.Refuse(craftagent.ReasonBusy, nil)
		}
		return nil, nil
	}
	made, err := h.m.makeCraftDocument(ctx, &h.e.chat.authority, b.Document.App, name, "copy-"+hex.EncodeToString(id[:]), callSHA256, false, original, func() ([]byte, func(), error) {
		return content, func() {}, nil
	})
	if err != nil {
		return craftagent.Copy{}, err
	}
	return craftagent.Copy{PageID: made.PageID, Slug: made.Slug, Name: made.Name, Version: made.Version, URL: made.URL}, nil
}

// makeCraftDocument makes the document and publishes its first version, which
// content returns once the run is known to be allowed to create it. from is
// agentCreatedPublication.from.
func (m *craftNativeAgentManager) makeCraftDocument(ctx context.Context, a *artifactRunAuthority, app, name, requestID, paramsSHA string, fromFile bool, from craftCreateFrom, content func() ([]byte, func(), error)) (*craftCreated, error) {
	db := m.human.pages.db
	source, err := m.craftCreateAllowed(ctx, a, app)
	if err != nil {
		return nil, err
	}
	if prior, err := m.craftCreatePrior(ctx, a, requestID, paramsSHA); err != nil || prior != nil {
		return prior, err
	}

	native, release, err := content()
	if err != nil {
		return nil, err
	}
	defer release()

	pageID, slug, err := m.insertCreatedPage(ctx, a, app, name, requestID, paramsSHA)
	if err != nil {
		if errors.Is(err, errCraftCreateBusy) {
			// The same request, sent twice at once: the first one makes it.
			prior, err := m.craftCreatePrior(ctx, a, requestID, paramsSHA)
			if err == nil && prior == nil {
				err = craftCreateRefuse(craftagent.ReasonInFlight, nil)
			}
			return prior, err
		}
		return nil, err
	}

	// The first version is published as the person whose message started the
	// run, with their own credential, through the one path every document takes.
	person := craftCreateHumanContext(ctx, a.WorkspaceID, source)
	init, err := http.NewRequestWithContext(person, http.MethodPost, "/", http.NoBody)
	if err != nil {
		return nil, err
	}
	init.SetPathValue("slug", "@"+pageID)
	publication := &agentCreatedPublication{manager: m, run: *a, pageID: pageID, from: from, confirmed: craftRunConfirmed(ctx, a.RunID)}
	answer := &craftNativeChatBuffer{header: http.Header{}}
	m.documents.initializeFrom(answer, init, &craftNativeImportSource{native: native, application: app, agent: publication})
	if answer.status != http.StatusCreated {
		if _, err := db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM pages WHERE id=? AND workspace_id=? AND owner_user_id=?
 AND NOT EXISTS(SELECT 1 FROM artifact_versions v WHERE v.page_id=pages.id)`, pageID, a.WorkspaceID, a.HumanUserID); err != nil {
			slog.Warn("craft agent create: empty page not removed", "page_id", pageID, "error", err)
		}
		if publication.refusal != nil {
			return nil, publication.refusal
		}
		return nil, craftCreatePublishRefusal(answer.status, answer.body.Bytes(), fromFile)
	}
	return &craftCreated{Status: "created", PageID: pageID, Slug: slug, App: app, Name: name, Format: craftAgentFormat(app, name), Version: publication.version, URL: artifactProjectURL(pageID, a.WorkspaceID, 0)}, nil
}

// craftCreateAllowed is craftCreateAuthority on its own, before any work.
func (m *craftNativeAgentManager) craftCreateAllowed(ctx context.Context, a *artifactRunAuthority, app string) (auth.OriginalCredential, error) {
	tx, err := m.human.pages.db.BeginTx(ctx, nil)
	if err != nil {
		return auth.OriginalCredential{}, err
	}
	defer tx.Rollback()
	defer accessreads.Bind(ctx, m.human.pages.db, tx)()
	return m.craftCreateAuthority(ctx, tx, a, app)
}

// craftCreatePrior answers a repeated request: the document it made, or that it
// is still being made. A document the run no longer reaches, by the rule of
// op documents, is not named. One abandoned before its first version is cleared.
func (m *craftNativeAgentManager) craftCreatePrior(ctx context.Context, a *artifactRunAuthority, requestID, paramsSHA string) (*craftCreated, error) {
	db := m.human.pages.db
	var out craftCreated
	var params, state string
	var stale bool
	err := db.QueryRowContext(ctx, `SELECT c.page_id,p.slug,p.name,c.application,c.params_sha256,c.state,julianday(c.created_at) < julianday('now',?),
  COALESCE((SELECT h.latest_version FROM artifact_version_heads h WHERE h.page_id=c.page_id AND h.workspace_id=c.workspace_id),0)
 FROM craft_agent_created_documents c JOIN pages p ON p.id=c.page_id AND p.workspace_id=c.workspace_id
 WHERE c.workspace_id=? AND c.run_id=? AND c.request_id=?`, fmt.Sprintf("-%d seconds", int(crewSharedDocumentStale/time.Second)), a.WorkspaceID, a.RunID, requestID).
		Scan(&out.PageID, &out.Slug, &out.Name, &out.App, &params, &state, &stale, &out.Version)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	case params != paramsSHA:
		return nil, craftCreateRefuse(craftagent.ReasonRequestReused, nil)
	case state == "ready":
		created, err := craftCreatedOfRun(ctx, db, a, out.PageID)
		if err != nil {
			return nil, err
		}
		if len(created) == 0 {
			shared, err := m.human.pages.craftSharedOfRun(ctx, a, out.PageID)
			if err != nil {
				return nil, err
			}
			if len(shared) == 0 {
				return nil, craftCreateRefuse(craftagent.ReasonNotBound, nil)
			}
		}
		out.Status, out.Existing, out.Format, out.URL = "created", true, craftAgentFormat(out.App, out.Name), artifactProjectURL(out.PageID, a.WorkspaceID, 0)
		return &out, nil
	case !stale:
		return nil, craftCreateRefuse(craftagent.ReasonInFlight, nil)
	}
	_, err = db.ExecContext(ctx, `DELETE FROM pages WHERE id=? AND workspace_id=? AND owner_user_id=?
 AND NOT EXISTS(SELECT 1 FROM artifact_versions v WHERE v.page_id=pages.id)`, out.PageID, a.WorkspaceID, a.HumanUserID)
	return nil, err
}

// craftCreateBytes is the first version's content: the application's empty
// document, or the file the agent named. release frees what reading reserved.
func (m *craftNativeAgentManager) craftCreateBytes(r *http.Request, a *artifactRunAuthority, app, source string) ([]byte, func(), error) {
	release := func() {}
	name, data, ok := craftapps.Blank(app)
	if source == "" && !ok {
		return nil, release, craftCreateRefuse(craftagent.ReasonAppUnavailable, map[string]string{"app": app, "name": craftAppLabel(app), "why": "no_empty_document"})
	}
	if source != "" {
		name = path.Base(source)
		if craftapps.ChatFileApplication(name) != app {
			return nil, release, craftCreateSourceRefusal("wrong_kind", craftAppLabel(app)+" does not open this kind of file.")
		}
		limit := int64(crewSharedDocumentMaxBytes)
		if app == craftapps.Sheet {
			limit = mooring.MaxWorkbookBytes
		}
		if !reserveUpload(limit) {
			return nil, release, craftCreateRefuse(craftagent.ReasonBusy, nil)
		}
		release = func() { releaseUpload(limit) }
		var err error
		if data, err = m.craftCreateSource(r, a, source, limit); err != nil {
			release()
			return nil, func() {}, err
		}
	}
	if app == craftapps.Word {
		native, err := m.documents.convertWordFile(r.Context(), data, name)
		if err != nil {
			release()
			if errors.Is(err, mooring.ErrEnginePreparing) {
				return nil, func() {}, craftCreateRefuse(craftagent.ReasonBusy, nil)
			}
			if source == "" {
				return nil, func() {}, craftCreateRefuse(craftagent.ReasonEngine, nil)
			}
			return nil, func() {}, craftCreateSourceRefusal("unreadable", "Word could not read this file. It may be damaged, protected by a password or not a Word document.")
		}
		data = native
	}
	return data, release, nil
}

// craftCreateSource reads the named file with the rights an App's files are
// read with: the run's own output folder and its crew's shared folder, and
// only what its person may read there too.
func (m *craftNativeAgentManager) craftCreateSource(r *http.Request, a *artifactRunAuthority, source string, limit int64) ([]byte, error) {
	h := m.human.pages
	if h.crewFiles == nil {
		return nil, craftCreateSourceRefusal("source_unavailable", "Files can't be read on this server.")
	}
	ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), ctxWorkspaceID, a.WorkspaceID), artifactFilesImportTimeout)
	defer cancel()
	refused := func(err error) error {
		var known *artifactSourceError
		if errors.As(err, &known) {
			return craftCreateSourceRefusal(known.code, known.message)
		}
		if errors.Is(err, errArtifactProjectAccess) {
			return craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "no_person"})
		}
		return craftCreateSourceRefusal("source_unavailable", "The file could not be read. Nothing was saved; try again.")
	}
	resolved, err := h.artifactSourceResolver(r.WithContext(ctx), nil).resolveForRun(a, artifactFileSource{Path: source})
	if err != nil {
		return nil, refused(err)
	}
	body, err := h.crewFiles(ctx, resolved.crewID, resolved.file)
	if err != nil {
		return nil, refused(err)
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	switch {
	case err != nil:
		return nil, refused(err)
	case len(data) == 0:
		return nil, craftCreateSourceRefusal("empty", "The file is empty.")
	case int64(len(data)) > limit:
		return nil, craftCreateSourceRefusal("too_large", fmt.Sprintf("The file is larger than %d MiB.", limit>>20))
	}
	return data, nil
}

func craftCreateSourceRefusal(code, message string) error {
	return craftCreateRefuse(craftagent.ReasonSource, map[string]string{"code": code, "message": message})
}

// craftCreatePublishRefusal names why the first version was not stored.
func craftCreatePublishRefusal(status int, body []byte, fromFile bool) error {
	var answer struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &answer)
	switch status {
	case http.StatusInsufficientStorage:
		return craftCreateRefuse(craftagent.ReasonStorage, nil)
	case http.StatusServiceUnavailable:
		return craftCreateRefuse(craftagent.ReasonBusy, nil)
	case http.StatusForbidden, http.StatusUnauthorized, http.StatusNotFound:
		return craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "changed"})
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		if fromFile {
			return craftCreateSourceRefusal("unreadable", "The application could not open this file. It may be damaged, protected by a password or use something the application can't keep.")
		}
	}
	return craftCreateRefuse(craftagent.ReasonEngine, nil)
}

func craftCreateSlug(pageID string) string {
	return craftCreateSlugPrefix + strings.ToLower(pageID)
}

var errCraftCreateBusy = errors.New("the same request already makes a document")

// insertCreatedPage makes the empty Page, private to the person, with its
// origin and its "preparing" row, in one transaction.
func (m *craftNativeAgentManager) insertCreatedPage(ctx context.Context, a *artifactRunAuthority, app, name, requestID, paramsSHA string) (pageID, slug string, err error) {
	pageID = generateCUID()
	slug = craftCreateSlug(pageID)
	spec := pages.Document{APIVersion: pages.DocumentAPIVersion, Kind: pages.DocumentKind, Metadata: pages.Metadata{Slug: slug, Name: name}}
	if spec.ValidateEmpty() != nil {
		return "", "", craftCreateRefuse(craftagent.ReasonInvalid, map[string]string{"need": "name"})
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", "", err
	}
	tx, err := m.writer(ctx)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	defer accessreads.Bind(ctx, m.human.pages.db, tx)()
	if _, err = m.craftCreateAuthority(ctx, tx, a, app); err != nil {
		return "", "", err
	}
	if err = pages.CheckCap(ctx, tx, a.WorkspaceID); err != nil {
		if limit, ok := pagesLimitFrom(err); ok {
			return "", "", craftCreateRefuse(craftagent.ReasonCreateLimit, map[string]string{"limit": "workspace", "message": limit.Error()})
		}
		return "", "", err
	}
	limits, err := loadArtifactRunLimits(ctx, tx, a.WorkspaceID)
	if err != nil {
		return "", "", err
	}
	var used int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM craft_agent_created_documents WHERE workspace_id=? AND run_id=?`, a.WorkspaceID, a.RunID).Scan(&used); err != nil {
		return "", "", err
	}
	if used >= limits.ChatRunCreate {
		return "", "", craftCreateRefuse(craftagent.ReasonCreateLimit, map[string]any{"limit": "run", "documents": limits.ChatRunCreate})
	}
	stamp := tsformat.Format(m.human.pages.clock.Now())
	if _, err = tx.ExecContext(ctx, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at,private_audience) VALUES(?,?,?,?,?,?,?,?,1)`,
		pageID, a.WorkspaceID, slug, name, a.HumanUserID, string(raw), stamp, stamp); err != nil {
		return "", "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO craft_agent_created_documents(page_id,workspace_id,run_id,request_id,params_sha256,application,state,created_at) VALUES(?,?,?,?,?,?,'preparing',?)`,
		pageID, a.WorkspaceID, a.RunID, requestID, paramsSHA, app, tsformat.Format(time.Now())); err != nil {
		if isUniqueViolation(err) {
			return "", "", errCraftCreateBusy
		}
		return "", "", err
	}
	// As for an App: the chat's private author, and which chat and agent made it.
	sealed, err := tx.ExecContext(ctx, `UPDATE chats SET private_artifact_author_user_id=? WHERE id=? AND workspace_id=? AND created_by=? AND visibility='private' AND (private_artifact_author_user_id IS NULL OR private_artifact_author_user_id=?)`,
		a.HumanUserID, a.ChatID, a.WorkspaceID, a.HumanUserID, a.HumanUserID)
	if err != nil {
		return "", "", err
	}
	if n, err := sealed.RowsAffected(); err != nil || n != 1 {
		return "", "", craftCreateRefuse(craftagent.ReasonCreateDenied, map[string]string{"why": "not_private_chat"})
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_project_origins(page_id,workspace_id,human_user_id,chat_id,agent_id,message_id,created_at) VALUES(?,?,?,?,?,?,?)`,
		pageID, a.WorkspaceID, a.HumanUserID, a.ChatID, a.AgentID, a.MessageID, stamp); err != nil {
		return "", "", err
	}
	if err = recordAgentRunArtifactAccess(ctx, tx, a, pageID, runReachCreated, "create"); err != nil {
		return "", "", err
	}
	return pageID, slug, tx.Commit()
}

// agentCreatedInitializeAllowed refuses every initialize of a document an
// agent creates except the server's own publication of it.
func agentCreatedInitializeAllowed(ctx context.Context, db *sql.DB, workspaceID, pageID string, held *craftNativeImportSource) (bool, error) {
	var made bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_agent_created_documents WHERE page_id=? AND workspace_id=?)`, pageID, workspaceID).Scan(&made); err != nil || !made {
		return !made, err
	}
	return held != nil && held.agent != nil && held.agent.pageID == pageID && held.agent.run.WorkspaceID == workspaceID, nil
}

// agentCreatedRecord audits the first version as the agent's, adds it to the
// chat and marks the document ready, in the transaction that stores that
// version and only while the run may still create: no version without its
// record, no ready document without version 1.
func agentCreatedRecord(scope mooring.EditLeaseScope, app string, p *agentCreatedPublication) mooring.NativeRecord {
	return func(ctx context.Context, tx *sql.Tx, r artifacts.VersionReceipt, native []byte) error {
		a := &p.run
		if p.confirmed {
			ctx = context.WithValue(ctx, craftConfirmedRunKey{}, a.RunID)
		}
		var source *craftMadeFrom
		if p.from != nil {
			if source, p.refusal = p.from(ctx, tx, scope.ArtifactID, r.Version); p.refusal != nil {
				return errCraftNativeAccess
			}
		}
		if _, err := p.manager.craftCreateAuthority(ctx, tx, a, app); err != nil {
			var refusal *craftagent.Refusal
			if errors.As(err, &refusal) {
				return errCraftNativeAccess
			}
			return err
		}
		if err := recordCraftSheetSaved(ctx, tx, craftSheetSaved{WorkspaceID: scope.WorkspaceID, PageID: scope.ArtifactID, Version: r.Version,
			Source: craftSheetSavedByAgent, Application: app, UserID: a.HumanUserID, AgentID: a.AgentID, RunID: a.RunID, Native: native, MadeFrom: source}); err != nil {
			return err
		}
		if source != nil {
			if err := recordCraftMadeFrom(ctx, tx, scope.WorkspaceID, scope.ArtifactID, *source); err != nil {
				return err
			}
		}
		stamp := tsformat.Format(time.Now().UTC())
		res, err := tx.ExecContext(ctx, `UPDATE craft_agent_created_documents SET state='ready',ready_at=? WHERE page_id=? AND workspace_id=? AND run_id=? AND state='preparing'
 AND EXISTS(SELECT 1 FROM pages p WHERE p.id=craft_agent_created_documents.page_id AND p.workspace_id=craft_agent_created_documents.workspace_id
  AND p.private_audience=1 AND p.owner_user_id=? AND p.owner_crew_id IS NULL AND p.folder_id IS NULL AND p.archived_at IS NULL)`,
			stamp, scope.ArtifactID, scope.WorkspaceID, a.RunID, a.HumanUserID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(errCraftNativeAccess, err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO artifact_chat_refs(chat_id,page_id,workspace_id,human_user_id,created_at) VALUES(?,?,?,?,?) ON CONFLICT(chat_id,page_id) DO NOTHING`,
			a.ChatID, scope.ArtifactID, scope.WorkspaceID, a.HumanUserID, stamp)
		return err
	}
}
