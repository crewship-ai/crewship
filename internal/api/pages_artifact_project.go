package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

const journalArtifactProjectShared journal.EntryType = "artifact.project_shared"

var errArtifactProjectAccess = errors.New("artifact project access denied")
var errArtifactProjectAnchor = errors.New("artifact anchor no longer matches")
var errArtifactProjectSlugTaken = errors.New("artifact slug already in use")

type artifactProjectFile struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	MediaType string `json:"media_type"`
}

// Presence is significant: JSON null or a missing content field is not an
// intentional empty file. The outer decoder also rejects duplicate fields.
func (f *artifactProjectFile) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := decodeArtifactProjectJSONBytes(raw, &fields); err != nil {
		return err
	}
	if len(fields) != 3 || fields["path"] == nil || fields["content"] == nil || fields["media_type"] == nil {
		return fmt.Errorf("file requires path, content and media_type strings")
	}
	type wire artifactProjectFile
	var value wire
	if err := decodeArtifactProjectJSONBytes(raw, &value); err != nil {
		return err
	}
	*f = artifactProjectFile(value)
	return nil
}

type artifactProjectPublish struct {
	BaseVersion *int64                `json:"base_version"`
	EntryPoint  string                `json:"entrypoint"`
	Files       []artifactProjectFile `json:"files"`
	Message     string                `json:"message"`
}
type artifactProjectCreate struct {
	CreatedByTest bool                  `json:"created_by_test,omitempty"`
	Slug          string                `json:"slug"`
	Name          string                `json:"name"`
	BaseVersion   *int64                `json:"base_version,omitempty"`
	EntryPoint    string                `json:"entrypoint"`
	Files         []artifactProjectFile `json:"files"`
	Message       string                `json:"message"`
	// Template names an App that the server fills in instead of Files.
	Template string `json:"template,omitempty"`
	Language string `json:"language,omitempty"`
	TimeZone string `json:"time_zone,omitempty"`
}

// artifactCanonicalURL is the one address of any artifact (#5129): its
// Artifacts detail by immutable page ID, in its workspace. Documents, projects
// and every other generated link use it; old /pages addresses still open,
// because the web app moves them here.
func artifactCanonicalURL(pageID, workspaceID string) string {
	return artifactProjectURL(pageID, workspaceID, 0)
}

// artifactProjectURL is where a project response sends a person: its
// Artifacts detail by immutable page ID (#4995), in the workspace it belongs
// to. A positive version pins that version (a share link opens the shared
// version, never Latest); 0 opens the latest one. Old /pages/<slug>?artifact=1
// links still work: the web app moves them here with the same identity.
func artifactProjectURL(pageID, workspaceID string, version int64) string {
	q := url.Values{"workspace_id": {workspaceID}}
	if version > 0 {
		q.Set("version", strconv.FormatInt(version, 10))
	}
	return "/artifacts/" + url.PathEscape(pageID) + "?" + q.Encode()
}

func artifactProjectsEnabled() bool { return os.Getenv("CREWSHIP_ARTIFACT_PROJECTS_ENABLED") == "true" }
func (h *PageHandler) artifactProjectEnabled(ctx context.Context) bool {
	if artifactProjectsEnabled() {
		return true
	}
	enabled, err := featureflags.IsEnabledWith(ctx, h.pageAuthReader(ctx), WorkspaceIDFromContext(ctx), "artifact_projects")
	return err == nil && enabled
}
func (h *PageHandler) ArtifactProjectAvailability(w http.ResponseWriter, r *http.Request) {
	artifactCommentHeaders(w)
	if validateContentHumanCredential(r, h.pageAuthReader(r.Context()), "pages:read") != nil {
		replyError(w, http.StatusForbidden, "current artifact project read authority required")
		return
	}
	out := artifactProjectAvailabilityResponse{Enabled: h.artifactProjectEnabled(r.Context()), Dashboards: h.artifactDataEnabled(r.Context())}
	if agent := strings.TrimSpace(r.URL.Query().Get("agent_id")); agent != "" {
		ctx := r.Context()
		workspace := WorkspaceIDFromContext(ctx)
		var crew sql.NullString
		err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT crew_id FROM agents WHERE id=? AND workspace_id=?`, agent, workspace).Scan(&crew)
		allowed := err == nil && crew.Valid && h.artifactAgentPolicyAllows(ctx, workspace, crew.String)
		out.CanCreate = new(bool)
		switch {
		case !allowed:
			out.Code = artifacts.CodeCrewNotAllowed
		case out.Enabled:
			user := UserFromContext(ctx)
			*out.CanCreate = user != nil && h.artifactPrincipalMayCreate(ctx, workspace, user.ID)
		}
	}
	writeJSON(w, 200, out)
}
func (h *PageHandler) artifactProjectStore(ctx context.Context) *artifacts.VersionStore {
	return artifacts.NewVersionStore(h.db, artifacts.VersionOptions{Enabled: h.artifactProjectEnabled(ctx)})
}

func artifactProjectDecode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeArtifactProjectToolJSON(w, r, v, 36<<20)
}

func artifactProjectError(w http.ResponseWriter, err error) {
	if artifactStorageRefusal(w, err) || artifactFilesRefusal(w, err, false) || appKitRefusal(w, err) {
		return
	}
	switch {
	case errors.Is(err, artifacts.ErrDisabled):
		replyError(w, 404, "artifact projects are not enabled")
	case errors.Is(err, artifacts.ErrVersionDurability):
		replyError(w, 503, "durable artifact storage is unavailable; keep your draft and contact the operator")
	case errors.Is(err, errArtifactProjectAccess), errors.Is(err, artifacts.ErrVersionAuthority):
		replyError(w, 403, "current artifact project write authority required")
	case errors.Is(err, artifacts.ErrLibraryPinCorrupt):
		writeJSON(w, 409, map[string]any{"error": "The pinned copy is damaged; pin the library again.", "code": "artifact_library_pin_corrupt"})
	case errors.Is(err, artifacts.ErrLibraryUnreadable):
		replyError(w, 404, "library or its published version not found")
	case errors.Is(err, artifacts.ErrVersionNotFound), errors.Is(err, artifacts.ErrVersionContentType), errors.Is(err, sql.ErrNoRows):
		replyError(w, 404, "artifact project or selected version not found")
	case errors.Is(err, errArtifactProjectAnchor):
		writeJSON(w, 409, map[string]any{"error": "The selected element no longer matches this version. Select it again using a stable element ID or ask the agent for clarification. Your comment draft is preserved.", "code": "artifact_anchor_mismatch"})
	case errors.Is(err, errArtifactProjectSlugTaken):
		writeJSON(w, 409, map[string]any{"error": "This address is already in use. Choose another slug.", "code": "artifact_slug_taken"})
	case errors.Is(err, artifacts.ErrVersionConflict):
		writeJSON(w, 409, map[string]any{"error": "This project changed. Read the current version and compare your changes before publishing again. Your draft has not been discarded.", "code": "artifact_version_conflict"})
	case errors.As(err, new(*pages.LimitError)):
		limit, _ := pagesLimitFrom(err)
		writePagesLimit(w, limit)
	case errors.Is(err, artifacts.ErrVersionQuota):
		writeJSON(w, 413, map[string]any{"error": "Project history quota is full. Every existing version is retained and your draft stays in this browser. Copy your source files to keep them; saving more versions is not possible until history space is available.", "code": "artifact_history_quota"})
	case errors.Is(err, artifacts.ErrVersionInvalid):
		replyError(w, 400, err.Error())
	case errors.Is(err, errArtifactRunCap):
		writeJSON(w, 429, map[string]any{"error": "This run reached its artifact limit. Ask the human to send a new message, or ask an admin to raise the limit.", "code": "artifact_run_limit"})
	default:
		replyError(w, 500, "artifact project operation failed; changes are not acknowledged")
	}
}
func (h *PageHandler) artifactProjectStart(w http.ResponseWriter, r *http.Request) (artifacts.VersionKey, bool) {
	artifactCommentHeaders(w)
	k := artifacts.VersionKey{WorkspaceID: WorkspaceIDFromContext(r.Context())}
	if !h.artifactProjectEnabled(r.Context()) {
		artifactProjectError(w, artifacts.ErrDisabled)
		return k, false
	}
	ref := r.PathValue("slug")
	column := "slug"
	if strings.HasPrefix(ref, "@") {
		column = "id"
		ref = strings.TrimPrefix(ref, "@")
	}
	if h.db.QueryRowContext(r.Context(), "SELECT id FROM pages WHERE workspace_id=? AND "+column+"=?", k.WorkspaceID, ref).Scan(&k.PageID) != nil {
		artifactProjectError(w, artifacts.ErrVersionNotFound)
		return k, false
	}
	return k, true
}

// Every path checks live credentials, membership and Page ACL under the store's
// writer fence. A retained chat principal alone never grants a Page mutation.
func (h *PageHandler) artifactProjectAuthority(r *http.Request, k artifacts.VersionKey, write, share bool) artifacts.VersionAuthorize {
	var admittedEpoch string
	r = ensureDesignAdminAuditRequest(r, write || share)
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		if !h.artifactProjectEnabled(ctx) {
			return "", artifacts.ErrDisabled
		}
		request := r.WithContext(ctx)
		var attached bool
		if tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_version_heads WHERE workspace_id=? AND page_id=? AND content_type='artifact_project')`, k.WorkspaceID, k.PageID).Scan(&attached) != nil || !attached {
			return "", artifacts.ErrVersionNotFound
		}
		user := UserFromContext(ctx)
		unattended := unattendedRunFrom(ctx)
		if user == nil && unattended == nil {
			return "", artifacts.ErrVersionNotFound
		}
		rec, err := h.loadPageForRead(ctx, k.WorkspaceID, "@"+k.PageID)
		if err != nil || rec.OwnerUserID == "" || rec.OwnerCrewID != "" {
			return "", artifacts.ErrVersionNotFound
		}
		if unattended != nil {
			// A run without a human (#5339) exists only with the flag on.
			if user != nil || !h.artifactRunModesOn(ctx, k.WorkspaceID) {
				return "", artifacts.ErrVersionNotFound
			}
			return h.authorizeUnattendedArtifactRun(ctx, tx, unattended, k.WorkspaceID, rec, write, share)
		}
		if run, _ := ctx.Value(artifactRunKey{}).(*artifactRunAuthority); run != nil {
			if h.artifactRunModesOn(ctx, k.WorkspaceID) {
				return h.authorizeScopedArtifactRun(ctx, tx, run, k.WorkspaceID, rec, write, share)
			}
			// The authenticated run may not enumerate other projects belonging to its
			// human. Recheck the retained Page binding in this same fenced transaction.
			bound, scopeErr := h.artifactProjectRunPage(ctx, run)
			if scopeErr != nil || !bound.Valid || bound.String != k.PageID {
				return "", artifacts.ErrVersionNotFound
			}
			if share || run.WorkspaceID != k.WorkspaceID || run.HumanUserID != rec.OwnerUserID || h.checkOriginalUserArtifactRunPrincipal(ctx, run) != nil || !h.artifactAgentPolicyAllows(ctx, k.WorkspaceID, run.CrewID) {
				return "", errArtifactProjectAccess
			}
			if h.checkArtifactProjectRunConsent(ctx, run, k.PageID) != nil {
				return "", errArtifactProjectAccess
			}
			operation := "read"
			if write {
				operation = "write"
			}
			if err := h.recordConsentedRunAccess(ctx, tx, run, k.PageID, operation); err != nil {
				return "", err
			}
			return "agent:" + run.AgentID + ":" + run.RunID, nil
		}
		agent, _ := pageGrantCallerIsAgent(request)
		if agent || projectAgentFrom(ctx) != nil || InternalTokenWorkspaceFromContext(ctx) != "" {
			return "", artifacts.ErrVersionNotFound
		}
		scope := "pages:read"
		if write || share {
			scope = "pages:write"
		}
		if validateContentHumanCredential(request, tx, scope) != nil {
			return "", errArtifactProjectAccess
		}
		role, err := h.liveContentHumanRole(ctx, k.WorkspaceID, user.ID)
		guest := false
		if err != nil {
			// A Guest reads only the shared version of an artifact shared
			// with them by name, and never writes, shares or owns through it.
			if write || share || rec.OwnerUserID == user.ID {
				return "", artifacts.ErrVersionNotFound
			}
			if guest, err = guestSharedArtifactReader(ctx, tx, k.WorkspaceID, k.PageID, user.ID); err != nil || !guest {
				return "", artifacts.ErrVersionNotFound
			}
		}
		if (write && !share) || rec.OwnerUserID != user.ID {
			var epoch string
			if err := tx.QueryRowContext(ctx, `SELECT CAST(authority_revision AS TEXT) FROM workspaces WHERE id=? AND deleted_at IS NULL`, k.WorkspaceID).Scan(&epoch); err != nil {
				return "", err
			}
			if admittedEpoch != "" && epoch != admittedEpoch {
				return "", errArtifactProjectAccess
			}
			admittedEpoch = epoch
		}
		if rec.OwnerUserID == user.ID || guest {
			return user.ID, nil
		}
		viewer, err := h.loadViewer(ctx, k.WorkspaceID, user.ID)
		if err != nil {
			return "", err
		}
		viewer.Role = role
		// PRD §5: a workspace OWNER/ADMIN reads every version of any Project,
		// private or not, audited in this transaction. Read only: writes and
		// sharing keep the paths below.
		if !write && !share && workspaceArtifactReader(role) {
			audit := rec.PrivateAudience
			if !audit {
				if audit, err = h.reachedOnlyByAdminRole(ctx, k.WorkspaceID, rec, user.ID); err != nil {
					return "", err
				}
			}
			if audit {
				if err := h.recordArtifactAdminRead(ctx, tx, r, k, rec, user.ID); err != nil {
					return "", err
				}
			}
			return user.ID, nil
		}
		// Private audience remains a separate boundary even for an Edit grant.
		if rec.PrivateAudience {
			return "", artifacts.ErrVersionNotFound
		}
		allowed, err := h.canSeePage(ctx, k.WorkspaceID, rec, nil, viewer)
		if err != nil || !allowed {
			return "", artifacts.ErrVersionNotFound
		}
		editor := h.artifactProjectHumanEditor(ctx, k, rec, viewer)
		if editor && !share {
			return user.ID, nil
		}
		var pin int64
		if tx.QueryRowContext(ctx, `SELECT shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&pin) != nil || pin == 0 {
			return "", artifacts.ErrVersionNotFound
		}
		// Only a reader entitled to this shared pin may learn that a write
		// was denied. An ungranted Page remains indistinguishable from absent.
		if write || share {
			return "", errArtifactProjectAccess
		}
		return user.ID, nil
	}
}
func artifactProjectRequest(p artifactProjectPublish) (artifacts.VersionRequest, error) {
	if p.BaseVersion == nil || *p.BaseVersion < 0 {
		return artifacts.VersionRequest{}, fmt.Errorf("%w: base_version required", artifacts.ErrVersionInvalid)
	}
	files := map[string]artifacts.VersionFile{}
	for _, f := range p.Files {
		if _, ok := files[f.Path]; ok {
			return artifacts.VersionRequest{}, fmt.Errorf("%w: duplicate file path", artifacts.ErrVersionInvalid)
		}
		if !utf8.ValidString(f.Content) {
			return artifacts.VersionRequest{}, artifacts.ErrVersionInvalid
		}
		files[f.Path] = artifacts.VersionFile{Content: []byte(f.Content), MediaType: f.MediaType}
	}
	if err := checkAppKitSource(p.EntryPoint, files); err != nil {
		return artifacts.VersionRequest{}, err
	}
	return artifacts.VersionRequest{BaseVersion: *p.BaseVersion, EntryPoint: p.EntryPoint, Files: files, Message: p.Message}, nil
}
func (h *PageHandler) CreateArtifactProject(w http.ResponseWriter, r *http.Request) {
	artifactCommentHeaders(w)
	if !h.artifactProjectEnabled(r.Context()) {
		artifactProjectError(w, artifacts.ErrDisabled)
		return
	}
	uploadKey := artifacts.VersionKey{WorkspaceID: WorkspaceIDFromContext(r.Context())}
	bound, cleanup, e := artifactStorageUpload(w, r, h.artifactProjectStore(r.Context()), uploadKey, 36<<20, h.artifactCreationUploadAuthority(r, uploadKey.WorkspaceID))
	if e != nil {
		artifactProjectError(w, e)
		return
	}
	defer cleanup()
	r = bound
	var p artifactProjectCreate
	if !artifactProjectDecode(w, r, &p) {
		return
	}
	if p.CreatedByTest {
		agent, _ := pageGrantCallerIsAgent(r)
		if r.Context().Value(artifactRunKey{}) == nil && (agent || projectAgentFrom(r.Context()) != nil) {
			artifactProjectError(w, errArtifactProjectAccess)
			return
		}
	}
	spec := pages.Document{APIVersion: pages.DocumentAPIVersion, Kind: pages.DocumentKind, Metadata: pages.Metadata{Slug: p.Slug, Name: p.Name}}
	if spec.ValidateEmpty() != nil || len(p.Name) > 200 || p.BaseVersion != nil && *p.BaseVersion != 0 {
		artifactProjectError(w, artifacts.ErrVersionInvalid)
		return
	}
	user := UserFromContext(r.Context())
	if user == nil {
		artifactProjectError(w, errArtifactProjectAccess)
		return
	}
	k := artifacts.VersionKey{WorkspaceID: WorkspaceIDFromContext(r.Context()), PageID: generateCUID()}
	template, ok := h.artifactTemplate(w, r, p, k)
	if !ok {
		return
	}
	var req artifacts.VersionRequest
	if template != nil {
		req = template.request
	} else {
		base := int64(0)
		var err error
		if req, err = artifactProjectRequest(artifactProjectPublish{&base, p.EntryPoint, p.Files, p.Message}); err != nil {
			artifactProjectError(w, err)
			return
		}
	}
	// Slides are parked: stored decks open, a new one needs artifact_slides.
	if !h.artifactSlidesEnabled(r.Context()) {
		if _, err := artifacts.ParseSlidesArtifact(k.PageID, req.Files); err == nil {
			replyArtifactSlidesOff(w)
			return
		}
	}
	raw, _ := json.Marshal(spec)
	staged := false
	createdByTest := p.CreatedByTest
	auth := func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		if !h.artifactProjectEnabled(ctx) {
			return "", artifacts.ErrDisabled
		}
		r = r.WithContext(ctx)
		actor := user.ID
		scopedRun := h.artifactRunModesRun(ctx)
		if a := scopedRun; a != nil {
			// Flag on (#5317): no exact-run consent. The per-run create cap is
			// checked when the page is inserted below; a staged recheck must
			// find this run's own created row.
			if a.WorkspaceID != k.WorkspaceID || a.HumanUserID != user.ID || h.checkScopedArtifactRun(ctx, a, "pages:write") != nil {
				return "", errArtifactProjectAccess
			}
			// The human's typed creation still decides the test marker, and a
			// withdrawn one creates nothing.
			recordedTestOrigin, e := h.artifactProjectScopedTestOrigin(ctx, a)
			if e != nil || p.CreatedByTest && !recordedTestOrigin {
				return "", errArtifactProjectAccess
			}
			createdByTest = recordedTestOrigin
			if staged {
				var mine int
				if tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_run_access WHERE run_id=? AND page_id=? AND source='created'`, a.RunID, k.PageID).Scan(&mine) != nil || mine != 1 {
					return "", errArtifactProjectAccess
				}
			}
			actor = "agent:" + a.AgentID + ":" + a.RunID
		} else if a, _ := ctx.Value(artifactRunKey{}).(*artifactRunAuthority); a != nil {
			if a.WorkspaceID != k.WorkspaceID || a.HumanUserID != user.ID || h.checkOriginalUserArtifactRunPrincipal(ctx, a) != nil || !h.artifactAgentPolicyAllows(ctx, a.WorkspaceID, a.CrewID) {
				return "", errArtifactProjectAccess
			}
			expectedPage := ""
			if staged {
				expectedPage = k.PageID
			}
			if h.checkArtifactProjectRunConsent(ctx, a, expectedPage) != nil {
				return "", errArtifactProjectAccess
			}
			recordedTestOrigin, e := h.artifactProjectCreationTestOrigin(ctx, a)
			if e != nil || p.CreatedByTest && !recordedTestOrigin {
				return "", errArtifactProjectAccess
			}
			createdByTest = recordedTestOrigin
			actor = "agent:" + a.AgentID + ":" + a.RunID
		} else {
			agent, _ := pageGrantCallerIsAgent(r)
			if agent || projectAgentFrom(ctx) != nil || InternalTokenWorkspaceFromContext(ctx) != "" || validateContentHumanCredential(r, tx, "pages:write") != nil {
				return "", errArtifactProjectAccess
			}
		}
		role, e := h.liveContentHumanRole(ctx, k.WorkspaceID, user.ID)
		if e != nil {
			return "", errArtifactProjectAccess
		}
		var caps sql.NullString
		if tx.QueryRowContext(ctx, `SELECT capabilities FROM workspace_members WHERE workspace_id=? AND user_id=?`, k.WorkspaceID, user.ID).Scan(&caps) != nil {
			return "", errArtifactProjectAccess
		}
		if !canRole(role, "create") && !HasCapability(resolveCapabilitiesFromRow(caps, role), CapabilityPageCreate) {
			return "", errArtifactProjectAccess
		}
		if !staged {
			if e = pages.CheckCap(ctx, tx, k.WorkspaceID); e != nil {
				return "", e
			}
		}
		if staged {
			var valid int
			if tx.QueryRowContext(ctx, `SELECT count(*) FROM pages WHERE id=? AND workspace_id=? AND owner_user_id=? AND slug=? AND name=? AND spec_json=? AND private_audience=1 AND owner_crew_id IS NULL AND folder_id IS NULL AND created_by_test=?`, k.PageID, k.WorkspaceID, user.ID, p.Slug, p.Name, string(raw), createdByTest).Scan(&valid) != nil || valid != 1 {
				return "", errArtifactProjectAccess
			}
			return actor, nil
		}
		stamp := tsformat.Format(h.clock.Now())
		if _, e = tx.ExecContext(ctx, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at,private_audience,created_by_test) VALUES(?,?,?,?,?,?,?,?,1,?)`, k.PageID, k.WorkspaceID, p.Slug, p.Name, user.ID, string(raw), stamp, stamp, createdByTest); e != nil {
			if isUniqueViolation(e) {
				var taken bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pages WHERE workspace_id=? AND slug=?)`, k.WorkspaceID, p.Slug).Scan(&taken); err != nil {
					return "", err
				}
				if taken {
					return "", errArtifactProjectSlugTaken
				}
			}
			return "", e
		}
		if e = insertPageVersion(ctx, tx, k.PageID, 1, string(raw), user.ID, stamp); e != nil {
			return "", e
		}
		if a, _ := ctx.Value(artifactRunKey{}).(*artifactRunAuthority); a != nil {
			sealed, e := tx.ExecContext(ctx, `UPDATE chats SET private_artifact_author_user_id=? WHERE id=? AND workspace_id=? AND created_by=? AND visibility='private' AND (private_artifact_author_user_id IS NULL OR private_artifact_author_user_id=?)`, user.ID, a.ChatID, k.WorkspaceID, user.ID, user.ID)
			if e != nil {
				return "", e
			}
			if n, _ := sealed.RowsAffected(); n != 1 {
				return "", errArtifactProjectAccess
			}
			if _, e = tx.ExecContext(ctx, `INSERT INTO artifact_project_origins(page_id,workspace_id,human_user_id,chat_id,agent_id,message_id,created_at) VALUES(?,?,?,?,?,?,?)`, k.PageID, k.WorkspaceID, user.ID, a.ChatID, a.AgentID, a.MessageID, stamp); e != nil {
				return "", e
			}
			if scopedRun != nil {
				if e = h.reserveScopedArtifactRunCreate(ctx, tx, a, k.WorkspaceID, k.PageID); e != nil {
					return "", e
				}
				staged = true
				return actor, nil
			}
			result, e := tx.ExecContext(ctx, `UPDATE artifact_project_run_consents SET result_page_id=? WHERE run_id=? AND result_page_id IS NULL AND revoked_at IS NULL`, k.PageID, a.RunID)
			if e != nil {
				return "", e
			}
			if n, _ := result.RowsAffected(); n != 1 {
				return "", errArtifactProjectAccess
			}
		}
		staged = true
		return actor, nil
	}
	var receipt artifacts.VersionReceipt
	save := func(files []artifacts.AttachedFile) (err error) {
		req.Attached = files
		receipt, err = h.artifactProjectStore(r.Context()).Apply(r.Context(), k, req, auth)
		return err
	}
	var err error
	if template != nil {
		err = h.attachTemplateFiles(r.Context(), k.WorkspaceID, user.ID, template.attached, save)
	} else {
		err = save(nil)
	}
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	created := map[string]any{"page_id": k.PageID, "slug": p.Slug, "version": receipt.Version, "url": artifactProjectURL(k.PageID, k.WorkspaceID, 0)}
	if warnings := h.appKitWarnings(r.Context(), k, receipt.Version, req); len(warnings) > 0 {
		created["warnings"] = warnings
	}
	writeJSON(w, 201, created)
}
func (h *PageHandler) PublishArtifactProject(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	// Reject readers before decoding their payloads.
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactProjectError(w, err)
		return
	}
	bound, cleanup, e := artifactStorageUpload(w, r, h.artifactProjectStore(r.Context()), k, 36<<20, artifactAuditProbe(h.artifactProjectAuthority(r, k, true, false)))
	if e != nil {
		artifactProjectError(w, e)
		return
	}
	defer cleanup()
	r = bound
	var p artifactProjectPublish
	if !artifactProjectDecode(w, r, &p) {
		return
	}
	req, err := artifactProjectRequest(p)
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	authority := h.artifactProjectMutationAuthority(r, k, req.BaseVersion)
	// The same rule as at creation: an App does not turn into a new deck.
	if !h.artifactSlidesEnabled(r.Context()) {
		if _, e := artifacts.ParseSlidesArtifact(k.PageID, req.Files); e == nil {
			authority = artifactSlidesKeptAuthority(authority, k, req.BaseVersion)
		}
	}
	out, err := h.artifactProjectStore(r.Context()).Apply(r.Context(), k, req, authority)
	if errors.Is(err, errArtifactSlidesOff) {
		replyArtifactSlidesOff(w)
		return
	}
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	receipt := h.artifactProjectReceipt(r, k, out)
	receipt.Warnings = h.appKitWarnings(r.Context(), k, out.Version, req)
	writeJSON(w, 200, receipt)
}
func (h *PageHandler) artifactProjectCheck(r *http.Request, k artifacts.VersionKey, write bool) error {
	authority := h.artifactProjectAuthority(r, k, write, false)
	if write {
		// A write pre-check; the write's own transaction records the audit.
		authority = artifactAuditProbe(authority)
	}
	_, err := h.artifactProjectStore(r.Context()).Quota(r.Context(), k, authority)
	return err
}
func (h *PageHandler) RestoreArtifactProject(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	if _, err := h.artifactProjectStore(r.Context()).Quota(r.Context(), k, artifactAuditProbe(h.artifactProjectOwnerAuthority(r, k))); err != nil {
		artifactProjectError(w, err)
		return
	}
	var p struct {
		BaseVersion *int64 `json:"base_version"`
		Version     int64  `json:"version"`
	}
	if !artifactProjectDecode(w, r, &p) {
		return
	}
	if p.BaseVersion == nil || p.Version < 1 {
		artifactProjectError(w, artifacts.ErrVersionInvalid)
		return
	}
	out, err := h.artifactProjectStore(r.Context()).Restore(r.Context(), k, *p.BaseVersion, p.Version, h.artifactProjectOwnerMutationAuthority(r, k, *p.BaseVersion))
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	writeJSON(w, 200, h.artifactProjectReceipt(r, k, out))
}

type artifactProjectShareResponse struct {
	SharedVersion int64  `json:"shared_version"`
	URL           string `json:"url"`
	// Warnings are findings about a shared App made of blocks (app.json).
	Warnings []appkit.Problem `json:"warnings,omitempty"`
}

func (h *PageHandler) ShareArtifactProject(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactProjectError(w, err)
		return
	}
	var p artifactShareRequest
	if !artifactProjectDecode(w, r, &p) {
		return
	}
	if p.keepsLinks() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Links cannot be kept when an artifact is shared. Nothing was shared. Leave out keep_public_links and keep_client_links, and create new links after sharing.", "code": "share_keeps_no_links"})
		return
	}
	if !p.valid() {
		artifactProjectError(w, artifacts.ErrVersionInvalid)
		return
	}
	auth := h.artifactProjectAuthority(r, k, true, true)
	sharedOnce := false
	var opening *artifactShareOpening
	var notify []func()
	var warnings []appkit.Problem
	err := h.artifactProjectStore(r.Context()).Share(r.Context(), k, *p.BaseVersion, p.Version, func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, e := auth(ctx, tx)
		if e != nil {
			return "", e
		}
		if sharedOnce {
			return actor, nil
		}
		if opening != nil {
			// The store checked the version and the right to share once more: a dry run ends here.
			return "", errArtifactShareReviewed
		}
		reviewed, e := h.artifactShareReview(ctx, tx, k, p, actor)
		if e != nil {
			return "", e
		}
		if warnings, e = checkAppKitShare(ctx, tx, k, *p.BaseVersion, p.Version); e != nil {
			return "", e
		}
		if !p.DryRun {
			if reviewed.EndsPrivate && !p.Confirm {
				return "", errArtifactShareReviewRequired
			}
			if p.Confirm && !validPageReviewToken(p.ReviewToken, reviewed.ReviewToken) {
				opening = reviewed
				return "", errArtifactShareReviewStale
			}
		}
		if p.DryRun {
			opening = reviewed
			return actor, nil
		}
		stamp := tsformat.Format(h.clock.Now())
		if reviewed.EndsPrivate {
			if notify, e = h.artifactShareEndLinks(ctx, tx, k, actor, stamp); e != nil {
				return "", e
			}
		}
		shared, e := h.auditProjectShared(ctx, tx, k, actor, p.Version, stamp)
		if e != nil {
			return "", e
		}
		notify = append(notify, shared)
		_, e = tx.ExecContext(ctx, `UPDATE pages SET private_audience=0,updated_at=? WHERE id=? AND workspace_id=?`, stamp, k.PageID, k.WorkspaceID)
		if e == nil {
			sharedOnce = true
		}
		return actor, e
	})
	switch {
	case errors.Is(err, errArtifactShareReviewed):
		opening.Warnings = warnings
		writeJSON(w, 200, opening)
		return
	case errors.Is(err, errArtifactShareReviewStale):
		writeJSON(w, 409, map[string]any{"error": "Who can open this artifact changed. Nothing was shared. Check the list and share again.", "code": "stale_review", "preview": opening})
		return
	case errors.Is(err, errArtifactShareReviewRequired):
		replyCode(w, 409, "review_required", "Sharing ends the privacy of this artifact. Read who can open it (dry_run), then confirm with that review_token.")
		return
	case err != nil:
		artifactProjectError(w, err)
		return
	}
	for _, publish := range notify {
		if publish != nil {
			publish()
		}
	}
	writeJSON(w, 200, artifactProjectShareResponse{SharedVersion: p.Version, URL: artifactProjectURL(k.PageID, k.WorkspaceID, p.Version), Warnings: warnings})
}

// auditProjectShared records which version people see from now on. The returned
// func runs after the commit.
func (h *PageHandler) auditProjectShared(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, actor string, version int64, stamp string) (func(), error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,?,?,?,?)`, generateCUID(), k.WorkspaceID, actor, "artifact.project_shared", "page", k.PageID, fmt.Sprintf(`{"version":%d}`, version), stamp); err != nil {
		return nil, err
	}
	return appendAuthorizationAudit(ctx, tx, h.journal, journal.Entry{
		WorkspaceID: k.WorkspaceID, Type: journalArtifactProjectShared, ActorType: journal.ActorUser, ActorID: actor,
		Summary: "Artifact project shared version selected", Payload: map[string]any{"page_id": k.PageID, "version": version},
	})
}

func artifactProjectManifest(m artifacts.VersionManifest) map[string]any {
	names := make([]string, 0, len(m.Files))
	for name := range m.Files {
		names = append(names, name)
	}
	sort.Strings(names)
	files := make([]artifactProjectFile, 0, len(names))
	for _, name := range names {
		f := m.Files[name]
		files = append(files, artifactProjectFile{name, string(f.Content), f.MediaType})
	}
	return map[string]any{"version": m.Version, "entrypoint": m.EntryPoint, "files": files, "created_at": m.CreatedAt, "message": m.Message, "restored_from": m.RestoredFrom}
}

// artifactProjectReader is what artifactProjectView learned about the caller.
type artifactProjectReader struct {
	owner, canWrite, editor, adminRead, guest bool
	private                                   bool
	origin                                    any
	name, slug                                string
}

// artifactProjectView decides which version the caller reads: the owner and an
// administrator any, an editor the latest or the shared one, everyone else the
// shared one. Every
// read of a version's content goes through it. r must carry the request's audit
// scope (ensureDesignAdminAuditRequest); selected 0 is the caller's default.
func (h *PageHandler) artifactProjectView(r *http.Request, k artifacts.VersionKey, selected int64, out *artifactProjectReader) artifacts.VersionViewAuthorize {
	auth := h.artifactProjectAuthority(r, k, false, false)
	return func(ctx context.Context, tx *sql.Tx) (string, artifacts.VersionSelection, error) {
		actor, e := auth(ctx, tx)
		if e != nil {
			return "", artifacts.VersionSelection{}, e
		}
		if u := unattendedRunFrom(ctx); u != nil {
			// A run without a human (#5339) reads the shared version, or the
			// latest when the owner gave its agent a write grant (it must
			// publish against the latest) and, for a routine a person started,
			// that person may edit it too. Never history, never provenance.
			out.owner, out.adminRead, out.origin = false, false, nil
			if e = tx.QueryRowContext(ctx, `SELECT name,slug FROM pages WHERE id=? AND workspace_id=?`, k.PageID, k.WorkspaceID).Scan(&out.name, &out.slug); e != nil {
				return "", artifacts.VersionSelection{}, e
			}
			rec, loadErr := h.loadPageForRead(context.WithValue(ctx, pageAuthReaderKey{}, tx), k.WorkspaceID, "@"+k.PageID)
			if loadErr != nil {
				return "", artifacts.VersionSelection{}, loadErr
			}
			out.private = rec.PrivateAudience
			if out.editor, e = h.unattendedOwnerWriteGrant(context.WithValue(ctx, pageAuthReaderKey{}, tx), u, rec); e != nil {
				return "", artifacts.VersionSelection{}, e
			}
			if out.editor {
				if out.editor, e = h.unattendedStarterMay(context.WithValue(ctx, pageAuthReaderKey{}, tx), u, rec, true); e != nil {
					return "", artifacts.VersionSelection{}, e
				}
			}
			out.canWrite = out.editor && u.Trigger != artifactrun.TriggerWebhook
			if out.editor && selected != 0 {
				var latest int64
				if e = tx.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&latest); e != nil {
					return "", artifacts.VersionSelection{}, e
				}
				if selected != latest {
					return "", artifacts.VersionSelection{}, artifacts.ErrVersionNotFound
				}
			}
			return actor, artifacts.VersionSelection{Version: selected, SharedOnly: !out.editor}, nil
		}
		user := UserFromContext(ctx)
		if user == nil {
			return "", artifacts.VersionSelection{}, errArtifactProjectAccess
		}
		if e = tx.QueryRowContext(ctx, `SELECT owner_user_id=?,name,slug FROM pages WHERE id=? AND workspace_id=?`, user.ID, k.PageID, k.WorkspaceID).Scan(&out.owner, &out.name, &out.slug); e != nil {
			return "", artifacts.VersionSelection{}, e
		}
		// Private provenance uses the same fresh owner check and fenced transaction
		// as the version selection, including the final authorization recheck.
		out.origin = nil
		out.canWrite = false
		out.guest = false
		rec, loadErr := h.loadPageForRead(context.WithValue(ctx, pageAuthReaderKey{}, tx), k.WorkspaceID, "@"+k.PageID)
		if loadErr != nil {
			return "", artifacts.VersionSelection{}, loadErr
		}
		out.private = rec.PrivateAudience
		if sharedOnly, reachErr := h.runReadsSharedOnly(ctx, tx, rec); reachErr != nil {
			return "", artifacts.VersionSelection{}, reachErr
		} else if sharedOnly {
			out.owner, out.editor, out.adminRead = false, false, false
			return actor, artifacts.VersionSelection{Version: selected, SharedOnly: true}, nil
		}
		scopedRun := h.artifactRunModesRun(context.WithValue(ctx, pageAuthReaderKey{}, tx))
		var viewer *pageViewer
		var viewerErr error
		if scopedRun != nil {
			// A flag-on run reads what its human may read as an ordinary
			// member (amendments 2 and 7): never the administrator's history.
			viewer, viewerErr = h.delegableViewer(context.WithValue(ctx, pageAuthReaderKey{}, tx), k.WorkspaceID, user.ID)
		} else {
			viewer, viewerErr = h.loadViewer(context.WithValue(ctx, pageAuthReaderKey{}, tx), k.WorkspaceID, user.ID)
		}
		if viewerErr != nil {
			return "", artifacts.VersionSelection{}, viewerErr
		}
		// A Guest admitted by guestSharedArtifactReader is a reader of the
		// shared pin only, whatever other grant rows name them.
		if _, roleErr := h.liveContentHumanRole(context.WithValue(ctx, pageAuthReaderKey{}, tx), k.WorkspaceID, user.ID); roleErr != nil {
			if !errors.Is(roleErr, sql.ErrNoRows) {
				return "", artifacts.VersionSelection{}, roleErr
			}
			out.guest = true
			return actor, artifacts.VersionSelection{Version: selected, SharedOnly: true}, nil
		}
		out.editor = !out.owner && h.artifactProjectHumanEditor(context.WithValue(ctx, pageAuthReaderKey{}, tx), k, rec, viewer)
		// The administrator read is independent of any grant: an Edit or Read
		// grant can only add rights, never take full-history read away.
		if scopedRun == nil {
			out.adminRead, e = h.artifactAdminReader(context.WithValue(ctx, pageAuthReaderKey{}, tx), k.WorkspaceID, user.ID, out.owner)
			if e != nil {
				return "", artifacts.VersionSelection{}, e
			}
		}
		if out.adminRead {
			// This response carries the whole retained history (and any selected
			// version), which no grant reaches: only the owner's own standing
			// does. Record the administrator read; a role-only admission already
			// recorded it, and the request's single row is re-verified.
			if e = h.recordArtifactAdminRead(ctx, tx, r, k, rec, user.ID); e != nil {
				return "", artifacts.VersionSelection{}, e
			}
		}
		if out.owner || out.editor {
			_, writeErr := h.artifactProjectAuthority(r, k, true, false)(context.WithValue(ctx, artifactAuditProbeKey{}, true), tx)
			if writeErr != nil && !errors.Is(writeErr, errArtifactProjectAccess) {
				return "", artifacts.VersionSelection{}, writeErr
			}
			out.canWrite = writeErr == nil
		}
		if out.owner {
			var chat, agent sql.NullString
			e = tx.QueryRowContext(ctx, `SELECT chat_id,agent_id FROM artifact_project_origins WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&chat, &agent)
			if e == nil && chat.Valid && agent.Valid {
				out.origin = map[string]string{"chat_id": chat.String, "agent_id": agent.String}
			}
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return "", artifacts.VersionSelection{}, e
			}
		}
		if out.editor && !out.adminRead && selected != 0 {
			var latest, shared int64
			if e = tx.QueryRowContext(ctx, `SELECT latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, k.WorkspaceID, k.PageID).Scan(&latest, &shared); e != nil {
				return "", artifacts.VersionSelection{}, e
			}
			if !artifactEditorReads(ctx, selected, latest, shared) {
				return "", artifacts.VersionSelection{}, artifacts.ErrVersionNotFound
			}
		}
		return actor, artifacts.VersionSelection{Version: selected, SharedOnly: !out.owner && !out.editor && !out.adminRead, IncludeHistory: out.owner || out.adminRead}, nil
	}
}

func (h *PageHandler) GetArtifactProject(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	selected, err := artifactVersionQuery(r, "version")
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	r = ensureDesignAdminAuditRequest(r, false)
	var reader artifactProjectReader
	view, err := h.artifactProjectStore(r.Context()).View(r.Context(), k, h.artifactProjectView(r, k, selected, &reader))
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	notifyDesignAdminAudit(r)
	// The View transaction above recorded this read; loading its comments in a
	// second transaction must not stand in for that record.
	commentsReq := r.WithContext(context.WithValue(r.Context(), artifactAuditProbeKey{}, true))
	unattended := unattendedRunFrom(r.Context()) != nil
	comments := []artifactProjectComment{}
	_, asked := r.Context().Value(questionReadKey{}).(questionRead)
	if asked {
		view.Versions, view.Retention = questionVersions(r.Context(), view.Versions), nil
	}
	if !unattended && !reader.guest {
		// A run without a human gets no comment text: other people's free text
		// is not offered to a run nobody is watching (#5339). Neither does a
		// Guest: the discussion and its authors are internal to the workspace.
		comments, err = h.artifactProjectComments(commentsReq, k, view.State.Manifest.Version, asked || !reader.owner && !reader.adminRead)
		if err != nil {
			artifactProjectError(w, err)
			return
		}
	}
	if reader.editor && !reader.adminRead {
		view.State.Quota = artifacts.VersionQuota{Retention: "latest-version-only"}
	}
	kind := ""
	if h.artifactSlidesReadable(r.Context()) {
		if _, err := artifacts.ParseSlidesArtifact(k.PageID, view.State.Manifest.Files); err == nil {
			kind = "slides"
		}
	}
	versions := artifactProjectVersionInfos(view.Versions)
	if reader.guest {
		// Who published a version is internal to the workspace.
		for _, v := range versions {
			delete(v, "actor")
		}
	}
	writeJSON(w, 200, artifactProjectSnapshotResponse{ArtifactKind: kind, Interactive: h.artifactInteractiveFor(r, view.State.Manifest.Files), PageID: k.PageID, Name: reader.name, Slug: reader.slug, Origin: reader.origin, Enabled: true, CanWrite: reader.canWrite, CanShare: reader.owner && reader.canWrite, CanRestore: reader.owner && reader.canWrite, CanSendToAgent: reader.owner && reader.canWrite && reader.origin != nil, CanComment: !unattended && !reader.guest && h.artifactProjectCanComment(r, k, view.State.Manifest.Version), LatestVersion: view.State.LatestVersion, SharedVersion: view.State.SharedVersion, PrivateAudience: reader.private, Manifest: artifactProjectManifest(view.State.Manifest), Versions: versions, AttachedFiles: artifactFileEntries(view.Attached, false), Quota: view.State.Quota, RetentionPreview: view.Retention, Comments: comments})
}

func (h *PageHandler) artifactProjectAttached(ctx context.Context, page string) (bool, error) {
	var found bool
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_version_heads WHERE page_id=? AND content_type='artifact_project')`, page).Scan(&found)
	return found, err
}

// A task begins at the exact version the owner selected. Only this run's own
// successful writes advance its cursor; observing somebody else's new head
// cannot silently expand the original mandate.
func (h *PageHandler) artifactProjectMutationAuthority(r *http.Request, k artifacts.VersionKey, base int64) artifacts.VersionAuthorize {
	authority := h.artifactProjectAuthority(r, k, true, false)
	checked := false
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, err := authority(ctx, tx)
		if err != nil {
			return "", err
		}
		run, _ := r.Context().Value(artifactRunKey{}).(*artifactRunAuthority)
		if run == nil {
			return actor, nil
		}
		var original int64
		var revoked sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT base_version,revoked_at FROM artifact_project_message_intents WHERE run_id=? AND workspace_id=? AND (page_id=? OR page_id IS NULL)`, run.RunID, k.WorkspaceID, k.PageID).Scan(&original, &revoked)
		if errors.Is(err, sql.ErrNoRows) {
			return actor, nil
		}
		if err != nil {
			return "", err
		}
		if revoked.Valid {
			return "", errArtifactProjectAccess
		}
		if checked {
			return actor, nil
		}
		var expected int64
		if err = tx.QueryRowContext(ctx, `SELECT coalesce(max(version),?) FROM artifact_versions WHERE workspace_id=? AND page_id=? AND actor=?`, original, k.WorkspaceID, k.PageID, actor).Scan(&expected); err != nil {
			return "", err
		}
		if base != expected {
			return "", artifacts.ErrVersionConflict
		}
		checked = true
		return actor, nil
	}
}

func (h *PageHandler) artifactProjectReceipt(r *http.Request, k artifacts.VersionKey, receipt artifacts.VersionReceipt) artifactProjectMutationResponse {
	var slug string
	_ = h.db.QueryRowContext(r.Context(), `SELECT slug FROM pages WHERE id=? AND workspace_id=?`, k.PageID, k.WorkspaceID).Scan(&slug)
	return artifactProjectMutationResponse{PageID: k.PageID, Slug: slug, Version: receipt.Version, Actor: receipt.Actor, URL: artifactProjectURL(k.PageID, k.WorkspaceID, 0)}
}
func artifactProjectVersionInfos(infos []artifacts.VersionInfo) []map[string]any {
	out := make([]map[string]any, 0, len(infos))
	for _, v := range infos {
		out = append(out, map[string]any{"version": v.Version, "entrypoint": v.EntryPoint, "message": v.Message, "actor": v.Actor, "created_at": v.CreatedAt, "restored_from": v.RestoredFrom})
	}
	return out
}

// Edit requires a current explicit Page or inherited folder write entitlement;
// workspace management and read visibility alone do not grant private head access.
// artifactAdminReader reports PRD §5's administrator read for a versioned
// artifact: a live, unrestricted workspace OWNER/ADMIN who is not the owner
// (privileged is true for the owner) reads every version, its history and its
// comments, whatever grants it also holds. It is never write, share or
// restore authority.
func (h *PageHandler) artifactAdminReader(ctx context.Context, workspace, user string, privileged bool) (bool, error) {
	if privileged {
		return false, nil
	}
	role, err := h.liveContentHumanRole(ctx, workspace, user)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && workspaceArtifactReader(role), err
}

// artifactEditorReads is the one rule for which versions Edit opens: the
// latest, and for a person also the one shared right now, which every reader
// sees. An agent run gets nothing beyond the latest from its human's Edit,
// except the one version its human's question is about.
func artifactEditorReads(ctx context.Context, version, latest, shared int64) bool {
	if asked, ok := ctx.Value(questionReadKey{}).(questionRead); ok {
		return version == asked.version && (version == latest || shared > 0 && version == shared)
	}
	if version == latest {
		return true
	}
	person := ctx.Value(artifactRunKey{}) == nil && projectAgentFrom(ctx) == nil
	return person && shared > 0 && version == shared
}

// artifactVersionCoveredWithoutAdmin reports whether the caller's own,
// non-administrator standing already serves this exact version: the owner
// any version; an editor (live write grant or folder write) what
// artifactEditorReads says;
// any other non-role reach (crew, read/comment grant, folder read) only the
// shared pin. Private output admits none of those. An administrator read
// outside this coverage is audited (recordArtifactAdminRead).
func (h *PageHandler) artifactVersionCoveredWithoutAdmin(ctx context.Context, k artifacts.VersionKey, rec *pageRecord, user string, owner, editor bool, version, latest, shared int64) (bool, error) {
	if owner {
		return true, nil
	}
	if rec == nil || rec.PrivateAudience {
		return false, nil
	}
	if editor {
		return artifactEditorReads(ctx, version, latest, shared), nil
	}
	roleOnly, err := h.reachedOnlyByAdminRole(ctx, k.WorkspaceID, rec, user)
	if err != nil {
		return false, err
	}
	return !roleOnly && shared > 0 && version == shared, nil
}

// recordArtifactAdminRead writes the request's administrator read audit for a
// versioned artifact inside its fenced transaction. r must carry the request's
// audit scope (ensureDesignAdminAuditRequest), so repeated calls in one
// request re-verify one row.
func (h *PageHandler) recordArtifactAdminRead(ctx context.Context, tx *sql.Tx, r *http.Request, k artifacts.VersionKey, rec *pageRecord, user string) error {
	if pending, _ := r.Context().Value(artifactReadAuditKey{}).(*artifactReadAudit); pending != nil {
		pending.rec, pending.user = rec, user
		return nil
	}
	action := auditActionWorkspaceAdminArtifactRead
	if rec.PrivateAudience {
		action = auditActionPrivateArtifactRead
	}
	return h.recordWorkspaceAdminArtifactAccess(ctx, tx, r, k, user, rec.OwnerUserID, rec.OwnerCrewID, action, "Workspace administrator read an artifact")
}

func (h *PageHandler) artifactProjectHumanEditor(ctx context.Context, k artifacts.VersionKey, rec *pageRecord, viewer *pageViewer) bool {
	if rec == nil || rec.PrivateAudience || viewer == nil {
		return false
	}
	grants, err := h.grantsFor(ctx, k.WorkspaceID, rec, viewer)
	if err != nil {
		return false
	}
	for _, grant := range grants {
		if grant.Level == pageGrantWrite {
			return true
		}
	}
	folder, err := h.folderACLVerdictFor(ctx, rec, viewer)
	return err == nil && folder.write
}

func (h *PageHandler) artifactProjectOwnerAuthority(r *http.Request, k artifacts.VersionKey) artifacts.VersionAuthorize {
	authority := h.artifactProjectAuthority(r, k, true, false)
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, err := authority(ctx, tx)
		if err != nil {
			return "", err
		}
		var owner string
		if err = tx.QueryRowContext(ctx, `SELECT owner_user_id FROM pages WHERE workspace_id=? AND id=?`, k.WorkspaceID, k.PageID).Scan(&owner); err != nil {
			return "", err
		}
		if actor != owner {
			run, _ := r.Context().Value(artifactRunKey{}).(*artifactRunAuthority)
			if run == nil || run.HumanUserID != owner {
				return "", errArtifactProjectAccess
			}
		}
		return actor, nil
	}
}

func (h *PageHandler) artifactProjectOwnerMutationAuthority(r *http.Request, k artifacts.VersionKey, base int64) artifacts.VersionAuthorize {
	owner := h.artifactProjectOwnerAuthority(r, k)
	mutation := h.artifactProjectMutationAuthority(r, k, base)
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		if _, err := owner(ctx, tx); err != nil {
			return "", err
		}
		return mutation(ctx, tx)
	}
}
