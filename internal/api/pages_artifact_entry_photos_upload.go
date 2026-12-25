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
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/appkit"
	"github.com/crewship-ai/crewship/internal/photo"
)

// A person adds photos to a row from their own device, one per request, so
// that a lost connection costs one photo and not all. The body is a form of
// two parts, `change` and `file`. It goes to disk at the pace of the phone;
// only then does the photo take its turn with those of agents.

// maxEntryPhotoForm is the largest body: a photo, the change and the headers.
const maxEntryPhotoForm = int64(photo.MaxBytes) + 64<<10

// What one person may be sending at the same time, on the whole server.
const (
	maxPersonPhotoUploads     = 3
	maxPersonPhotoUploadBytes = 2 * maxEntryPhotoForm
)

type personPhotoUploads struct {
	count int
	bytes int64
}

var entryPhotoUploads = struct {
	sync.Mutex
	people map[string]personPhotoUploads
}{people: map[string]personPhotoUploads{}}

// beginEntryPhotoUpload reserves n bytes for user, or returns nil.
func beginEntryPhotoUpload(user string, n int64) (end func()) {
	change := func(count int, n int64) bool {
		entryPhotoUploads.Lock()
		defer entryPhotoUploads.Unlock()
		now := entryPhotoUploads.people[user]
		now.count, now.bytes = now.count+count, now.bytes+n
		if now.count > maxPersonPhotoUploads || now.bytes > maxPersonPhotoUploadBytes {
			return false
		}
		if entryPhotoUploads.people[user] = now; now.count == 0 {
			delete(entryPhotoUploads.people, user)
		}
		return true
	}
	if !change(1, n) {
		return nil
	}
	return func() { change(-1, -n) }
}

// entryPhotoUpload: this request carries a photo, so it may be larger and
// slower than the ordinary API body.
func entryPhotoUpload(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/v1/pages/")
	parts := strings.Split(rest, "/")
	if !ok || len(parts) != 7 || parts[0] == "" || parts[1] != "artifact" || parts[2] != "data" || parts[5] != "photos" || parts[6] != "add" {
		return false
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && media == "multipart/form-data"
}

type artifactEntryPhotoChange struct {
	// Version is the latest version of the App, which has the collection.
	Version int64  `json:"version"`
	Alt     string `json:"alt"`
}

// AddArtifactEntryPhoto adds the photo in the form behind those of the row.
// It needs no version of the row, because photos come one after another and
// from more than one person.
func (h *PageHandler) AddArtifactEntryPhoto(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactDataError(w, err)
		return
	}
	user := UserFromContext(r.Context())
	if user == nil {
		artifactDataError(w, errArtifactProjectAccess)
		return
	}
	if !entryPhotoUpload(r) {
		entryPhotoChangeError(w, entryPhotoForm(nil))
		return
	}
	end := beginEntryPhotoUpload(user.ID, uploadReservation(r))
	if end == nil {
		entryPhotoChangeError(w, &photo.Error{Code: photo.CodeBusy, Message: "You are already sending other photos. Try again when they have arrived."})
		return
	}
	defer end()
	r.Body = uploadBody(w, http.MaxBytesReader(w, r.Body, maxEntryPhotoForm))
	doc, err := h.receiveEntryPhoto(r, k)
	if err != nil {
		// Take the rest of the body, or the connection closes under a browser
		// that is still sending and it never sees the reason.
		if !isBodyTooLarge(err) && r.Context().Err() == nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		if isBodyTooLarge(err) {
			err = &artifactSourceError{http.StatusUnprocessableEntity, photo.CodeSize, "", fmt.Sprintf("This photo is larger than %d MB. Save a smaller copy. Nothing was saved.", photo.MaxBytes>>20)}
		}
		entryPhotoChangeError(w, err)
		return
	}
	h.writeEntry(w, r, k, r.PathValue("collection"), doc)
}

// writeEntry answers with a row whose photos have changed.
func (h *PageHandler) writeEntry(w http.ResponseWriter, r *http.Request, k artifacts.VersionKey, collection string, doc artifacts.DataDocument) {
	out := projectArtifactData(r, collection, 1, []artifacts.DataDocument{doc}).Documents
	if _, err := h.dataClients(r.Context(), k, out); err != nil {
		// The change is saved; the next read says the rest.
		h.logger.Warn("read clients of an App after a write", "error", err)
	}
	writeArtifactData(w, out[0])
}

func (h *PageHandler) receiveEntryPhoto(r *http.Request, k artifacts.VersionKey) (doc artifacts.DataDocument, err error) {
	ctx := r.Context()
	collection, document := r.PathValue("collection"), r.PathValue("document")
	form, err := r.MultipartReader()
	if err != nil {
		return doc, entryPhotoForm(err)
	}
	part, err := form.NextPart()
	if err != nil || part.FormName() != "change" {
		return doc, entryPhotoForm(err)
	}
	raw, err := io.ReadAll(io.LimitReader(part, 8<<10))
	if err != nil {
		return doc, entryPhotoForm(err)
	}
	var change artifactEntryPhotoChange
	if !json.Valid(raw) || artifacts.DecodeDataJSON(raw, &change, "version", "alt") != nil || change.Version < 1 {
		return doc, artifacts.ErrDataInvalid
	}
	if change.Alt = strings.TrimSpace(change.Alt); utf8.RuneCountInString(change.Alt) > 300 {
		return doc, &artifactSourceError{http.StatusBadRequest, "entry_photos", "", "A description has at most 300 characters. Nothing was saved."}
	}
	if h.storagePath == "" {
		return doc, &artifactSourceError{http.StatusServiceUnavailable, "artifact_files_unavailable", "", "File storage is not configured on this server. Nothing was saved."}
	}
	// Decided before the photo arrives, and again in the transaction that saves:
	// sending can take minutes.
	auth, _ := h.artifactDataAuthority(r, k, collection, change.Version, true)
	auth = entryPhotosShown(k, collection, change.Version, artifactPersonOnly(r, auth))
	var notes auditNotes
	store := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true, SignedIn: artifactPersonSignedIn(r), HeldBack: h.entryHeldBack(k, &notes)})
	if _, _, err = store.CheckPhoto(ctx, k, collection, document, "", auth); err != nil {
		return doc, err
	}
	stage, err := newArtifactFileStage(h.db, h.logger, h.storagePath, k.WorkspaceID)
	if err != nil {
		return doc, err
	}
	defer stage.discard()
	if part, err = form.NextPart(); err != nil || part.FormName() != "file" {
		return doc, entryPhotoForm(err)
	}
	digest, body := sha256.New(), &sourceReader{r: part}
	spool, _, err := spoolUpload(io.TeeReader(body, digest))
	if body.err != nil {
		if spool != nil {
			closeUploadSpool(spool)
		}
		return doc, entryPhotoForm(body.err)
	}
	if err != nil {
		return doc, artifactFilesDiskError(err)
	}
	defer closeUploadSpool(spool)
	if _, err = form.NextPart(); err != io.EOF {
		return doc, entryPhotoForm(err)
	}

	added := artifacts.EntryPhoto{Alt: change.Alt, SourceSHA256: hex.EncodeToString(digest.Sum(nil))}
	doc, repeated, err := store.CheckPhoto(ctx, k, collection, document, added.SourceSHA256, auth)
	if err != nil || repeated {
		return doc, err
	}
	place, err := photo.Begin()
	if err != nil {
		return doc, err
	}
	defer place.End()
	cleaned, err := place.Clean(ctx, spool)
	if err != nil {
		var bad *photo.Error
		if errors.As(err, &bad) {
			err = &artifactSourceError{http.StatusUnprocessableEntity, bad.Code, "", bad.Message + " Nothing was saved."}
		}
		return doc, err
	}
	if err = stageCleanedPhoto(ctx, stage, cleaned, &added); err != nil {
		return doc, err
	}
	place.End() // others need not wait for the database
	err = stage.publish(ctx, func(files []artifacts.AttachedFile) (err error) {
		added.SHA256, added.Size, added.SmallSHA256, added.SmallSize = files[0].SHA256, files[0].Size, files[1].SHA256, files[1].Size
		doc, err = store.AddPhoto(ctx, k, collection, document, added, auth, h.auditEntryPhoto(k, auditActionArtifactPhotoAdded, collection, document))
		return err
	})
	if err == nil {
		notes.announce()
	}
	return doc, err
}

// entryPhotosShown adds to auth that version shows the photos of the
// collection. Nobody could see or remove a photo kept anywhere else.
func entryPhotosShown(k artifacts.VersionKey, collection string, version int64, auth artifacts.VersionAuthorize) artifacts.VersionAuthorize {
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		actor, err := auth(ctx, tx)
		if err != nil {
			return "", err
		}
		app, _, err := artifacts.AppSourceTx(ctx, tx, k, version)
		if err != nil && !errors.Is(err, artifacts.ErrVersionNotFound) {
			return "", err
		}
		if err != nil || !appkit.UseOf(app).Collections[collection].Photos {
			return "", &artifactSourceError{http.StatusConflict, "entry_photos_not_shown", "", "This App shows no photos with these entries, so nothing was saved. Ask an agent to turn photos on for them."}
		}
		return actor, nil
	}
}

func (h *PageHandler) auditEntryPhoto(k artifacts.VersionKey, action, collection, document string) func(context.Context, *sql.Tx, string, int64) error {
	return func(ctx context.Context, tx *sql.Tx, actor string, version int64) error {
		return h.auditArtifactChange(ctx, tx, k, actor, action, map[string]any{"collection": collection, "document": document, "document_version": version})
	}
}

// RemoveArtifactEntryPhoto takes one photo from the row as the caller saw it.
func (h *PageHandler) RemoveArtifactEntryPhoto(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	if err := h.artifactProjectCheck(r, k, true); err != nil {
		artifactDataError(w, err)
		return
	}
	version, err := strconv.ParseInt(r.URL.Query().Get("row_version"), 10, 64)
	if err != nil {
		artifactDataError(w, artifacts.ErrDataInvalid)
		return
	}
	collection, document := r.PathValue("collection"), r.PathValue("document")
	auth := artifactPersonOnly(r, func(ctx context.Context, tx *sql.Tx) (string, error) {
		ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		if !h.artifactDataEnabled(ctx) {
			return "", artifacts.ErrDisabled
		}
		return h.artifactProjectAuthority(r, k, true, false)(ctx, tx)
	})
	var notes auditNotes
	store := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true, SignedIn: artifactPersonSignedIn(r), HeldBack: h.entryHeldBack(k, &notes)})
	doc, err := store.RemovePhoto(r.Context(), k, collection, document, r.PathValue("sha256"), version, auth, h.auditEntryPhoto(k, auditActionArtifactPhotoRemoved, collection, document))
	if err != nil {
		entryPhotoChangeError(w, err)
		return
	}
	notes.announce()
	h.writeEntry(w, r, k, collection, doc)
}

// entryPhotoForm is a form that is not what was agreed, most often because the
// connection ended. A body over the limit keeps its own error.
func entryPhotoForm(err error) error {
	if isBodyTooLarge(err) {
		return err
	}
	return &artifactSourceError{http.StatusBadRequest, "upload_incomplete", "", "The photo did not arrive whole. Nothing was saved; send it again."}
}

func entryPhotoChangeError(w http.ResponseWriter, err error) {
	var limit *artifacts.AttachedFileLimitError
	var busy *photo.Error
	switch {
	case errors.Is(err, artifacts.ErrEntryPhotosFull):
		writeJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("An entry holds at most %d photos. Nothing was saved.", artifacts.MaxEntryPhotos), "code": "entry_photos_full"})
	case errors.As(err, &limit) && limit.Limit == artifacts.LimitHistoryBytes:
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "This App has no room for more photos and files. Nothing was saved.", "code": "app_full"})
	case errors.As(err, &busy):
		entryPhotosError(w, err)
	case artifactFilesRefusal(w, artifactFilesDiskError(err), true):
	default:
		artifactDataError(w, err)
	}
}
