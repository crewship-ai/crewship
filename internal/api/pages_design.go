package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/design"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

var errDesignAccess = errors.New("design write access denied")

type designHTTP struct {
	mu    sync.Mutex
	rooms map[artifacts.VersionKey]*designRoom
}
type designRoom struct {
	mu      sync.Mutex
	clients map[*designClient]bool
}

func (h *PageHandler) designRoom(k artifacts.VersionKey) *designRoom {
	h.designOnce.Do(func() { h.design = &designHTTP{rooms: map[artifacts.VersionKey]*designRoom{}} })
	h.design.mu.Lock()
	defer h.design.mu.Unlock()
	if room := h.design.rooms[k]; room != nil {
		return room
	}
	room := &designRoom{clients: map[*designClient]bool{}}
	h.design.rooms[k] = room
	return room
}
func (h *PageHandler) designEnabled(ctx context.Context) bool {
	if os.Getenv("CREWSHIP_ARTIFACTS_DESIGN_ENABLED") == "true" {
		return true
	}
	enabled, err := featureflags.IsEnabledWith(ctx, h.pageAuthReader(ctx), WorkspaceIDFromContext(ctx), "artifacts_design")
	return err == nil && enabled
}

// designReadOnlyKey marks one request that reads a Design while Design is off
// for the workspace. Only designReadKey sets it, for the three read routes
// (document, versions, comments): a Design somebody already made stays
// readable, and every write, the socket, the export and agent runs still need
// the flag. The mark lives in the request's context, never in the connection.
type designReadOnlyKey struct{}

func designReadOnly(ctx context.Context) bool {
	on, _ := ctx.Value(designReadOnlyKey{}).(bool)
	return on
}
func (h *PageHandler) designAdmitted(ctx context.Context) bool {
	return h.designEnabled(ctx) || designReadOnly(ctx)
}

func (h *PageHandler) designStore(ctx context.Context) *artifacts.VersionStore {
	return artifacts.NewVersionStore(h.db, artifacts.VersionOptions{Enabled: h.designAdmitted(ctx), ContentType: "design"})
}

// logDesignEngineUnavailable keeps the engine's phase (startup or work) and
// budget in the server log; clients only see the stable 503 message.
func logDesignEngineUnavailable(err error) {
	if errors.Is(err, design.ErrUnavailable) {
		slog.Warn("design engine unavailable", "error", err.Error())
	}
}

func designError(w http.ResponseWriter, err error) {
	if artifactStorageRefusal(w, err) {
		return
	}
	switch {
	case errors.Is(err, artifacts.ErrDisabled), errors.Is(err, sql.ErrNoRows), errors.Is(err, artifacts.ErrVersionNotFound):
		replyError(w, 404, "design not found")
	case errors.Is(err, errArtifactRunCap):
		writeJSON(w, 429, map[string]any{"error": "This run reached its artifact limit. Ask the human to send a new message, or ask an admin to raise the limit.", "code": "artifact_run_limit"})
	case errors.Is(err, errDesignAccess), errors.Is(err, artifacts.ErrVersionAuthority):
		replyError(w, 403, "current Design edit permission required")
	case errors.Is(err, design.ErrUnavailable):
		logDesignEngineUnavailable(err)
		replyError(w, 503, "Design engine is unavailable; changes are not acknowledged")
	case errors.Is(err, design.ErrInvalid), errors.Is(err, artifacts.ErrVersionInvalid):
		replyError(w, 400, "invalid Design update")
	case errors.Is(err, artifacts.ErrVersionConflict):
		replyError(w, 409, "Design changed; reload and reapply")
	case errors.As(err, new(*pages.LimitError)):
		limit, _ := pagesLimitFrom(err)
		writePagesLimit(w, limit)
	case errors.Is(err, artifacts.ErrVersionQuota):
		replyError(w, 413, "Design capacity is full; existing work is retained")
	default:
		replyError(w, 500, "Design operation failed; changes are not acknowledged")
	}
}

// designReadKey is designKey for the routes that only read. It reads the switch
// once, so the whole request answers as one of the two.
func (h *PageHandler) designReadKey(w http.ResponseWriter, r *http.Request) (artifacts.VersionKey, *http.Request, bool) {
	if r.Method == http.MethodGet && r.Context().Value(artifactRunKey{}) == nil && !h.designEnabled(r.Context()) {
		r = r.WithContext(context.WithValue(r.Context(), designReadOnlyKey{}, true))
	}
	return h.designKey(w, r)
}
func (h *PageHandler) designKey(w http.ResponseWriter, r *http.Request) (artifacts.VersionKey, *http.Request, bool) {
	artifactCommentHeaders(w)
	k := artifacts.VersionKey{WorkspaceID: WorkspaceIDFromContext(r.Context())}
	if !h.designAdmitted(r.Context()) {
		designError(w, artifacts.ErrDisabled)
		return k, r, false
	}
	if r.Context().Value(artifactRunKey{}) == nil {
		required := "pages:read"
		if r.Method != "GET" {
			required = "pages:write"
		}
		if validateContentHumanCredential(r, h.pageAuthReader(r.Context()), required) != nil {
			designError(w, errDesignAccess)
			return k, r, false
		}
	}
	ref, col := r.PathValue("slug"), "slug"
	if strings.HasPrefix(ref, "@") {
		ref, col = strings.TrimPrefix(ref, "@"), "id"
	}
	if h.db.QueryRowContext(r.Context(), `SELECT p.id FROM pages p JOIN artifact_design_documents d ON d.page_id=p.id AND d.workspace_id=p.workspace_id WHERE p.workspace_id=? AND p.`+col+`=?`, k.WorkspaceID, ref).Scan(&k.PageID) != nil {
		designError(w, sql.ErrNoRows)
		return k, r, false
	}
	return k, ensureDesignAdminAuditRequest(r, r.Method != http.MethodGet), true
}

// A websocket retains the authority generations admitted under the writer
// fence. Regranting an identical grant does not revive an older connection.
type designAdmissionKey struct{}
type designAdmission struct{ WorkspaceID, Revision string }
type designAuthorityStamp struct {
	actor, revision string
	initialized     bool
}

func (s *designAuthorityStamp) admit(actor, revision string) (string, error) {
	if s.initialized && (s.actor != actor || s.revision != revision) {
		return "", artifacts.ErrVersionAuthority
	}
	s.actor, s.revision, s.initialized = actor, revision, true
	return actor, nil
}

// designScopeKey carries the Design Page into nested authority reads, so the
// revision is scoped to this person and this Page rather than the workspace.
type designScopeKey struct{}

func withDesignScope(ctx context.Context, k artifacts.VersionKey) context.Context {
	return context.WithValue(ctx, designScopeKey{}, k)
}

// designAuthorityRevision is the Design session's continuity fence: the
// author-relevant generations of the authenticated human and the Design Page
// (mooring_authority_generations, shared with native Craft sessions). The broad
// workspace delivery epoch is deliberately not used: it also moves when anyone
// creates another Page, changes a grant on another Page or adds a member, which
// retired every live Design socket in the workspace and its unconfirmed edits.
// These generations still move for every change whose recipients include this
// person or this Page, including revoke-then-restore. They are not an ACL; the
// canonical Page policy, membership and credential are evaluated live.
// SELECT-only: an absent row or a missing Design scope denies.
func designAuthorityRevision(ctx context.Context, tx *sql.Tx, workspace string) (string, error) {
	k, ok := ctx.Value(designScopeKey{}).(artifacts.VersionKey)
	u := UserFromContext(ctx)
	if !ok || u == nil || k.WorkspaceID != workspace || k.PageID == "" {
		return "", artifacts.ErrVersionAuthority
	}
	g, err := readCraftNativeGenerations(ctx, tx, mooring.EditLeaseScope{WorkspaceID: workspace, ArtifactID: k.PageID}, u.ID)
	if err != nil {
		return "", artifacts.ErrVersionAuthority
	}
	revision := g.user + "." + g.page + "." + g.grant
	if admitted, ok := ctx.Value(designAdmissionKey{}).(designAdmission); ok && (admitted.WorkspaceID != workspace || admitted.Revision != revision) {
		return "", artifacts.ErrVersionAuthority
	}
	return revision, nil
}

// A fresh (not socket-pinned) admission installs absent baseline generations,
// only after the canonical checks allowed it. A pinned socket never creates or
// refreshes rows, so a missing row there is uncertainty and denies.
func designCaptureGenerations(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey) error {
	if _, pinned := ctx.Value(designAdmissionKey{}).(designAdmission); pinned {
		return nil
	}
	u := UserFromContext(ctx)
	if u == nil {
		return artifacts.ErrVersionAuthority
	}
	if _, err := captureCraftNativeGenerations(ctx, tx, mooring.EditLeaseScope{WorkspaceID: k.WorkspaceID, ArtifactID: k.PageID}, u.ID); err != nil {
		if errors.Is(err, errCraftNativeAccess) {
			return artifacts.ErrVersionAuthority
		}
		return err
	}
	return nil
}

// Canonical Page ACLs, live credentials and membership are checked under the
// same SQLite writer fence as every persisted update. Read/Comment never writes
// Design state; a fresh allowed admission may only install generation baselines.
// errDesignAgentNotDelegated refuses a run's write that its human could make
// themselves but may not delegate (R71 §0.14/1). It is an errDesignAccess, so
// it answers 403 like any other refused write; readers that use the write
// probe to choose the live version tell it apart, because the human's read
// reach is unchanged.
var errDesignAgentNotDelegated = fmt.Errorf("%w: only the Design's owner delegates Edit to an agent", errDesignAccess)

func (h *PageHandler) designAuthority(r *http.Request, k artifacts.VersionKey, write bool) artifacts.VersionAuthorize {
	r = ensureDesignAdminAuditRequest(r, write)
	var stamp designAuthorityStamp
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = withDesignScope(context.WithValue(ctx, pageAuthReaderKey{}, tx), k)
		// While Design is off, a write check still runs inside a read: it says
		// which version this person may see. The document never changes; the
		// audit entry for a workspace administrator's read is still recorded.
		if !h.designAdmitted(ctx) {
			return "", artifacts.ErrDisabled
		}
		u := UserFromContext(ctx)
		if u == nil {
			return "", sql.ErrNoRows
		}
		request := r.WithContext(ctx)
		agent, _ := ctx.Value(artifactRunKey{}).(*artifactRunAuthority)
		undelegated := false
		// A run under its exact-run consent is recorded like any other kind,
		// once every check of the access passed.
		recordRun := func() error {
			operation := "read"
			if write {
				operation = "write"
			}
			if agent == nil || undelegated {
				return nil
			}
			return h.recordConsentedRunAccess(ctx, tx, agent, k.PageID, operation)
		}
		if agent != nil && h.artifactRunModesOn(ctx, k.WorkspaceID) {
			// Flag on (#5317 5.3): the run's scope replaces the exact-run
			// consent, as for an artifact project.
			return h.designScopedRunAuthority(ctx, tx, &stamp, agent, k, u.ID, write)
		}
		if agent != nil {
			if agent.WorkspaceID != k.WorkspaceID || agent.HumanUserID != u.ID || h.checkOriginalUserArtifactRunPrincipal(ctx, agent) != nil || !h.artifactAgentPolicyAllows(ctx, k.WorkspaceID, agent.CrewID) {
				return "", errDesignAccess
			}
			if h.checkArtifactProjectRunConsent(ctx, agent, k.PageID) != nil {
				return "", errDesignAccess
			}
			required := "pages:read"
			if write {
				required = "pages:write"
			}
			if _, e := h.validateArtifactPrincipalOriginalCredential(ctx, agent, required); e != nil {
				return "", errDesignAccess
			}
			// R71 §0.14/1 (#5235): a run writes only while its human owns this
			// Design, or with an Edit grant the owner issued to the agent. A
			// workspace manager's audited reach and a human Edit grant are not
			// delegable. Asked in this fenced transaction, on every admission;
			// refused below only where the human's own write would be admitted,
			// so the refusal never says more than the human may know.
			undelegated = write && !h.agentRunMayWrite(ctx, k.WorkspaceID, k.PageID, agent)
		} else {
			isAgent, _ := pageGrantCallerIsAgent(request)
			if isAgent || projectAgentFrom(ctx) != nil || InternalTokenWorkspaceFromContext(ctx) != "" {
				return "", sql.ErrNoRows
			}
			scope := "pages:read"
			if write {
				scope = "pages:write"
			}
			if validateContentHumanCredential(request, tx, scope) != nil {
				return "", errDesignAccess
			}
		}
		role, err := h.liveContentHumanRole(ctx, k.WorkspaceID, u.ID)
		if err != nil {
			return "", sql.ErrNoRows
		}
		// Workspace managers read every Design, audited. They write one only as
		// its owner or with Edit, like everybody else, so a write falls through
		// to the common rule. liveContentHumanRole already rejects restricted
		// memberships.
		if !write && canRole(role, "manage") {
			var ownerUser, ownerCrew string
			if err := tx.QueryRowContext(ctx, `SELECT coalesce(p.owner_user_id,''),coalesce(p.owner_crew_id,'') FROM pages p JOIN artifact_design_documents d ON d.workspace_id=p.workspace_id AND d.page_id=p.id JOIN artifact_version_heads h ON h.workspace_id=p.workspace_id AND h.page_id=p.id AND h.content_type='design' WHERE p.workspace_id=? AND p.id=?`, k.WorkspaceID, k.PageID).Scan(&ownerUser, &ownerCrew); err != nil {
				return "", err
			}
			// The manager role is this path's canonical check; only now may a
			// fresh admission install its generation baselines.
			if err := designCaptureGenerations(ctx, tx, k); err != nil {
				return "", err
			}
			revision, err := designAuthorityRevision(ctx, tx, k.WorkspaceID)
			if err != nil {
				return "", err
			}
			actor := u.ID
			if agent != nil {
				actor = "agent:" + agent.AgentID + ":" + agent.RunID
			}
			if ownerUser != u.ID {
				if err := h.recordDesignAdminAccess(ctx, tx, r, k, actor, ownerUser, ownerCrew); err != nil {
					return "", err
				}
			}
			if err := recordRun(); err != nil {
				return "", err
			}
			// Audit INSERT triggers must not revoke a credential or change
			// policy before this proof admits a delivery callback.
			current, err := designAuthorityRevision(ctx, tx, k.WorkspaceID)
			if err != nil {
				return "", err
			}
			if current != revision {
				return "", artifacts.ErrVersionAuthority
			}
			if agent == nil {
				if err := validateContentHumanCredential(request, tx, "pages:read"); err != nil {
					return "", errDesignAccess
				}
			}
			return stamp.admit(actor, revision)
		}
		ctx = context.WithValue(ctx, ctxRole, role)
		rec, err := h.loadPageForRead(ctx, k.WorkspaceID, "@"+k.PageID)
		if err != nil {
			return "", sql.ErrNoRows
		}
		viewer, err := h.loadViewer(ctx, k.WorkspaceID, u.ID)
		if err != nil {
			return "", err
		}
		viewer.Role = role
		visible, err := h.canSeePage(ctx, k.WorkspaceID, rec, nil, viewer)
		if err != nil || !visible {
			return "", sql.ErrNoRows
		}
		if write && !h.mayEditSpec(ctx, k.WorkspaceID, u.ID, role, rec) {
			return "", errDesignAccess
		}
		if err = recordRun(); err != nil {
			return "", err
		}
		if err = designCaptureGenerations(ctx, tx, k); err != nil {
			return "", err
		}
		revision, err := designAuthorityRevision(ctx, tx, k.WorkspaceID)
		if err != nil {
			return "", err
		}
		if agent != nil {
			if undelegated {
				return "", errDesignAgentNotDelegated
			}
			return stamp.admit("agent:"+agent.AgentID+":"+agent.RunID, revision)
		}
		return stamp.admit(u.ID, revision)
	}
}
func (h *PageHandler) designTx(r *http.Request, k artifacts.VersionKey, write bool, fn func(context.Context, *sql.Tx, string) error) error {
	r = ensureDesignAdminAuditRequest(r, write)
	return h.designAuthorizedTx(r, k, h.designAuthority(r, k, write), fn)
}
func (h *PageHandler) designAuthorizedTx(r *http.Request, k artifacts.VersionKey, auth artifacts.VersionAuthorize, fn func(context.Context, *sql.Tx, string) error) error {
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(r.Context(), `UPDATE document_writer_fence SET seq=seq WHERE id=1`); err != nil {
		return err
	}
	ctx := withDesignScope(context.WithValue(r.Context(), pageAuthReaderKey{}, tx), k)
	if _, pinned := ctx.Value(designAdmissionKey{}).(designAdmission); !pinned {
		if _, absent := designAuthorityRevision(ctx, tx, k.WorkspaceID); absent != nil {
			// A first Feedback admission reads generations before any Design
			// check; the canonical read check installs them only when allowed.
			_, _ = h.designAuthority(r, k, false)(designAuditProbeContext(ctx), tx)
		}
	}
	actor, err := auth(ctx, tx)
	if err != nil {
		return err
	}
	if err = fn(ctx, tx, actor); err != nil {
		return err
	}
	final, err := auth(ctx, tx)
	if err != nil {
		return err
	}
	if final != actor {
		return artifacts.ErrVersionAuthority
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	notifyDesignAdminAudit(r)
	return nil
}
func designVersionRequest(state []byte, base int64, message string) artifacts.VersionRequest {
	return artifacts.VersionRequest{BaseVersion: base, EntryPoint: "design.yjs", Files: map[string]artifacts.VersionFile{"design.yjs": {Content: state, MediaType: "application/vnd.yjs-update"}}, Message: message}
}
func (h *PageHandler) CreateDesign(w http.ResponseWriter, r *http.Request) {
	artifactCommentHeaders(w)
	if !h.designEnabled(r.Context()) {
		designError(w, artifacts.ErrDisabled)
		return
	}
	var p struct {
		Slug          string `json:"slug"`
		Name          string `json:"name"`
		CreatedByTest bool   `json:"created_by_test"`
		SourcePageID  string `json:"source_page_id,omitempty"`
		ExpectedHuman string `json:"expected_human,omitempty"`
		InitialState  string `json:"initial_state,omitempty"`
	}
	if !designDecode(w, r, &p, 6<<20) {
		return
	}
	spec := pages.Document{APIVersion: pages.DocumentAPIVersion, Kind: pages.DocumentKind, Metadata: pages.Metadata{Slug: p.Slug, Name: p.Name}}
	if spec.ValidateEmpty() != nil || len(p.Name) > 200 {
		designError(w, artifacts.ErrVersionInvalid)
		return
	}
	user := UserFromContext(r.Context())
	if user == nil {
		designError(w, errDesignAccess)
		return
	}
	if r.Context().Value(artifactRunKey{}) != nil {
		designError(w, errDesignAccess)
		return
	} // creation is deliberate human action
	var initial []byte
	continuing := p.InitialState != "" || p.SourcePageID != "" || p.ExpectedHuman != ""
	if continuing {
		if p.ExpectedHuman != user.ID {
			designError(w, errDesignAccess)
			return
		}
		if !immutablePageReferenceID.MatchString(p.SourcePageID) || len(p.InitialState) == 0 || len(p.InitialState) > base64.StdEncoding.EncodedLen(4<<20) {
			designError(w, artifacts.ErrVersionInvalid)
			return
		}
		var err error
		initial, err = base64.StdEncoding.Strict().DecodeString(p.InitialState)
		if err != nil || len(initial) == 0 || len(initial) > 4<<20 {
			designError(w, artifacts.ErrVersionInvalid)
			return
		}
		r = ensureDesignAdminAuditRequest(r, true)
	}
	k := artifacts.VersionKey{WorkspaceID: WorkspaceIDFromContext(r.Context()), PageID: generateCUID()}
	raw, _ := json.Marshal(spec)
	staged := false
	currentCreateAuthority := func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		if !h.designEnabled(ctx) || validateContentHumanCredential(r.WithContext(ctx), tx, "pages:write") != nil {
			return "", errDesignAccess
		}
		role, e := h.liveContentHumanRole(ctx, k.WorkspaceID, user.ID)
		if e != nil {
			return "", errDesignAccess
		}
		var caps sql.NullString
		if tx.QueryRowContext(ctx, `SELECT capabilities FROM workspace_members WHERE workspace_id=? AND user_id=?`, k.WorkspaceID, user.ID).Scan(&caps) != nil {
			return "", errDesignAccess
		}
		if !canRole(role, "create") && !HasCapability(resolveCapabilitiesFromRow(caps, role), CapabilityPageCreate) {
			return "", errDesignAccess
		}
		if continuing {
			if UserFromContext(ctx) == nil || UserFromContext(ctx).ID != p.ExpectedHuman {
				return "", errDesignAccess
			}
			source := artifacts.VersionKey{WorkspaceID: k.WorkspaceID, PageID: p.SourcePageID}
			// Fresh proof on each pass: creating this new Page legitimately
			// advances the workspace epoch, while the source stays untouched.
			if _, err := h.designAuthority(r, source, true)(ctx, tx); err != nil {
				return "", err
			}
		}
		return user.ID, nil
	}
	// Someone who may not create a Design must not occupy an engine process.
	// Nothing is kept from this check; the store repeats it with the write.
	if err := h.designCreatePrecheck(r, currentCreateAuthority); err != nil {
		designError(w, err)
		return
	}
	result, err := designRun(r.Context(), design.Request{State: initial})
	if err != nil {
		designError(w, err)
		return
	}
	auth := func(ctx context.Context, tx *sql.Tx) (string, error) {
		if _, err := currentCreateAuthority(ctx, tx); err != nil {
			return "", err
		}
		if staged {
			stamp := tsformat.Format(time.Now())
			if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_design_documents(workspace_id,page_id,state,updated_by,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(workspace_id,page_id) DO NOTHING`, k.WorkspaceID, k.PageID, result.State, user.ID, stamp); err != nil {
				return "", err
			}
			// The final document write can run triggers. Recheck creation and
			// source authority before acknowledging the exact new Page/document.
			if _, err := currentCreateAuthority(ctx, tx); err != nil {
				return "", err
			}
			var unchanged bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pages p JOIN artifact_design_documents d ON d.page_id=p.id AND d.workspace_id=p.workspace_id WHERE p.id=? AND p.workspace_id=? AND p.owner_user_id=? AND p.owner_crew_id IS NULL AND p.folder_id IS NULL AND p.slug=? AND p.name=? AND p.spec_json=? AND p.created_by_test=? AND d.state=? AND d.updated_by=? AND d.updated_at=? AND d.revision=0 AND d.saved_revision=0)`, k.PageID, k.WorkspaceID, user.ID, p.Slug, p.Name, string(raw), p.CreatedByTest, result.State, user.ID, stamp).Scan(&unchanged); err != nil {
				return "", err
			}
			if !unchanged {
				return "", errDesignAccess
			}
			return user.ID, nil
		}
		var e error
		if e = pages.CheckCap(ctx, tx, k.WorkspaceID); e != nil {
			return "", e
		}
		stamp := tsformat.Format(time.Now())
		if _, e = tx.ExecContext(ctx, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at,private_audience,created_by_test) VALUES(?,?,?,?,?,?,?,?,0,?)`, k.PageID, k.WorkspaceID, p.Slug, p.Name, user.ID, string(raw), stamp, stamp, p.CreatedByTest); e != nil {
			if isUniqueViolation(e) {
				return "", artifacts.ErrVersionConflict
			}
			return "", e
		}
		if e = insertPageVersion(ctx, tx, k.PageID, 1, string(raw), user.ID, stamp); e != nil {
			return "", e
		}
		staged = true
		return user.ID, nil
	}
	receipt, err := h.designStore(r.Context()).Apply(r.Context(), k, designVersionRequest(result.State, 0, "Create Design"), auth)
	if err != nil {
		designError(w, err)
		return
	}
	notifyDesignAdminAudit(r)
	writeJSON(w, 201, designCreateResponse{PageID: k.PageID, Slug: p.Slug, Version: receipt.Version})
}

// designCreatePrecheck runs authorize in a transaction that is always rolled
// back, together with the administrator receipt it may have recorded.
func (h *PageHandler) designCreatePrecheck(r *http.Request, authorize artifacts.VersionAuthorize) error {
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	defer designAdminAuditCheckpoint(r)()
	_, err = authorize(r.Context(), tx)
	return err
}
func (h *PageHandler) GetDesign(w http.ResponseWriter, r *http.Request) {
	k, r, ok := h.designReadKey(w, r)
	if !ok {
		return
	}
	room := h.designRoom(k)
	room.mu.Lock()
	defer room.mu.Unlock()
	var result design.Result
	var version, shared int64
	private := false
	canEdit := false
	canShare := false
	canComment := false
	actor := ""
	displayName := ""
	authorityRevision := ""
	var origin *designOriginResponse
	var requested int64
	if value := r.URL.Query().Get("version"); value != "" {
		var e error
		requested, e = strconv.ParseInt(value, 10, 64)
		if e != nil || requested < 1 {
			designError(w, artifacts.ErrVersionInvalid)
			return
		}
	}
	readAuth := func() artifacts.VersionAuthorize { return h.designAuthority(r, k, false) }
	err := h.designWorkTx(r, k, readAuth, func(ctx context.Context, tx *sql.Tx, a string, work *designWork) error {
		actor, origin = a, nil
		selected := requested
		var epochErr error
		authorityRevision, epochErr = designAuthorityRevision(ctx, tx, k.WorkspaceID)
		if epochErr != nil {
			return epochErr
		}
		if e := tx.QueryRowContext(ctx, `SELECT coalesce(nullif(full_name,''),email,id) FROM users WHERE id=?`, UserFromContext(ctx).ID).Scan(&displayName); e != nil {
			return e
		}
		var state []byte
		if e := tx.QueryRowContext(ctx, `SELECT state FROM artifact_design_documents WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&state); e != nil {
			return e
		}
		if e := tx.QueryRowContext(ctx, `SELECT latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&version, &shared); e != nil {
			return e
		}
		writer, canEditNow, readLive, e := h.designHistoryReader(ctx, tx, r, k)
		if e != nil {
			return e
		}
		readOnly := designReadOnly(ctx)
		canEdit = canEditNow && !readOnly
		// The same rule as ShareDesign: the write actor is the Page's owner.
		var owner string
		if e := tx.QueryRowContext(ctx, `SELECT coalesce(owner_user_id,''),private_audience FROM pages WHERE id=? AND workspace_id=?`, k.PageID, k.WorkspaceID).Scan(&owner, &private); e != nil {
			return e
		}
		canShare = canEdit && owner != "" && writer == owner
		_, commentErr := h.designCommentAuthority(r, k)(designAuditProbeContext(ctx), tx)
		canComment = commentErr == nil && !readOnly
		if !readLive {
			if selected, e = designReadableVersion(selected, version, shared, false); e != nil {
				return e
			}
		}
		if selected > 0 {
			if state, e = designVersionState(ctx, tx, k, selected); e != nil {
				return e
			}
			version = selected
		}
		if canEdit {
			var chat, agent sql.NullString
			e = tx.QueryRowContext(ctx, `SELECT chat_id,agent_id FROM artifact_project_origins WHERE workspace_id=? AND page_id=? AND human_user_id=?`, k.WorkspaceID, k.PageID, a).Scan(&chat, &agent)
			if e == nil && chat.Valid && agent.Valid {
				origin = &designOriginResponse{ChatID: chat.String, AgentID: agent.String}
			}
		}
		return work.need(ctx, tx, k, string(state), func(ctx context.Context) (err error) {
			result, err = designRun(ctx, design.Request{State: state})
			return err
		})
	})
	if err != nil {
		designError(w, err)
		return
	}
	writeJSON(w, 200, designSnapshotResponse{ReadOnly: designReadOnly(r.Context()), AuthorityRevision: authorityRevision, PageID: k.PageID, Origin: origin, CanComment: canComment, Nodes: result.Nodes, Order: result.Order, CanEdit: canEdit, CanShare: canShare, Version: version, LatestVersion: version, SharedVersion: shared, PrivateAudience: private, Actor: designActorResponse{ID: actor, Name: displayName}})
}

// A reader synchronizes only the immutable shared snapshot. Live authority
// remains separate even when the saved head or the Yjs document moves ahead.
func designSharedState(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey) ([]byte, error) {
	var state []byte
	err := tx.QueryRowContext(ctx, `SELECT b.content FROM artifact_version_heads h JOIN artifact_versions v ON v.workspace_id=h.workspace_id AND v.page_id=h.page_id AND v.version=h.shared_version JOIN artifact_version_blobs b ON b.workspace_id=v.workspace_id AND b.page_id=v.page_id AND b.hash=json_extract(v.manifest_json,'$.files."design.yjs".hash') WHERE h.workspace_id=? AND h.page_id=? AND h.shared_version>0`, k.WorkspaceID, k.PageID).Scan(&state)
	return state, err
}

// designApplyLocked merges one live edit. The caller holds the room lock, which
// orders the edits and broadcasts of this process; a change from elsewhere
// during the engine run makes the edit run again on the new state.
func (h *PageHandler) designApplyLocked(r *http.Request, k artifacts.VersionKey, input design.Request) (design.Result, error) {
	r = ensureDesignAdminAuditRequest(r, true)
	var result design.Result
	editAuth := func() artifacts.VersionAuthorize { return h.designAuthority(r, k, true) }
	err := h.designWorkTx(r, k, editAuth, func(ctx context.Context, tx *sql.Tx, actor string, work *designWork) error {
		if err := artifacts.CheckStorageHeadroom(ctx, tx, 4<<20); err != nil {
			return err
		}

		if e := tx.QueryRowContext(ctx, `SELECT state FROM artifact_design_documents WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&input.State); e != nil {
			return e
		}
		if e := work.need(ctx, tx, k, string(input.State), func(ctx context.Context) (err error) {
			result, err = designRun(ctx, input)
			return err
		}); e != nil {
			return e
		}
		if bytes.Equal(input.State, result.State) {
			return nil
		}
		_, e := tx.ExecContext(ctx, `UPDATE artifact_design_documents SET state=?,revision=revision+1,updated_by=?,updated_at=? WHERE workspace_id=? AND page_id=?`, result.State, actor, tsformat.Format(time.Now()), k.WorkspaceID, k.PageID)
		return e
	})
	return result, err
}
func (h *PageHandler) ApplyDesign(w http.ResponseWriter, r *http.Request) {
	k, r, ok := h.designKey(w, r)
	if !ok {
		return
	}
	var p struct {
		Operations json.RawMessage `json:"operations"`
		Message    string          `json:"message,omitempty"`
	}
	if !designDecode(w, r, &p, 4<<20) {
		return
	}
	if len(p.Operations) == 0 {
		designError(w, artifacts.ErrVersionInvalid)
		return
	}
	room := h.designRoom(k)
	room.mu.Lock()
	defer room.mu.Unlock()
	result, receipt, err := h.designVersionedMutationLocked(r, k, design.Request{Operations: p.Operations}, p.Message)
	if err != nil {
		designError(w, err)
		return
	}
	room.broadcast(designUpdateFrame(result.Update), nil)
	if err = h.designCompleteTask(r, k, receipt.Version); err != nil {
		designError(w, err)
		return
	}
	writeJSON(w, 200, designOperationsResponse{Nodes: result.Nodes, Order: result.Order, Version: receipt.Version})
}
func (h *PageHandler) designSnapshotLocked(r *http.Request, k artifacts.VersionKey, message string) (artifacts.VersionReceipt, error) {
	var state []byte
	var base, revision int64
	if err := h.designTx(designAuditProbe(r), k, true, func(ctx context.Context, tx *sql.Tx, _ string) error {
		return tx.QueryRowContext(ctx, `SELECT d.state,h.latest_version,d.revision FROM artifact_design_documents d JOIN artifact_version_heads h ON h.workspace_id=d.workspace_id AND h.page_id=d.page_id WHERE d.workspace_id=? AND d.page_id=?`, k.WorkspaceID, k.PageID).Scan(&state, &base, &revision)
	}); err != nil {
		return artifacts.VersionReceipt{}, err
	}
	receipt, err := h.designStore(r.Context()).Apply(r.Context(), k, designVersionRequest(state, base, message), h.designAuthority(r, k, true))
	if err != nil {
		return receipt, err
	}
	_, err = h.db.ExecContext(r.Context(), `UPDATE artifact_design_documents SET saved_revision=? WHERE workspace_id=? AND page_id=? AND revision=?`, revision, k.WorkspaceID, k.PageID, revision)
	return receipt, err
}
func (h *PageHandler) SnapshotDesign(w http.ResponseWriter, r *http.Request) {
	k, r, ok := h.designKey(w, r)
	if !ok {
		return
	}
	var p struct {
		Message string `json:"message,omitempty"`
	}
	if !designDecode(w, r, &p, 8192) {
		return
	}
	room := h.designRoom(k)
	room.mu.Lock()
	defer room.mu.Unlock()
	receipt, err := h.designSnapshotLocked(r, k, p.Message)
	if err != nil {
		designError(w, err)
		return
	}
	writeJSON(w, 200, receipt)
}
func (h *PageHandler) DesignVersions(w http.ResponseWriter, r *http.Request) {
	k, r, ok := h.designReadKey(w, r)
	if !ok {
		return
	}
	readAuth := h.designAuthority(r, k, false)
	private := false
	view, err := h.designStore(r.Context()).View(r.Context(), k, func(ctx context.Context, tx *sql.Tx) (string, artifacts.VersionSelection, error) {
		actor, e := readAuth(ctx, tx)
		if e != nil {
			return "", artifacts.VersionSelection{}, e
		}
		_, _, readLive, e := h.designHistoryReader(ctx, tx, r, k)
		if e != nil {
			return "", artifacts.VersionSelection{}, e
		}
		if e := tx.QueryRowContext(ctx, `SELECT private_audience FROM pages WHERE id=? AND workspace_id=?`, k.PageID, k.WorkspaceID).Scan(&private); e != nil {
			return "", artifacts.VersionSelection{}, e
		}
		return actor, artifacts.VersionSelection{SharedOnly: !readLive, IncludeHistory: readLive}, nil
	})
	if err != nil {
		designError(w, err)
		return
	}
	notifyDesignAdminAudit(r)
	writeJSON(w, 200, designVersionListResponse{Versions: questionVersions(r.Context(), view.Versions), LatestVersion: view.State.LatestVersion, SharedVersion: view.State.SharedVersion, PrivateAudience: private})
}

func (h *PageHandler) RestoreDesign(w http.ResponseWriter, r *http.Request) {
	k, r, ok := h.designKey(w, r)
	if !ok {
		return
	}
	var p struct {
		Version int64 `json:"version"`
	}
	if !designDecode(w, r, &p, 8192) {
		return
	}
	room := h.designRoom(k)
	room.mu.Lock()
	defer room.mu.Unlock()
	manifest, err := h.designStore(r.Context()).ReadVersion(r.Context(), k, p.Version, artifactAuditProbe(h.designAuthority(r, k, true)))
	if err != nil {
		designError(w, err)
		return
	}
	target, ok := manifest.Files["design.yjs"]
	if !ok {
		designError(w, artifacts.ErrVersionInvalid)
		return
	}
	result, receipt, err := h.designVersionedMutationLocked(r, k, design.Request{Replace: target.Content}, "Restore Design version")
	if err != nil {
		designError(w, err)
		return
	}
	room.broadcast(designUpdateFrame(result.Update), nil)
	writeJSON(w, 200, receipt)
}

// REST mutations and restores publish their normal version and collaborative
// head in one VersionStore transaction. A quota or authorization failure leaves
// both previous heads untouched; connected browsers see only committed results.
func (h *PageHandler) designVersionedMutationLocked(r *http.Request, k artifacts.VersionKey, input design.Request, message string) (design.Result, artifacts.VersionReceipt, error) {
	var state []byte
	var base, revision int64
	err := h.designTx(designAuditProbe(r), k, true, func(ctx context.Context, tx *sql.Tx, _ string) error {
		return tx.QueryRowContext(ctx, `SELECT d.state,d.revision,h.latest_version FROM artifact_design_documents d JOIN artifact_version_heads h ON h.workspace_id=d.workspace_id AND h.page_id=d.page_id WHERE d.workspace_id=? AND d.page_id=?`, k.WorkspaceID, k.PageID).Scan(&state, &revision, &base)
	})
	if err != nil {
		return design.Result{}, artifacts.VersionReceipt{}, err
	}
	input.State = state
	result, err := designRun(r.Context(), input)
	if err != nil {
		return result, artifacts.VersionReceipt{}, err
	}
	calls := 0
	editAuth := h.designAuthority(r, k, true)
	auth := func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, e := editAuth(ctx, tx)
		if e != nil {
			return "", e
		}
		var current int64
		if e = tx.QueryRowContext(ctx, `SELECT revision FROM artifact_design_documents WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&current); e != nil {
			return "", e
		}
		if current != revision {
			return "", artifacts.ErrVersionConflict
		}
		calls++
		if calls == 2 {
			_, e = tx.ExecContext(ctx, `UPDATE artifact_design_documents SET state=?,revision=revision+1,saved_revision=revision+1,updated_by=?,updated_at=? WHERE workspace_id=? AND page_id=? AND revision=?`, result.State, actor, tsformat.Format(time.Now()), k.WorkspaceID, k.PageID, revision)
			if e != nil {
				return "", e
			}
			// The last content write can run triggers too. Recheck the original
			// credential, policy and both audit receipts after that write.
			if _, e = editAuth(ctx, tx); e != nil {
				return "", e
			}
		}
		return actor, nil
	}
	receipt, err := h.designStore(r.Context()).Apply(r.Context(), k, designVersionRequest(result.State, base, message), auth)
	return result, receipt, err
}
