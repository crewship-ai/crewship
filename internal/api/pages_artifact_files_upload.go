package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/glb"
	"github.com/crewship-ai/crewship/internal/photo"
)

// A person attaches files from their own device to a new version: a new price
// offer in the place of the old one, for example. The body is a form whose
// first part, `change`, is the same JSON as a copy from a crew, without
// sources, and whose `file` parts follow in the order of `add`. With `show` one
// new file also gets its place in the App (pages_artifact_files_show.go).

// artifactFilesFormOverhead is the JSON part and the headers of the parts.
const artifactFilesFormOverhead int64 = 2 << 20

// artifactFilesUpload: this request carries bytes, so it may be larger and
// slower than the ordinary API body.
func artifactFilesUpload(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/v1/pages/")
	if !ok {
		return false
	}
	slug, ok := strings.CutSuffix(rest, "/artifact/files")
	return ok && slug != "" && !strings.Contains(slug, "/") && multipartRequest(r)
}

func multipartRequest(r *http.Request) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && media == "multipart/form-data"
}

// artifactPerson: a person makes this request, not an agent, a run or a service.
func artifactPerson(r *http.Request) bool {
	ctx := r.Context()
	agent, _ := pageGrantCallerIsAgent(r)
	return !agent && projectAgentFrom(ctx) == nil && ctx.Value(artifactRunKey{}) == nil && unattendedRunFrom(ctx) == nil && InternalTokenWorkspaceFromContext(ctx) == ""
}

// uploadArtifactFiles answers a request of artifactFilesUpload. The caller's
// right to change the artifact is already decided.
func (h *PageHandler) uploadArtifactFiles(w http.ResponseWriter, r *http.Request, k artifacts.VersionKey) {
	reply, err := h.receiveArtifactFiles(w, r, k)
	if err != nil {
		// Take the rest of a body within the limit, or the connection closes
		// under a browser that is still sending and it never sees the reason.
		if !isBodyTooLarge(err) && r.Context().Err() == nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		if isBodyTooLarge(err) {
			err = &artifacts.AttachedFileLimitError{Limit: artifacts.LimitChangeBytes, Allowed: maxArtifactFilesImportBytes}
		}
		if errors.As(err, new(*photo.Error)) {
			entryPhotosError(w, err)
			return
		}
		h.artifactFilesError(w, r, k, err)
		return
	}
	// Who may change the App may know that it has a client.
	if clients, err := h.liveClientLinks(r.Context(), h.db, k.PageID); err != nil {
		h.logger.Warn("read clients after an upload", "page_id", k.PageID, "error", err)
	} else {
		reply.HasClients = clients > 0
	}
	writeJSON(w, http.StatusOK, reply)
}

func (h *PageHandler) receiveArtifactFiles(w http.ResponseWriter, r *http.Request, k artifacts.VersionKey) (reply artifactFilesReceipt, err error) {
	r.Body = uploadBody(w, http.MaxBytesReader(w, r.Body, maxArtifactFilesImportBytes+artifactFilesFormOverhead))
	if !artifactPerson(r) {
		return reply, &artifactSourceError{http.StatusForbidden, "person_required", "", "Only a person uploads files. An agent adds them by their path. Nothing was saved."}
	}
	if h.storagePath == "" {
		return reply, &artifactSourceError{http.StatusServiceUnavailable, "artifact_files_unavailable", "", "File storage is not configured on this server."}
	}
	form, err := r.MultipartReader()
	if err != nil {
		return reply, uploadFormError(err)
	}
	p, err := readUploadChange(form)
	if err != nil {
		return reply, err
	}
	ctx := r.Context()
	request := artifacts.FilesRequest{BaseVersion: *p.BaseVersion, Remove: p.Remove, Message: p.Message}
	mayWrite := artifactAuditProbe(h.artifactProjectAuthority(r, k, true, false))
	// Refuse an old version, unusable paths and a full App before the files arrive.
	var shown *artifactShownFile
	if p.Show != nil {
		if shown, err = h.artifactShownFile(ctx, k, request.BaseVersion, p.Add[0].Path, *p.Show, mayWrite); err != nil {
			return reply, err
		}
		p.Add[0].Path = shown.path
	}
	targets := request
	for _, f := range p.Add {
		targets.Add = append(targets.Add, artifacts.AttachedFile{Path: f.Path})
	}
	if err = h.artifactProjectStore(ctx).CheckFiles(ctx, k, targets, mayWrite); err != nil {
		return reply, err
	}
	stage, err := newArtifactFileStage(h.db, h.logger, h.storagePath, k.WorkspaceID)
	if err != nil {
		return reply, err
	}
	defer stage.discard()
	for _, f := range p.Add {
		part, err := nextUploadPart(form, "file")
		if err != nil {
			return reply, err
		}
		if err = stageUploadedFile(ctx, stage, f.Path, shown != nil, part); err != nil {
			return reply, err
		}
	}
	if _, err = form.NextPart(); err != io.EOF {
		if err == nil {
			err = errors.New("more files than names")
		}
		return reply, uploadFormError(err)
	}
	if shown != nil {
		if reply.ModelProblem, err = shown.arrived(stage); err != nil {
			return reply, err
		}
		if request.Source, err = shown.place(); err != nil {
			return reply, err
		}
		stage.files[0].Path = shown.path
		reply.Path, reply.Screen = shown.path, shown.screen
	}
	// Sending can take minutes. The right to write is decided again in the
	// transaction that saves.
	authority := h.artifactFilesAuthority(r, k, request.BaseVersion)
	err = stage.publish(ctx, func(files []artifacts.AttachedFile) error {
		request.Add = files
		receipt, err := h.artifactProjectStore(ctx).ApplyFiles(ctx, k, request, authority)
		reply.Version, reply.Added, reply.Removed, reply.Unchanged, reply.Replayed = receipt.Version, receipt.Added, receipt.Removed, receipt.Unchanged, receipt.Replayed
		return err
	})
	return reply, err
}

func readUploadChange(form *multipart.Reader) (p artifactFilesUploadChange, err error) {
	part, err := nextUploadPart(form, "change")
	if err != nil {
		return p, err
	}
	raw, err := io.ReadAll(io.LimitReader(part, 1<<20+1))
	if err != nil {
		return p, uploadFormError(err)
	}
	invalid := fmt.Errorf("%w: change needs base_version and 1 to %d files in add, each with a path and no source", artifacts.ErrVersionInvalid, maxArtifactFilesChange)
	if len(raw) > 1<<20 || !json.Valid(raw) || decodeArtifactProjectJSONBytes(raw, &p) != nil {
		return p, invalid
	}
	if p.BaseVersion == nil || *p.BaseVersion < 1 || len(p.Add) == 0 || len(p.Add) > maxArtifactFilesChange || len(p.Remove) > maxArtifactFilesChange {
		return p, invalid
	}
	for _, f := range p.Add {
		if f.Source != (artifactFileSource{}) {
			return p, invalid
		}
	}
	if p.Show != nil && (len(p.Add) != 1 || len(p.Remove) != 0) {
		return p, fmt.Errorf("%w: show goes with exactly one file in add and none in remove", artifacts.ErrVersionInvalid)
	}
	return p, nil
}

func nextUploadPart(form *multipart.Reader, name string) (*multipart.Part, error) {
	part, err := form.NextPart()
	if err != nil {
		return nil, uploadFormError(err)
	}
	if part.FormName() != name {
		return nil, uploadFormError(fmt.Errorf("the part is not %s", name))
	}
	return part, nil
}

// uploadFormError is a form that is not what was agreed, most often because
// the connection ended. A body over the limit keeps its own error.
func uploadFormError(err error) error {
	if isBodyTooLarge(err) {
		return err
	}
	return &artifactSourceError{http.StatusBadRequest, "upload_incomplete", "", "The files did not arrive whole. Nothing was saved; send them again."}
}

// stageUploadedFile stores one file under name, which decides what it must be:
// readers were promised a PDF, so nothing else takes its place. With named the
// server names the file by what it is, and name is only what it was called.
func stageUploadedFile(ctx context.Context, stage *artifactFileStage, name string, named bool, body io.Reader) error {
	refuse := func(code, message string) error {
		return &artifactSourceError{http.StatusUnprocessableEntity, code, name, message + " Nothing was saved."}
	}
	head := make([]byte, 512)
	source := &sourceReader{r: body}
	n, _ := io.ReadFull(source, head)
	head = head[:n]
	if source.err != nil {
		return uploadFormError(source.err)
	}
	if n == 0 {
		return refuse("file_type", "This file is empty.")
	}
	file := artifacts.AttachedFile{Path: name}
	if user := UserFromContext(ctx); user != nil {
		file.SourceUserID = user.ID
	}
	if uploadedPicture(name, head) {
		switch strings.ToLower(path.Ext(name)) {
		case ".jpg", ".jpeg", ".png", ".gif", ".webp":
		default:
			if !named {
				return refuse("file_type", "This file is a picture. It can only have a name that ends in .jpg, .jpeg, .png, .gif or .webp.")
			}
		}
		return stageUploadedPicture(ctx, stage, file, bytes.HasPrefix(head, []byte("GIF8")), head, source)
	}
	if strings.EqualFold(path.Ext(name), ".pdf") && !bytes.HasPrefix(head, []byte("%PDF-")) {
		return refuse("file_type", "This file is not a PDF.")
	}
	file.MediaType = artifactFileMediaType(name, head)
	err := stage.add(ctx, file, io.MultiReader(bytes.NewReader(head), source))
	if source.err != nil && ctx.Err() == nil {
		return uploadFormError(source.err)
	}
	if err != nil {
		return err
	}
	if named {
		return nil // artifactShownFile.arrived checks it
	}
	return checkStagedModel(stage, name)
}

// stageUploadedPicture keeps a cleaned copy of a picture and never what was
// sent: a photo can hold the place where it was taken. A GIF is not drawn anew,
// so it is kept only when nothing is hidden in it.
func stageUploadedPicture(ctx context.Context, stage *artifactFileStage, file artifacts.AttachedFile, gif bool, head []byte, source *sourceReader) error {
	refused := func(err error) error {
		var bad *photo.Error
		if errors.As(err, &bad) {
			return &artifactSourceError{http.StatusUnprocessableEntity, bad.Code, file.Path, bad.Message + " Nothing was saved."}
		}
		return err
	}
	// To disk at the pace of the sender; only then it takes its turn.
	spool, size, err := spoolUpload(io.LimitReader(io.MultiReader(bytes.NewReader(head), source), photo.MaxBytes+1))
	if err != nil {
		if source.err != nil && ctx.Err() == nil {
			return uploadFormError(source.err)
		}
		return artifactFilesDiskError(err)
	}
	defer closeUploadSpool(spool)
	if size > photo.MaxBytes {
		return refused(&photo.Error{Code: photo.CodeSize, Message: fmt.Sprintf("This photo is larger than %d MB. Save a smaller copy.", photo.MaxBytes>>20)})
	}
	place, err := photo.Begin()
	if err != nil {
		return err
	}
	defer place.End()
	if gif {
		raw, err := io.ReadAll(spool)
		if err != nil {
			return err
		}
		found, blocked := photo.Location(ctx, raw)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if found {
			return refused(blocked)
		}
		file.MediaType = "image/gif"
		return stage.add(ctx, file, bytes.NewReader(raw))
	}
	cleaned, err := place.Clean(ctx, spool)
	if err != nil {
		return refused(err)
	}
	file.MediaType = cleaned.Large.MediaType
	return stage.add(ctx, file, bytes.NewReader(cleaned.Large.Data))
}

// uploadedPicture: a picture by its name or by its content.
func uploadedPicture(name string, head []byte) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".heic", ".heif", ".avif", ".tif", ".tiff", ".bmp":
		return true
	}
	if strings.HasPrefix(http.DetectContentType(head), "image/") || bytes.HasPrefix(head, []byte("II*\x00")) || bytes.HasPrefix(head, []byte("MM\x00*")) {
		return true
	}
	// HEIC and AVIF from a phone, whatever they are called.
	if len(head) < 12 || string(head[4:8]) != "ftyp" {
		return false
	}
	switch string(head[8:12]) {
	case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1", "avif", "avis":
		return true
	}
	return false
}

// checkStagedModel checks the file staged last when its name says it is a 3D
// model. asked is what a refusal calls the file.
func checkStagedModel(stage *artifactFileStage, asked string) error {
	if !strings.EqualFold(path.Ext(stage.files[len(stage.files)-1].Path), ".glb") {
		return nil
	}
	return modelRefusal(stage.checkModel(), asked)
}

func modelRefusal(err error, asked string) error {
	var refused *glb.Error
	if errors.As(err, &refused) {
		return &artifactSourceError{http.StatusUnprocessableEntity, "model_refused", asked, refused.Message + " Nothing was saved."}
	}
	return err
}
