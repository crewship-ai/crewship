package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/photo"
)

// Photos of a diary entry. An agent names files of its crew; the server reads
// them one by one, keeps only cleaned copies and saves all of them together
// with the entry, or nothing. Each waits for the owner of the page, who lets the
// team or clients see it (pages_artifact_proposals.go).

// Without clients there is nobody outside to protect, but the team sees a photo
// of an agent only after the owner as well. False lets the team have it at once.
const artifactTeamPhotosWait = true

type artifactEntryPhotoInput struct {
	// Path is in the agent's output folder or the crew's shared folder.
	Path string `json:"path"`
	// Alt says what the photo shows.
	Alt string `json:"alt"`
}

// artifactEntryPhotos is the part of a row's answer that holds its photos.
// Both are left out of a row that never had any.
type artifactEntryPhotos struct {
	Photos []artifactEntryPhoto `json:"photos,omitempty"`
	// PhotosShown: clients may see the row; until then neither it nor the photos.
	// It stays when the last photo is taken away.
	PhotosShown *bool `json:"photos_shown,omitempty"`
	// OlderWaiting: clients do not see the row since before the server kept why.
	// The owner shows it or keeps it hidden. Only the owner reads this.
	OlderWaiting bool `json:"older_waiting,omitempty"`
	// EarlierShown: the row waits, and clients see it as its owner approved it last.
	EarlierShown bool `json:"earlier_shown,omitempty"`
	// KeptHidden: the owner has hidden the row, and showing its chart leaves it so.
	KeptHidden bool `json:"kept_hidden,omitempty"`
}

type artifactEntryPhoto struct {
	Alt       string                 `json:"alt"`
	MediaType string                 `json:"media_type"`
	Large     artifactEntryPhotoCopy `json:"large"`
	Small     artifactEntryPhotoCopy `json:"small"`
}

type artifactEntryPhotoCopy struct {
	SHA256 string `json:"sha256"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func projectEntryPhotos(doc artifacts.DataDocument) (out artifactEntryPhotos) {
	for _, p := range doc.Photos {
		out.Photos = append(out.Photos, artifactEntryPhoto{Alt: p.Alt, MediaType: p.MediaType,
			Large: artifactEntryPhotoCopy{p.SHA256, p.Width, p.Height}, Small: artifactEntryPhotoCopy{p.SmallSHA256, p.SmallWidth, p.SmallHeight}})
	}
	if doc.Show != "" {
		shown := doc.Show == artifacts.ShowShown
		out.PhotosShown, out.OlderWaiting, out.EarlierShown = &shown, doc.Older, doc.Earlier
	}
	return out
}

// checkEntryPhotoInput trims the descriptions in place.
func checkEntryPhotoInput(photos *[]artifactEntryPhotoInput) error {
	if photos == nil {
		return nil
	}
	if len(*photos) > artifacts.MaxEntryPhotos {
		return &artifactSourceError{http.StatusBadRequest, "entry_photos", "", fmt.Sprintf("An entry holds at most %d photos. Nothing was saved.", artifacts.MaxEntryPhotos)}
	}
	for i := range *photos {
		p := &(*photos)[i]
		if p.Alt = strings.TrimSpace(p.Alt); utf8.RuneCountInString(p.Alt) > 300 {
			return &artifactSourceError{http.StatusBadRequest, "entry_photos", p.Path, "alt is one short sentence, at most 300 characters. Nothing was saved."}
		}
	}
	return nil
}

func (h *PageHandler) resolveEntryPhotos(r *http.Request, tx *sql.Tx, photos *[]artifactEntryPhotoInput) ([]resolvedArtifactSource, error) {
	if photos == nil || len(*photos) == 0 {
		return nil, nil
	}
	add := make([]artifactFileAdd, len(*photos))
	for i, p := range *photos {
		add[i].Source.Path = p.Path
	}
	return h.resolveArtifactSources(r, tx, add)
}

// withEntryPhotos cleans the photos and calls save with their copies in
// storage. The right to write, the values and the sources are checked before
// the first file is read; save must check them again. When it fails, copies
// that nothing else uses are removed.
func (h *PageHandler) withEntryPhotos(r *http.Request, k artifacts.VersionKey, photos []artifactEntryPhotoInput, authorize artifacts.VersionAuthorize, read func([]byte) (artifacts.Entry, error), save func([]artifacts.EntryPhoto) error) error {
	if h.crewFiles == nil || h.storagePath == "" {
		return &artifactSourceError{http.StatusServiceUnavailable, "artifact_files_unavailable", "", "File storage is not configured on this server. Nothing was saved."}
	}
	sources, err := h.checkEntryPhotos(r, k, photos, authorize, read)
	if err != nil {
		return err
	}
	place, err := photo.Begin()
	if err != nil {
		return err
	}
	defer place.End()
	stage, err := newArtifactFileStage(h.db, h.logger, h.storagePath, k.WorkspaceID)
	if err != nil {
		return err
	}
	defer stage.discard()
	ctx, cancel := context.WithTimeout(r.Context(), artifactFilesImportTimeout)
	defer cancel()
	out := make([]artifacts.EntryPhoto, len(photos))
	for i, p := range photos {
		if out[i], err = h.stageEntryPhoto(ctx, stage, place, p, sources[i]); err != nil {
			if r.Context().Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &artifactSourceError{http.StatusGatewayTimeout, "artifact_files_timeout", p.Path, "Preparing the photos took too long, so nothing was saved. Try again with fewer photos."}
			}
			return err
		}
	}
	place.End() // others need not wait for the database
	return stage.publish(r.Context(), func(files []artifacts.AttachedFile) error {
		for i := range out {
			large, small := files[2*i], files[2*i+1]
			out[i].SHA256, out[i].Size, out[i].SmallSHA256, out[i].SmallSize = large.SHA256, large.Size, small.SHA256, small.Size
		}
		return save(out)
	})
}

func (h *PageHandler) checkEntryPhotos(r *http.Request, k artifacts.VersionKey, photos []artifactEntryPhotoInput, authorize artifacts.VersionAuthorize, read func([]byte) (artifacts.Entry, error)) ([]resolvedArtifactSource, error) {
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := authorize(r.Context(), tx); err != nil {
		return nil, err
	}
	app, _, err := artifacts.AppSourceTx(r.Context(), tx, k, 0)
	if err != nil {
		return nil, err
	}
	if _, err := read(app); err != nil {
		return nil, err
	}
	return h.resolveEntryPhotos(r, tx, &photos)
}

// stageEntryPhoto reads one file of the crew and stages its two copies. The
// file itself is never written anywhere.
func (h *PageHandler) stageEntryPhoto(ctx context.Context, stage *artifactFileStage, place *photo.Place, p artifactEntryPhotoInput, src resolvedArtifactSource) (out artifacts.EntryPhoto, err error) {
	defer func() {
		var refused *artifactSourceError
		var bad *photo.Error
		if errors.As(err, &refused) {
			refused.path = p.Path
		} else if errors.As(err, &bad) {
			err = &artifactSourceError{http.StatusUnprocessableEntity, bad.Code, p.Path, bad.Message + " Nothing was saved."}
		}
	}()
	body, err := h.crewFiles(ctx, src.crewID, src.file)
	if err != nil {
		return out, err
	}
	source := &sourceReader{r: body}
	cleaned, err := place.Clean(ctx, source)
	_ = body.Close()
	if source.err != nil && ctx.Err() == nil {
		return out, &artifactSourceError{http.StatusConflict, "source_unavailable", "", "The photo could not be read to its end. Nothing was saved; try again."}
	}
	if err != nil {
		return out, err
	}
	out.Alt = p.Alt
	err = stageCleanedPhoto(ctx, stage, cleaned, &out)
	return out, err
}

// stageCleanedPhoto stages both copies, the large one first, and describes them
// in out.
func stageCleanedPhoto(ctx context.Context, stage *artifactFileStage, cleaned *photo.Photo, out *artifacts.EntryPhoto) error {
	large, small := cleaned.Large, cleaned.Small
	for _, data := range []photo.Image{large, small} {
		if err := stage.add(ctx, artifacts.AttachedFile{MediaType: data.MediaType}, bytes.NewReader(data.Data)); err != nil {
			return err
		}
	}
	out.MediaType, out.Width, out.Height, out.SmallWidth, out.SmallHeight = large.MediaType, large.Width, large.Height, small.Width, small.Height
	return nil
}

func entryPhotosError(w http.ResponseWriter, err error) {
	var busy *photo.Error
	switch {
	case errors.As(err, &busy):
		w.Header().Set("Retry-After", "10")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": busy.Message + " Nothing was saved.", "code": busy.Code})
	case artifactFilesRefusal(w, artifactFilesDiskError(err), true):
	default:
		artifactContentError(w, err)
	}
}

// GetArtifactEntryPhoto serves one copy of a photo to those who may read its
// row in the version they read. The digest is looked up in that row only.
func (h *PageHandler) GetArtifactEntryPhoto(w http.ResponseWriter, r *http.Request) {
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
	auth, _ := h.artifactDataAuthority(r, k, collection, version, false)
	file, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).EntryPhotoFile(r.Context(), k, collection, r.PathValue("document"), r.PathValue("sha256"), auth)
	if err != nil {
		artifactDataError(w, err)
		return
	}
	notifyDesignAdminAudit(r)
	h.serveArtifactFile(w, r, k, file, cacheChecked)
}

// artifactPersonSignedIn: a person in the web, not an agent and not a token,
// which an agent may hold.
func artifactPersonSignedIn(r *http.Request) bool {
	return r.Context().Value(artifactRunKey{}) == nil && AuthKindFromContext(r.Context()) == AuthKindSession
}

// auditEntrySeen records that clients may see an entry, or no longer. Every
// member reads the journal, so it names the entry by a digest: an ID can hold
// what a person wrote.
func (h *PageHandler) auditEntrySeen(ctx context.Context, tx *sql.Tx, k artifacts.VersionKey, actor, action, collection, document string, fields map[string]any) (func(), error) {
	named := map[string]any{"collection": collection, "document": document}
	entry := sha256.Sum256([]byte(collection + "/" + document))
	chained := map[string]any{"entry_sha256": hex.EncodeToString(entry[:])}
	for name, value := range fields {
		named[name], chained[name] = value, value
	}
	if err := h.auditArtifactChange(ctx, tx, k, actor, action, named); err != nil {
		return nil, err
	}
	return h.journalArtifactAccess(ctx, tx, k, journalArtifactClientAccess, "Client access to an artifact changed", actor, action, chained)
}

// entryHeldBack records that clients do not get what a write made of an entry
// they see.
func (h *PageHandler) entryHeldBack(k artifacts.VersionKey, notes *auditNotes) func(context.Context, *sql.Tx, string, string, string) error {
	return func(ctx context.Context, tx *sql.Tx, actor, collection, document string) error {
		return notes.keep(h.auditEntrySeen(ctx, tx, k, actor, auditActionArtifactEntryHidden, collection, document, map[string]any{"reason": "changed"}))
	}
}

// ShowArtifactEntry lets clients see a row with all its photos, as the owner
// saw it: version names that state of the row. With shown false it hides the
// row from them again.
func (h *PageHandler) ShowArtifactEntry(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	var body struct {
		Version int64 `json:"version"`
		Shown   *bool `json:"shown"`
	}
	if !decodeArtifactProjectToolJSON(w, r, &body, 1<<10) {
		return
	}
	shown, action := body.Shown == nil || *body.Shown, auditActionArtifactEntryShown
	if !shown {
		action = auditActionArtifactEntryHidden
	}
	collection, document := r.PathValue("collection"), r.PathValue("document")
	var notes auditNotes
	doc, err := artifacts.NewDataStore(h.db, artifacts.DataOptions{Enabled: true}).ShowEntry(r.Context(), k, collection, document, body.Version, shown, h.artifactContentOwner(r, k), func(ctx context.Context, tx *sql.Tx, actor string, photos int) error {
		return notes.keep(h.auditEntrySeen(ctx, tx, k, actor, action, collection, document, map[string]any{"document_version": body.Version, "photos": photos}))
	})
	switch {
	case err != nil:
		entrySeenError(w, err)
	default:
		notes.announce()
		writeArtifactData(w, projectArtifactData(r, collection, 1, []artifacts.DataDocument{doc}).Documents[0])
	}
}

func entrySeenError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errArtifactContentSession):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Choose what clients see while signed in to Crewship. A token cannot do it.", "code": "content_needs_session"})
	case errors.Is(err, artifacts.ErrEntryInSet):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "This entry belongs to the data of a chart. Show or hide all of it.", "code": "entry_in_set"})
	case errors.Is(err, artifacts.ErrDataRefreshing):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "This data is being refreshed right now. Show it when the refresh has ended.", "code": "artifact_data_refreshing"})
	default:
		artifactDataError(w, err)
	}
}

// ShowArtifactSet lets clients see all data of a chart, as the owner read it, or
// hides all of it.
func (h *PageHandler) ShowArtifactSet(w http.ResponseWriter, r *http.Request) {
	k, ok := h.artifactDataStart(w, r)
	if !ok {
		return
	}
	var body struct {
		Digest string `json:"digest"`
		Shown  bool   `json:"shown"`
	}
	if !decodeArtifactProjectToolJSON(w, r, &body, 1<<10) {
		return
	}
	action := auditActionArtifactEntryHidden
	if body.Shown {
		action = auditActionArtifactEntryShown
	}
	collection := r.PathValue("collection")
	var notes auditNotes
	err := artifacts.NewDataStore(h.db, artifacts.DataOptionsFromEnv()).ShowSet(r.Context(), k, collection, body.Digest, body.Shown, h.artifactContentOwner(r, k), func(ctx context.Context, tx *sql.Tx, actor string, rows int64) error {
		return notes.keep(h.auditEntrySeen(ctx, tx, k, actor, action, collection, "", map[string]any{"rows": rows}))
	})
	if err != nil {
		entrySeenError(w, err)
		return
	}
	notes.announce()
	writeJSON(w, http.StatusOK, artifactSetShown{body.Shown})
}

type artifactSetShown struct {
	Shown bool `json:"shown"`
}
