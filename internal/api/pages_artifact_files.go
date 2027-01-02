package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/glb"
	"github.com/crewship-ai/crewship/internal/files/authz"
)

// Files attached to artifact versions: photos, PDFs and other binaries copied
// from a crew, or uploaded by a person (pages_artifact_files_upload.go). Copying needs two independent rights, write on the artifact and
// read on the source file. Reading a version never touches the crew.

const maxArtifactFilesChange = 256

// artifactFileInlineTypes are served for display; everything else, HTML and
// SVG included, is a download.
var artifactFileInlineTypes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "application/pdf": true,
}

// artifactFileSourceKey is where a file was copied from. Only the artifact's
// owner and workspace administrators receive it.
type artifactFileSourceKey struct {
	CrewID string `json:"crew_id"`
	Path   string `json:"path"`
}

type artifactFileEntry struct {
	artifacts.AttachedFile
	// Inline: a browser may display the file; otherwise it is a download.
	Inline bool                   `json:"inline"`
	Source *artifactFileSourceKey `json:"source,omitempty"`
}

type artifactFilesResponse struct {
	Version int64                `json:"version"`
	Files   []artifactFileEntry  `json:"files"`
	Diff    *artifacts.FilesDiff `json:"diff,omitempty"`
}

type artifactFilesReceipt struct {
	Version   int64 `json:"version"`
	Added     int   `json:"added"`
	Removed   int   `json:"removed"`
	Unchanged bool  `json:"unchanged"`
	Replayed  bool  `json:"replayed"`
	// Path and Screen say where a file added with show went.
	Path   string `json:"path,omitempty"`
	Screen string `json:"screen,omitempty"`
	// ModelProblem: the file is a 3D model that cannot be drawn, so the App
	// offers it as a file to download; one of the glb.Problem constants.
	ModelProblem string `json:"model_problem,omitempty"`
	// HasClients: somebody outside the workspace can open the App, and sees the
	// change only after the owner approves it. Only in the answer to an upload.
	HasClients bool `json:"has_clients,omitempty"`
}

type artifactFileSource struct {
	CrewID string `json:"crew_id,omitempty"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256,omitempty"`
}

type artifactFileAdd struct {
	Path   string             `json:"path"`
	Source artifactFileSource `json:"source"`
}

type artifactFilesChange struct {
	BaseVersion *int64            `json:"base_version"`
	Add         []artifactFileAdd `json:"add,omitempty"`
	Remove      []string          `json:"remove,omitempty"`
	Message     string            `json:"message,omitempty"`
}

func artifactFileEntries(files []artifacts.AttachedFile, withSource bool) []artifactFileEntry {
	out := make([]artifactFileEntry, 0, len(files))
	for _, f := range files {
		e := artifactFileEntry{AttachedFile: f, Inline: artifactFileInlineTypes[f.MediaType]}
		if withSource && f.SourcePath != "" {
			e.Source = &artifactFileSourceKey{CrewID: f.SourceCrewID, Path: f.SourcePath}
		}
		out = append(out, e)
	}
	return out
}

// artifactVersionQuery reads an optional positive version number; 0 is absent.
func artifactVersionQuery(r *http.Request, name string) (int64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 1 {
		return 0, artifacts.ErrVersionInvalid
	}
	return n, nil
}

// ── Refusals ───────────────────────────────────────────────────────────────

// artifactSourceError refuses one source file. The message goes only to the
// caller who named the path, and nothing here is logged.
type artifactSourceError struct {
	status              int
	code, path, message string
}

func (e *artifactSourceError) Error() string { return e.message }

func artifactSourceMissing(p string) error {
	return &artifactSourceError{http.StatusNotFound, "source_not_found", p, "The source file was not found, or you can't read it. Nothing was saved."}
}

func artifactSourceForbidden(p, why string) error {
	return &artifactSourceError{http.StatusForbidden, "source_forbidden", p, why + " Nothing was saved."}
}

func formatFileSize(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// artifactFilesRefusal answers the refusals particular to attached files.
// showHistory: the caller may learn how much the artifact's whole history
// holds, which reveals versions an editor cannot otherwise see.
func artifactFilesRefusal(w http.ResponseWriter, err error, showHistory bool) bool {
	var source *artifactSourceError
	var limit *artifacts.AttachedFileLimitError
	switch {
	case errors.As(err, &source):
		writeJSON(w, source.status, map[string]any{"error": source.message, "code": source.code, "path": source.path})
	case errors.Is(err, errArtifactFilesDisk):
		writeJSON(w, http.StatusInsufficientStorage, map[string]any{
			"error":               "The server's disk doesn't have enough free space for these files. Nothing was saved and every version is kept. Ask the server administrator to free space, then try again.",
			"code":                "artifact_files_disk",
			"required_free_bytes": int64(artifactFilesDiskReserve) + maxArtifactFilesImportBytes,
		})
	case errors.As(err, &limit):
		body := map[string]any{"code": "artifact_files_limit", "limit": limit.Limit, "allowed": limit.Allowed}
		var text string
		switch limit.Limit {
		case artifacts.LimitFileBytes:
			text = "One file is larger than " + formatFileSize(limit.Allowed) + ", the limit for a single file. Make it smaller."
		case artifacts.LimitChangeBytes:
			text = "One change can add at most " + formatFileSize(limit.Allowed) + ". Add the files in several smaller changes."
		case artifacts.LimitVersionFiles:
			body["used"], body["needed"] = limit.Used, limit.Needed
			text = fmt.Sprintf("A version holds at most %d files. It has %d now and would have %d. Remove files you no longer need, or split the content into more artifacts.", limit.Allowed, limit.Used, limit.Needed)
		case artifacts.LimitVersionBytes:
			body["used"], body["needed"] = limit.Used, limit.Needed
			text = fmt.Sprintf("The files of one version can take at most %s. They take %s now and would take %s. Remove or shrink files, or split the content into more artifacts.", formatFileSize(limit.Allowed), formatFileSize(limit.Used), formatFileSize(limit.Needed))
		default:
			text = "This artifact can store at most " + formatFileSize(limit.Allowed) + " of files across all its versions."
			if showHistory {
				body["used"], body["needed"] = limit.Used, limit.Needed
				text += fmt.Sprintf(" It uses %s and would need %s.", formatFileSize(limit.Used), formatFileSize(limit.Needed))
			}
			text += " Versions are never deleted, so removing files doesn't free this space. Put new files in a new artifact."
		}
		body["error"] = text + " Nothing was saved."
		writeJSON(w, http.StatusRequestEntityTooLarge, body)
	default:
		return false
	}
	return true
}

func (h *PageHandler) artifactFilesError(w http.ResponseWriter, r *http.Request, k artifacts.VersionKey, err error) {
	err = artifactFilesDiskError(err)
	var limit *artifacts.AttachedFileLimitError
	if errors.As(err, &limit) && limit.Limit == artifacts.LimitHistoryBytes {
		var owner string
		user := UserFromContext(r.Context())
		known := h.db.QueryRowContext(r.Context(), `SELECT coalesce(owner_user_id,'') FROM pages WHERE id=? AND workspace_id=?`, k.PageID, k.WorkspaceID).Scan(&owner) == nil
		artifactFilesRefusal(w, err, known && user != nil && user.ID == owner)
		return
	}
	artifactProjectError(w, err)
}

// ── Source files ───────────────────────────────────────────────────────────

// crewFileOpener opens a crew file by its content-route path ("shared/…" or
// "<crew>/…"), through the one reader that every download uses.
type crewFileOpener func(ctx context.Context, crewID, file string) (io.ReadCloser, error)

// openCrewFile asks crewshipd's download funnel for a regular file. The caller
// decided access by path, so plain=1 makes the funnel refuse every link: the
// file read is the file that was decided on. The funnel confines the path to
// the crew, refuses generated configuration by file identity and falls back to
// the container for files only the agent's user can read.
func (h *ProxyHandler) openCrewFile(ctx context.Context, crewID, file string) (io.ReadCloser, error) {
	resp, err := h.ipcGet(ctx, fmt.Sprintf("/crews/%s/files/download?plain=1&path=%s", url.PathEscape(crewID), url.QueryEscape(file)))
	if err != nil {
		return nil, &artifactSourceError{http.StatusServiceUnavailable, "source_unavailable", "", "The crew's files can't be read right now. Nothing was saved; try again shortly."}
	}
	if resp.StatusCode == http.StatusOK {
		return resp.Body, nil
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusForbidden:
		return nil, artifactSourceForbidden("", "This file can't be shared.")
	case http.StatusUnprocessableEntity:
		return nil, &artifactSourceError{http.StatusForbidden, "source_link", "", "Links can't be added. Copy the file itself."}
	case http.StatusRequestEntityTooLarge:
		return nil, &artifacts.AttachedFileLimitError{Limit: artifacts.LimitFileBytes, Allowed: artifacts.MaxAttachedFileBytes}
	case http.StatusNotImplemented:
		return nil, &artifactSourceError{http.StatusConflict, "source_crew_outdated", "", "This crew still runs an older version that can't read this file. Restart the crew, then try again. Nothing was saved."}
	case http.StatusConflict:
		return nil, &artifactSourceError{http.StatusConflict, "source_unavailable", "", "Only the crew's running container can read this file. Start the crew and try again. Nothing was saved."}
	}
	return nil, artifactSourceMissing("")
}

type resolvedArtifactSource struct{ crewID, file string }

// artifactSourceResolver checks the caller's right to source files, reading
// every right from the database: the request's own role may be out of date.
// Use one per pass, because it remembers what it read.
type artifactSourceResolver struct {
	h      *PageHandler
	r      *http.Request
	reader pageAuthQueryer
	crews  map[string]*fileAccess
	agent  string // the run's agent slug, once read
}

// artifactSourceResolver reads through tx when there is one.
func (h *PageHandler) artifactSourceResolver(r *http.Request, tx *sql.Tx) *artifactSourceResolver {
	if tx != nil {
		r = r.WithContext(context.WithValue(r.Context(), pageAuthReaderKey{}, tx))
	}
	return &artifactSourceResolver{h: h, r: r, reader: h.pageAuthReader(r.Context()), crews: map[string]*fileAccess{}}
}

// personAccess is the current standing in a crew of the person who makes the
// request, or for whom the agent runs.
func (s *artifactSourceResolver) personAccess(crewID string) (*fileAccess, error) {
	if access := s.crews[crewID]; access != nil {
		return access, nil
	}
	ctx := s.r.Context()
	user := UserFromContext(ctx)
	if user == nil {
		return nil, errArtifactProjectAccess
	}
	role, err := s.h.liveContentHumanRole(ctx, WorkspaceIDFromContext(ctx), user.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errArtifactProjectAccess
	}
	if err != nil {
		return nil, err
	}
	access, err := loadFileAccessFrom(s.r.WithContext(context.WithValue(ctx, ctxRole, role)), s.h.db, s.reader, crewID)
	if err != nil {
		return nil, err
	}
	s.crews[crewID] = access
	return access, nil
}

// resolve checks one source file. A person needs Read on it. An agent has only
// its own output folder and its crew's shared folder, the crew comes from the
// run and never from the request, and the person it runs for needs Read too.
func (s *artifactSourceResolver) resolve(src artifactFileSource) (resolvedArtifactSource, error) {
	if run, _ := s.r.Context().Value(artifactRunKey{}).(*artifactRunAuthority); run != nil {
		return s.resolveForRun(run, src)
	}
	return s.resolveForPerson(src)
}

func (s *artifactSourceResolver) resolveForPerson(src artifactFileSource) (resolvedArtifactSource, error) {
	none := resolvedArtifactSource{}
	ctx := s.r.Context()
	file, ok := normalizeRequestPath(src.Path)
	if !ok || src.CrewID == "" {
		return none, fmt.Errorf("%w: every source needs crew_id and a path inside the crew", artifacts.ErrVersionInvalid)
	}
	var live bool
	if err := s.reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL)`, src.CrewID, WorkspaceIDFromContext(ctx)).Scan(&live); err != nil {
		return none, err
	}
	if !live {
		return none, artifactSourceMissing(src.Path)
	}
	if !canScope(ctx, "crews:read") {
		return none, artifactSourceForbidden(src.Path, "This token can't read crew files.")
	}
	access, err := s.personAccess(src.CrewID)
	if err != nil {
		return none, err
	}
	if !access.reaches() {
		return none, artifactSourceMissing(src.Path)
	}
	key := contentKey(src.CrewID, file)
	decision, err := access.decide(authz.Read, key, false)
	if err != nil {
		return none, err
	}
	if !decision.Allow {
		if decision.NotFound() || authz.Classify(src.CrewID, key).Kind == authz.Outside {
			return none, artifactSourceMissing(src.Path)
		}
		return none, artifactSourceForbidden(src.Path, decision.Reason)
	}
	return resolvedArtifactSource{crewID: src.CrewID, file: file}, artifactSourcePlace(src.CrewID, key, src.Path)
}

func (s *artifactSourceResolver) resolveForRun(run *artifactRunAuthority, src artifactFileSource) (resolvedArtifactSource, error) {
	none := resolvedArtifactSource{}
	ctx := s.r.Context()
	if unattendedRunFrom(ctx) != nil {
		// Files need the agent's right and its person's. Nobody stands behind
		// this run, so there is no second right to check.
		return none, &artifactSourceError{http.StatusForbidden, "person_required", src.Path, "This run was not started by a person, so it can't add files. Nothing was saved. Ask a person to request it in a chat with you."}
	}
	if s.agent == "" {
		if err := s.reader.QueryRowContext(ctx, `SELECT slug FROM agents WHERE id=? AND crew_id=? AND workspace_id=? AND deleted_at IS NULL`, run.AgentID, run.CrewID, WorkspaceIDFromContext(ctx)).Scan(&s.agent); err != nil || s.agent == "" {
			return none, errArtifactProjectAccess
		}
	}
	refused := artifactSourceForbidden(src.Path, "An agent can add files only from /output/"+s.agent+"/ and /crew/shared/ of its own crew.")
	if src.CrewID != "" && src.CrewID != run.CrewID || path.Clean(src.Path) != src.Path {
		return none, refused
	}
	out := resolvedArtifactSource{crewID: run.CrewID}
	if rest, ok := strings.CutPrefix(src.Path, "/crew/shared/"); ok {
		out.file = "shared/" + rest
	} else if rest, ok := strings.CutPrefix(src.Path, "/output/"+s.agent+"/"); ok {
		out.file = run.CrewID + "/" + s.agent + "/" + rest
	} else {
		return none, refused
	}
	key := contentKey(run.CrewID, out.file)
	if err := artifactSourcePlace(run.CrewID, key, src.Path); err != nil {
		return none, err
	}
	access, err := s.personAccess(run.CrewID)
	if err != nil {
		return none, err
	}
	decision, err := access.decide(authz.Read, key, false)
	if err != nil {
		return none, err
	}
	if !access.reaches() || !decision.Allow {
		return none, &artifactSourceError{http.StatusForbidden, "source_forbidden", src.Path, "You don't have access to this file. Ask a crew manager."}
	}
	return out, nil
}

// artifactSourcePlace refuses the places nothing is attached from, whoever
// asks.
func artifactSourcePlace(crewID, key, asked string) error {
	for _, segment := range strings.Split(key, "/") {
		if strings.EqualFold(segment, ".trash") || strings.EqualFold(segment, ".memory") {
			return artifactSourceForbidden(asked, "Files in the trash or in memory can't be added.")
		}
	}
	switch authz.Classify(crewID, key).Kind {
	case authz.AgentHome, authz.CrewShared, authz.CrewRoot:
		return nil
	case authz.ChatAttachments, authz.Runs:
		return artifactSourceForbidden(asked, "Chat attachments and run records can't be added directly. Copy the file to the crew's shared folder first.")
	}
	return artifactSourceMissing(asked)
}

func (h *PageHandler) resolveArtifactSources(r *http.Request, tx *sql.Tx, add []artifactFileAdd) ([]resolvedArtifactSource, error) {
	resolver := h.artifactSourceResolver(r, tx)
	out := make([]resolvedArtifactSource, len(add))
	for i, f := range add {
		var err error
		if out[i], err = resolver.resolve(f.Source); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// artifactFileMediaType is the server's own answer: the extension's type from
// the attachment allowlist, and for a type browsers display also what the
// bytes say. Anything else is an opaque download.
func artifactFileMediaType(name string, head []byte) string {
	const opaque = "application/octet-stream"
	declared, err := resolveAttachmentType(path.Base(name))
	if err != nil {
		return opaque
	}
	if artifactFileInlineTypes[declared] && http.DetectContentType(head) != declared {
		return opaque
	}
	return declared
}

// stageArtifactFile copies one source. The recorded digest and type describe
// the copied bytes, whatever happens to the source meanwhile.
func (h *PageHandler) stageArtifactFile(ctx context.Context, stage *artifactFileStage, add artifactFileAdd, src resolvedArtifactSource) error {
	named := func(err error) error {
		var refused *artifactSourceError
		if errors.As(err, &refused) {
			refused.path = add.Source.Path
		}
		return err
	}
	body, err := h.crewFiles(ctx, src.crewID, src.file)
	if err != nil {
		return named(err)
	}
	defer body.Close()
	unreadable := &artifactSourceError{http.StatusConflict, "source_unavailable", add.Source.Path, "The source file could not be read to its end. Nothing was saved; try again."}
	head := make([]byte, 512)
	source := &sourceReader{r: body}
	n, _ := io.ReadFull(source, head)
	file := artifacts.AttachedFile{Path: add.Path, MediaType: artifactFileMediaType(add.Path, head[:n]), SourceCrewID: src.crewID, SourcePath: src.file}
	if user := UserFromContext(ctx); user != nil {
		file.SourceUserID = user.ID
	}
	err = stage.add(ctx, file, io.MultiReader(bytes.NewReader(head[:n]), source))
	if source.err != nil && ctx.Err() == nil {
		return unreadable
	}
	if err != nil {
		return err
	}
	if err = checkStagedModel(stage, add.Source.Path); err != nil {
		return err
	}
	if want := add.Source.SHA256; want != "" && stage.files[len(stage.files)-1].SHA256 != want {
		return &artifactSourceError{http.StatusConflict, "source_changed", add.Source.Path, "The source file changed since it was checked. Nothing was saved; read it again."}
	}
	return nil
}

// sourceReader remembers a failure of the source, as opposed to one of the
// copy's own disk. A body cut short of its declared length is one too.
type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && err != io.EOF {
		s.err = err
	}
	return n, err
}

// ── Handlers ───────────────────────────────────────────────────────────────

// artifactFilesAuthority is the mutation authority that also admits a repeat:
// a run whose own save already moved the head past base asks again after a
// lost response. The store then returns that version only when the request is
// identical, and a conflict otherwise.
func (h *PageHandler) artifactFilesAuthority(r *http.Request, k artifacts.VersionKey, base int64) artifacts.VersionAuthorize {
	fresh, repeated := h.artifactProjectMutationAuthority(r, k, base), h.artifactProjectMutationAuthority(r, k, base+1)
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, err := fresh(ctx, tx)
		if errors.Is(err, artifacts.ErrVersionConflict) {
			return repeated(ctx, tx)
		}
		return actor, err
	}
}

// ChangeArtifactFiles adds and removes attached files as one new version.
//
// POST /api/v1/pages/{slug}/artifact/files
func (h *PageHandler) ChangeArtifactFiles(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	// Decide the artifact right first: a caller without it learns nothing
	// about source files.
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactProjectError(w, err)
		return
	}
	if artifactFilesUpload(r) {
		h.uploadArtifactFiles(w, r, k)
		return
	}
	var p artifactFilesChange
	if !decodeArtifactProjectToolJSON(w, r, &p, 1<<20) {
		return
	}
	if p.BaseVersion == nil || *p.BaseVersion < 1 || len(p.Add)+len(p.Remove) == 0 || len(p.Add) > maxArtifactFilesChange || len(p.Remove) > maxArtifactFilesChange {
		artifactProjectError(w, fmt.Errorf("%w: base_version and 1 to %d files to add or remove are required", artifacts.ErrVersionInvalid, maxArtifactFilesChange))
		return
	}
	ctx := r.Context()
	request := artifacts.FilesRequest{BaseVersion: *p.BaseVersion, Remove: p.Remove, Message: p.Message}
	mayWrite := h.artifactFilesAuthority(r, k, request.BaseVersion)
	authority := func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, err := mayWrite(ctx, tx)
		if err != nil || len(p.Add) == 0 {
			return actor, err
		}
		// Copying can take a while. The right to every source is decided again
		// in the transaction that saves, so one lost meanwhile counts.
		_, err = h.resolveArtifactSources(r.WithContext(ctx), tx, p.Add)
		return actor, err
	}
	var receipt artifacts.FilesReceipt
	apply := func(files []artifacts.AttachedFile) (err error) {
		request.Add = files
		receipt, err = h.artifactProjectStore(ctx).ApplyFiles(ctx, k, request, authority)
		return err
	}
	var err error
	if len(p.Add) == 0 {
		err = apply(nil)
	} else {
		err = h.importArtifactFiles(w, r, k, p, apply)
	}
	if errors.Is(err, errArtifactFilesReplied) {
		return
	}
	if err != nil {
		h.artifactFilesError(w, r, k, err)
		return
	}
	writeJSON(w, http.StatusOK, artifactFilesReceipt{Version: receipt.Version, Added: receipt.Added, Removed: receipt.Removed, Unchanged: receipt.Unchanged, Replayed: receipt.Replayed})
}

// errArtifactFilesReplied: the response is already written.
var errArtifactFilesReplied = errors.New("response already written")

// artifactFilesImportTimeout bounds one import: waiting for a place and
// copying. It is shorter than the 120 seconds an agent's call waits, so that
// the agent gets this answer. A test seam.
var artifactFilesImportTimeout = 100 * time.Second

// artifactFilesImportSlots are the imports that copy at the same time. They are
// apart from artifactUploadSlots, so a long copy does not hold up the creation
// of documents or the saving of drafts.
var artifactFilesImportSlots = make(chan struct{}, 2)

func (h *PageHandler) importArtifactFiles(w http.ResponseWriter, r *http.Request, k artifacts.VersionKey, p artifactFilesChange, apply func([]artifacts.AttachedFile) error) error {
	if h.crewFiles == nil || h.storagePath == "" {
		replyCode(w, http.StatusServiceUnavailable, "artifact_files_unavailable", "File storage is not configured on this server.")
		return errArtifactFilesReplied
	}
	sources, err := h.resolveArtifactSources(r, nil, p.Add)
	if err != nil {
		return err
	}
	// Refuse unusable target paths before anything is copied.
	targets := artifacts.FilesRequest{BaseVersion: *p.BaseVersion, Remove: p.Remove}
	for _, f := range p.Add {
		targets.Add = append(targets.Add, artifacts.AttachedFile{Path: f.Path})
	}
	if err = h.artifactProjectStore(r.Context()).CheckFiles(r.Context(), k, targets, artifactAuditProbe(h.artifactProjectAuthority(r, k, true, false))); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), artifactFilesImportTimeout)
	defer cancel()
	// Out of time, as opposed to a caller who left.
	late := func() bool { return r.Context().Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) }
	select {
	case artifactFilesImportSlots <- struct{}{}:
		defer func() { <-artifactFilesImportSlots }()
	case <-ctx.Done():
		if late() {
			return &artifactSourceError{http.StatusGatewayTimeout, "artifact_files_timeout", "", "The server is still copying files for other artifacts, so nothing was saved. Try again in a few minutes."}
		}
		return ctx.Err()
	}
	stage, err := newArtifactFileStage(h.db, h.logger, h.storagePath, k.WorkspaceID)
	if err != nil {
		return err
	}
	defer stage.discard()
	for i, f := range p.Add {
		if err = h.stageArtifactFile(ctx, stage, f, sources[i]); err != nil {
			if late() {
				return &artifactSourceError{http.StatusGatewayTimeout, "artifact_files_timeout", f.Source.Path, "Copying the files took too long, so nothing was saved. Try again with fewer files at once."}
			}
			return err
		}
	}
	return stage.publish(r.Context(), apply)
}

// artifactFilesReadStore reads without the writer fence for a person. A run's
// authority records its reads, so it keeps the fence.
func (h *PageHandler) artifactFilesReadStore(r *http.Request) *artifacts.VersionStore {
	store := h.artifactProjectStore(r.Context())
	if r.Context().Value(artifactRunKey{}) != nil {
		return store
	}
	return store.SnapshotReads()
}

// ListArtifactFiles lists the files of the version the caller may read.
//
// GET /api/v1/pages/{slug}/artifact/files[?version=N][&since=M]
func (h *PageHandler) ListArtifactFiles(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	version, err := artifactVersionQuery(r, "version")
	since, sinceErr := artifactVersionQuery(r, "since")
	if err = errors.Join(err, sinceErr); err != nil {
		artifactProjectError(w, err)
		return
	}
	r, audit := withArtifactReadAudit(ensureDesignAdminAuditRequest(r, false))
	var reader artifactProjectReader
	view, err := h.artifactFilesReadStore(r).ViewFiles(r.Context(), k, since, h.artifactProjectView(r, k, version, &reader))
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	if err = audit.commit(h, r, k, view.Version); err != nil {
		artifactProjectError(w, err)
		return
	}
	// A run reads as its human but is not that human: no source paths.
	person := r.Context().Value(artifactRunKey{}) == nil
	writeJSON(w, http.StatusOK, artifactFilesResponse{Version: view.Version, Files: artifactFileEntries(view.Files, person && (reader.owner || reader.adminRead)), Diff: view.Diff})
}

// GetArtifactFile serves one file of the version the caller may read. The
// digest is looked up in that version only, and access is decided on every
// request, a revalidation included.
//
// GET /api/v1/pages/{slug}/artifact/files/{sha256}[?version=N]
func (h *PageHandler) GetArtifactFile(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactProjectStart(w, r)
	if !ok {
		return
	}
	version, err := artifactVersionQuery(r, "version")
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	r, audit := withArtifactReadAudit(ensureDesignAdminAuditRequest(r, false))
	var reader artifactProjectReader
	file, served, err := h.artifactFilesReadStore(r).ViewFile(r.Context(), k, r.PathValue("sha256"), h.artifactProjectView(r, k, version, &reader))
	if err != nil {
		artifactProjectError(w, err)
		return
	}
	if err = audit.commit(h, r, k, served); err != nil {
		artifactProjectError(w, err)
		return
	}
	h.serveArtifactFile(w, r, k, file, cacheChecked)
}

// How a browser may keep a file: that of a member asks again before every use.
// A client can sit at a borrowed computer and lose access at any time, so
// nothing of theirs stays there.
const (
	cacheChecked = "private, no-cache"
	cacheNothing = "private, no-store"
)

// serveArtifactFile sends an attached file the caller may read. Every way to
// an attached file answers through it, so all have the same types and headers.
func (h *PageHandler) serveArtifactFile(w http.ResponseWriter, r *http.Request, k artifacts.VersionKey, file artifacts.AttachedFile, cache string) {
	blob, err := openArtifactFileBlob(h.storagePath, k.WorkspaceID, file)
	if err != nil {
		if h.logger != nil {
			h.logger.Error("artifact file missing from storage", "page_id", k.PageID, "sha256", file.SHA256, "error", err)
		}
		if errors.Is(err, fs.ErrNotExist) {
			// Usually a restore from a backup that did not hold the file.
			replyCode(w, http.StatusNotFound, "artifact_file_missing", "This file is missing from the server's storage. Attach it again, or ask the server administrator to restore it from a backup.")
			return
		}
		replyCode(w, http.StatusInternalServerError, "artifact_file_damaged", "This file is damaged in the server's storage. Ask the server administrator to restore it from a backup.")
		return
	}
	defer blob.Close()
	contentType, disposition := "application/octet-stream", "attachment"
	if artifactFileInlineTypes[file.MediaType] {
		contentType, disposition = file.MediaType, "inline"
	} else if file.MediaType == glb.MediaType {
		// Only an App draws it, from bytes it reads; a browser downloads it.
		contentType = glb.MediaType
	}
	header := w.Header()
	header.Set("Content-Type", contentType)
	header.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": path.Base(file.Path)}))
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	header.Set("Cache-Control", cache)
	header.Set("ETag", `"`+file.SHA256+`"`)
	http.ServeContent(w, r, "", time.Time{}, blob)
}

func openArtifactFileBlob(root, workspaceID string, file artifacts.AttachedFile) (*os.File, error) {
	if root == "" {
		return nil, errors.New("file storage is not configured")
	}
	name, err := attachmentBlobPath(root, workspaceID, file.SHA256)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Size() != file.Size) {
		err = fmt.Errorf("stored size %d, recorded %d", info.Size(), file.Size)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
