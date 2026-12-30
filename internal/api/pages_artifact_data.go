package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	stdmaps "maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/featureflags"
)

func (h *PageHandler) artifactDataEnabled(ctx context.Context) bool {
	if !h.artifactProjectEnabled(ctx) {
		return false
	}
	if os.Getenv("CREWSHIP_ARTIFACT_DASHBOARD_DATA_ENABLED") == "true" {
		return true
	}
	enabled, err := featureflags.IsEnabledWith(ctx, h.pageAuthReader(ctx), WorkspaceIDFromContext(ctx), "artifact_dashboard_data")
	return err == nil && enabled
}

type artifactDataSelection struct {
	owner        bool
	editor       bool
	editorLatest bool
	collections  []string
}

func (h *PageHandler) artifactDataAuthority(r *http.Request, k artifacts.VersionKey, collection string, version int64, write bool) (artifacts.VersionAuthorize, *artifactDataSelection) {
	r = ensureDesignAdminAuditRequest(r, write)
	authority := h.artifactProjectAuthority(r, k, write, false)
	if write {
		// Edit = write (#4732): data writes use the same authority as publishing
		// source, so the owner, the owner's consented run, and a human holding a
		// current Edit share (artifactProjectHumanEditor) may write. Read and
		// Comment shares stay read-only. The version check below pins every write
		// to the latest head, never to the reader pin.
		authority = h.artifactProjectMutationAuthority(r, k, version)
	}
	selected := &artifactDataSelection{}
	checked := false
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		if !h.artifactDataEnabled(ctx) {
			return "", artifacts.ErrDisabled
		}
		actor, err := authority(ctx, tx)
		if err != nil {
			return "", err
		}
		var owner string
		var latest, shared int64
		if err := tx.QueryRowContext(ctx, `SELECT p.owner_user_id,h.latest_version,h.shared_version FROM pages p JOIN artifact_version_heads h ON h.workspace_id=p.workspace_id AND h.page_id=p.id WHERE p.workspace_id=? AND p.id=?`, k.WorkspaceID, k.PageID).Scan(&owner, &latest, &shared); err != nil {
			return "", err
		}
		user := UserFromContext(ctx)
		isOwner := user != nil && user.ID == owner
		run, _ := ctx.Value(artifactRunKey{}).(*artifactRunAuthority)
		if run != nil {
			isOwner = run.HumanUserID == owner
		}
		if run != nil && isOwner {
			rec, e := h.loadPageForRead(ctx, k.WorkspaceID, "@"+k.PageID)
			if e != nil {
				return "", e
			}
			sharedOnly, e := h.runReadsSharedOnly(ctx, tx, rec)
			if e != nil {
				return "", e
			}
			isOwner = !sharedOnly
		}
		isEditor := false
		var rec *pageRecord
		// A run answering a question reads the asked version with the person's
		// own Edit; any other run reads the shared version only.
		_, asked := ctx.Value(questionReadKey{}).(questionRead)
		if user != nil && !isOwner && (run == nil || asked) {
			var e error
			rec, e = h.loadPageForRead(ctx, k.WorkspaceID, "@"+k.PageID)
			if e != nil {
				return "", e
			}
			loadViewer := h.loadViewer
			if run != nil {
				loadViewer = h.delegableViewer
			}
			viewer, e := loadViewer(ctx, k.WorkspaceID, user.ID)
			if e != nil {
				return "", e
			}
			isEditor = h.artifactProjectHumanEditor(ctx, k, rec, viewer)
		}
		// PRD §5: the administrator read (audited by the authority above) may
		// select any retained version, like the owner. Writes never take it.
		// Independent of grants: an Edit or Read grant never narrows it.
		isAdmin := false
		if !write && run == nil && rec != nil {
			if isAdmin, err = h.artifactAdminReader(ctx, k.WorkspaceID, user.ID, false); err != nil {
				return "", err
			}
		}
		if isAdmin {
			covered, e := h.artifactVersionCoveredWithoutAdmin(ctx, k, rec, user.ID, false, isEditor, version, latest, shared)
			if e != nil {
				return "", e
			}
			if !covered {
				if e = h.recordArtifactAdminRead(ctx, tx, r, k, rec, user.ID); e != nil {
					return "", e
				}
			}
		}
		if write && latest != version || !isOwner && !isAdmin && ((!isEditor && shared != version) || (isEditor && !artifactEditorReads(ctx, version, latest, shared))) {
			return "", artifacts.ErrVersionConflict
		}
		collections, err := artifacts.DashboardCollectionsTx(ctx, tx, k, version)
		if err != nil {
			return "", err
		}
		if collection != "" && !slices.Contains(collections, collection) {
			return "", artifacts.ErrVersionNotFound
		}
		if checked && (selected.owner != isOwner || selected.editor != isEditor || selected.editorLatest != (isEditor && latest == version) || !slices.Equal(selected.collections, collections)) {
			return "", artifacts.ErrVersionAuthority
		}
		selected.owner = isOwner
		selected.editor = isEditor
		selected.editorLatest = isEditor && latest == version
		selected.collections = collections
		checked = true
		return actor, nil
	}, selected
}

func (h *PageHandler) artifactDataStart(w http.ResponseWriter, r *http.Request) (artifacts.VersionKey, bool) {
	artifactCommentHeaders(w)
	if !h.artifactDataEnabled(r.Context()) {
		replyError(w, 404, "dashboard data is disabled")
		return artifacts.VersionKey{}, false
	}
	return h.artifactProjectStart(w, r)
}
func artifactDataError(w http.ResponseWriter, err error) {
	if artifactStorageRefusal(w, err) {
		return
	}
	switch {
	case errors.Is(err, artifacts.ErrDataConflict):
		writeJSON(w, 409, map[string]string{"error": "A document changed. Read its version before retrying; nothing was overwritten.", "code": "artifact_data_conflict"})
	case errors.Is(err, artifacts.ErrDataQuota):
		writeJSON(w, 413, map[string]string{"error": "Dataset limit exceeded. Existing data was retained.", "code": "artifact_data_quota"})
	case errors.Is(err, artifacts.ErrDataInvalid):
		replyError(w, 400, "invalid bounded dashboard data request")
	default:
		artifactProjectError(w, err)
	}
}

type artifactDataDocumentResponse struct {
	ID          string          `json:"id"`
	Version     int64           `json:"version"`
	Value       json.RawMessage `json:"value"`
	UpdatedAt   string          `json:"updated_at"`
	SourceLabel string          `json:"source_label"`
	SourceKind  string          `json:"source_kind"`
	artifactEntryPhotos
	// Author is present only in a read, for a row that says so itself.
	Author *artifactDataAuthor `json:"author,omitempty"`
}

// artifactDataAuthor is who wrote a row last, for a form that told its sender
// that the name is shown.
type artifactDataAuthor struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type artifactDataCollectionsResponse struct {
	CodeVersion int64                      `json:"code_version"`
	Collections []artifacts.DataCollection `json:"collections"`
}

type artifactDataResponse struct {
	Collection  string                         `json:"collection"`
	CodeVersion int64                          `json:"code_version"`
	Documents   []artifactDataDocumentResponse `json:"documents"`
	// CanShowPhotos: the caller decides when clients see photos of these rows.
	CanShowPhotos bool `json:"can_show_photos,omitempty"`
	// HasClients: somebody outside the workspace can open the App. Only for
	// those who may change it.
	HasClients bool `json:"has_clients,omitempty"`
	// WaitingSet: the rows are the data of a chart that waits for the owner as a
	// whole. Only the owner reads this.
	WaitingSet *artifactWaitingSet `json:"waiting_set,omitempty"`
}

type artifactWaitingSet struct {
	Digest       string `json:"digest"`
	Waiting      int    `json:"waiting"`
	Hidden       bool   `json:"hidden"`
	EarlierShown bool   `json:"earlier_shown"`
	Refresh      string `json:"refresh,omitempty"`
}

// artifactDataBatchResponse adds the collection's data generation after the
// batch; a producer names it when it finishes a run as succeeded.
type artifactDataBatchResponse struct {
	artifactDataResponse
	Generation int64 `json:"generation"`
}

// This projection is identical for owners and shared readers. Raw provenance
// includes private account, agent and run identifiers and never enters the wire.
func projectArtifactData(r *http.Request, collection string, version int64, documents []artifacts.DataDocument) artifactDataResponse {
	out := artifactDataResponse{Collection: collection, CodeVersion: version, Documents: []artifactDataDocumentResponse{}}
	user := UserFromContext(r.Context())
	for _, doc := range documents {
		label, kind := "Contributor", "human"
		if strings.HasPrefix(doc.UpdatedBy, "agent:") {
			label, kind = "Agent", "agent"
		} else if doc.UpdatedBy == "erased" || doc.UpdatedBy == "" {
			label, kind = "Former contributor", "unknown"
		} else if user != nil && (doc.UpdatedBy == user.ID || doc.UpdatedBy == "user:"+user.ID) {
			label = "You"
		}
		out.Documents = append(out.Documents, artifactDataDocumentResponse{doc.ID, doc.Version, doc.Value, doc.UpdatedAt, label, kind, projectEntryPhotos(doc), nil})
	}
	return out
}

// dataClients says whether the App has a client. Without one nothing in an
// answer speaks of what clients see; what waits goes on waiting.
func (h *PageHandler) dataClients(ctx context.Context, k artifacts.VersionKey, out []artifactDataDocumentResponse) (bool, error) {
	n, err := h.liveClientLinks(context.WithValue(ctx, ctxWorkspaceID, k.WorkspaceID), h.pageAuthReader(ctx), k.PageID)
	for i := range out {
		if n == 0 {
			out[i].PhotosShown, out[i].OlderWaiting, out[i].EarlierShown = nil, false, false
		}
	}
	return n > 0, err
}

// addArtifactDataAuthors names the author of each row that shows one. The name
// comes from the writer the server recorded, never from the row, so it cannot
// be made up; whoever changes the row later becomes its author.
func (h *PageHandler) addArtifactDataAuthors(ctx context.Context, documents []artifacts.DataDocument, out []artifactDataDocumentResponse) error {
	people := map[string][]int{}
	for i, doc := range documents {
		if !bytes.Contains(doc.Value, []byte(appkit.FormShowAuthor)) {
			continue
		}
		var row map[string]any
		if json.Unmarshal(doc.Value, &row) != nil || row[appkit.FormShowAuthor] != true {
			continue
		}
		switch by := strings.TrimPrefix(doc.UpdatedBy, "user:"); {
		case strings.HasPrefix(by, "agent:"):
			out[i].Author = &artifactDataAuthor{Kind: "agent"}
		case by != "" && by != "erased":
			people[by] = append(people[by], i)
		}
	}
	if len(people) == 0 {
		return nil
	}
	ids, err := json.Marshal(slices.Collect(stdmaps.Keys(people)))
	if err != nil {
		return err
	}
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `SELECT id,COALESCE(full_name,'') FROM users WHERE id IN (SELECT value FROM json_each(?))`, string(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		if name = documentPersonName(name); name == "" {
			continue
		}
		for _, i := range people[id] {
			out[i].Author = &artifactDataAuthor{Name: name, Kind: "member"}
		}
	}
	return rows.Err()
}

func writeArtifactData(w http.ResponseWriter, value any) {
	body, err := artifacts.MarshalDataJSON(value)
	if err != nil {
		replyError(w, 500, "cannot encode dataset response")
		return
	}
	if len(body) > artifacts.MaxDataResponseBytes {
		artifactDataError(w, artifacts.ErrDataQuota)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(200)
	_, _ = w.Write(body)
}
func dataCodeVersion(w http.ResponseWriter, r *http.Request) (int64, bool) {
	version, err := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64)
	if err != nil || version < 1 || version > artifacts.MaxDataVersion {
		artifactDataError(w, artifacts.ErrDataInvalid)
		return 0, false
	}
	return version, true
}
func (h *PageHandler) GetArtifactData(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	r = ensureDesignAdminAuditRequest(r, false)
	if err := h.artifactProjectCheck(r, k, false); err != nil {
		artifactDataError(w, err)
		return
	}
	version, ok := dataCodeVersion(w, r)
	if !ok {
		return
	}
	collection := r.PathValue("collection")
	auth, selection := h.artifactDataAuthority(r, k, collection, version, false)
	var set *artifacts.WaitingSet
	opts := artifacts.DataOptionsFromEnv()
	opts.ReadSet, opts.ReadWaiting = &set, h.noteWaitingRead
	documents, err := artifacts.NewDataStore(h.db, opts).Read(r.Context(), k, collection, auth)
	if err != nil {
		artifactDataError(w, err)
		return
	}
	notifyDesignAdminAudit(r)
	out := projectArtifactData(r, collection, version, documents)
	clients, err := h.dataClients(r.Context(), k, out.Documents)
	if err != nil {
		artifactDataError(w, err)
		return
	}
	out.CanShowPhotos = clients && selection.owner && artifactPersonSignedIn(r)
	out.HasClients = clients && (selection.owner || selection.editor)
	for i := range out.Documents {
		out.Documents[i].OlderWaiting = out.Documents[i].OlderWaiting && out.CanShowPhotos
	}
	if set != nil && out.CanShowPhotos {
		for i, d := range documents {
			out.Documents[i].KeptHidden = d.KeptHidden
		}
		out.WaitingSet = &artifactWaitingSet{set.Digest, set.Waiting, set.Hidden, set.Earlier, set.Refresh}
	}
	if err := h.addArtifactDataAuthors(r.Context(), documents, out.Documents); err != nil {
		artifactDataError(w, err)
		return
	}
	writeArtifactData(w, out)
}
func (h *PageHandler) ListArtifactData(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	r = ensureDesignAdminAuditRequest(r, false)
	if err := h.artifactProjectCheck(r, k, false); err != nil {
		artifactDataError(w, err)
		return
	}
	version, ok := dataCodeVersion(w, r)
	if !ok {
		return
	}
	auth, selection := h.artifactDataAuthority(r, k, "", version, false)
	collections, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).Collections(r.Context(), k, auth)
	if err != nil {
		artifactDataError(w, err)
		return
	}
	visible := []artifacts.DataCollection{}
	for _, collection := range collections {
		if slices.Contains(selection.collections, collection.Name) {
			visible = append(visible, collection)
		}
	}
	notifyDesignAdminAudit(r)
	writeArtifactData(w, artifactDataCollectionsResponse{CodeVersion: version, Collections: visible})
}
func (h *PageHandler) BatchArtifactData(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactDataError(w, err)
		return
	}
	bound, cleanup, e := artifactStorageUpload(w, r, h.artifactProjectStore(r.Context()), k, artifacts.MaxDataBatchBytes, artifactAuditProbe(h.artifactProjectAuthority(r, k, true, false)))
	if e != nil {
		artifactDataError(w, e)
		return
	}
	defer cleanup()
	r = bound
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, artifacts.MaxDataBatchBytes))
	if err != nil {
		artifactDataError(w, artifacts.ErrDataQuota)
		return
	}
	body, err := artifacts.DecodeDataBatch(raw)
	if err != nil {
		artifactDataError(w, err)
		return
	}
	collection := r.PathValue("collection")
	auth, _ := h.artifactDataAuthority(r, k, collection, body.BaseVersion, true)
	var notes auditNotes
	documents, generation, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true, SignedIn: artifactPersonSignedIn(r), Waits: h.agentRowsWait(r, k), HeldBack: h.entryHeldBack(k, &notes)}).BatchGeneration(r.Context(), k, collection, body.Documents, body.RunID, body.BaseVersion, auth)
	if err != nil {
		if errors.Is(err, artifacts.ErrDataRunNotFound) || errors.Is(err, artifacts.ErrDataRunGeneration) || errors.Is(err, artifacts.ErrDataRunCodeVersion) {
			artifactDataRunError(w, r, err)
		} else {
			artifactDataError(w, err)
		}
		return
	}
	notes.announce()
	out := projectArtifactData(r, collection, body.BaseVersion, documents)
	if _, err := h.dataClients(r.Context(), k, out.Documents); err != nil {
		h.logger.Warn("read clients of an App after a write", "error", err)
	}
	writeArtifactData(w, artifactDataBatchResponse{out, generation})
}
