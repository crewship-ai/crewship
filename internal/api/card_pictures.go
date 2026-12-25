package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/photo"
)

// A card draws a page at a quarter of its size, so it gets small copies of the
// page's pictures. A copy is made once, for the first card that shows the
// picture, and kept beside the original under its digest: it goes when the
// original goes. It grants nothing. Whoever asks for one has been allowed to
// see the App in the same request, and there is no other way to it.
const (
	// cardPictureSide is the longer side in pixels: a picture across a whole
	// card of the gallery, on a screen of double density.
	cardPictureSide    = 640
	cardPictureQuality = 70
	// cardPictureWorth: a picture of fewer bytes is sent as it is.
	cardPictureWorth = 12 << 10
	// cardPictureWait bounds what one request spends on all its copies, waiting
	// for its turn included. After it the originals are sent, and a later
	// request makes the copies.
	cardPictureWait = 4 * time.Second
	// cardPicturePause is how long a picture that ran out of time is left alone.
	cardPicturePause = time.Minute
	// cardPictureSuffix names the copy. Another size or quality takes another
	// number, and the sweep removes the copies of the old one.
	cardPictureSuffix = ".card2"
)

// cardPictureTurn lets the gallery make one copy at a time, so that it never
// takes the places of people who upload photos.
var cardPictureTurn = make(chan struct{}, 1)

// cardPicturePauses says until when a picture that ran out of time is left
// alone, by the path of its original.
var cardPicturePauses = struct {
	sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

func cardPicturePaused(original string) bool {
	cardPicturePauses.Lock()
	defer cardPicturePauses.Unlock()
	return time.Now().Before(cardPicturePauses.until[original])
}

func pauseCardPicture(original string) {
	cardPicturePauses.Lock()
	defer cardPicturePauses.Unlock()
	now := time.Now()
	for path, until := range cardPicturePauses.until {
		if !now.Before(until) {
			delete(cardPicturePauses.until, path)
		}
	}
	cardPicturePauses.until[original] = now.Add(cardPicturePause)
}

// cardPicture returns the small copy, or one without content when the original
// is to be sent. final is false when a later request may have a better answer.
// ctx carries the time the whole request has for its copies; one that is
// already there is sent even after it.
func (h *PageHandler) cardPicture(ctx context.Context, workspaceID string, file artifacts.AttachedFile) (small appPreviewImage, final bool) {
	if file.Size <= cardPictureWorth {
		return small, true
	}
	original, err := attachmentBlobPath(h.storagePath, workspaceID, file.SHA256)
	if err != nil {
		return small, false
	}
	if small, err = readCardPicture(original); err == nil {
		return small, true
	}
	if ctx.Err() != nil || cardPicturePaused(original) {
		return appPreviewImage{}, false
	}
	select {
	case cardPictureTurn <- struct{}{}:
		defer func() { <-cardPictureTurn }()
	case <-ctx.Done():
		return appPreviewImage{}, false
	}
	if small, err = readCardPicture(original); err == nil {
		return small, true // made while this request waited
	}
	if ctx.Err() != nil || cardPicturePaused(original) {
		return appPreviewImage{}, false
	}
	if small, err = h.shrinkForCard(ctx, workspaceID, file); err != nil {
		if cardPictureTooSlow(err) {
			pauseCardPicture(original)
		}
		h.logger.Debug("card picture not made", "sha256", file.SHA256, "error", err)
		return appPreviewImage{}, false
	}
	if err = writeCardPicture(original, workspaceID, file.SHA256, small); err != nil {
		h.logger.Warn("card picture not kept", "sha256", file.SHA256, "error", err)
	}
	return small, true
}

// cardPictureTooSlow tells a picture that ran out of time, which may do better
// on a less busy server, from one that cannot be made smaller.
func cardPictureTooSlow(err error) bool {
	refused := (*photo.Error)(nil)
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &refused) && refused.Code == photo.CodeSlow
}

// shrinkCardPicture is a variable for tests.
var shrinkCardPicture = (*photo.Place).Shrink

// shrinkForCard makes the copy. One without content stands for a picture that
// cannot be made smaller: that is kept too, and not tried again.
func (h *PageHandler) shrinkForCard(ctx context.Context, workspaceID string, file artifacts.AttachedFile) (appPreviewImage, error) {
	place, err := photo.Begin()
	if err != nil {
		return appPreviewImage{}, err
	}
	defer place.End()
	blob, err := openArtifactFileBlob(h.storagePath, workspaceID, file)
	if err != nil {
		return appPreviewImage{}, err
	}
	defer blob.Close()
	out, natural, err := shrinkCardPicture(place, ctx, blob, cardPictureSide, cardPictureQuality)
	if cardPictureTooSlow(err) {
		return appPreviewImage{}, err
	}
	if refused := (*photo.Error)(nil); errors.As(err, &refused) || err == nil && int64(len(out.Data)) >= file.Size {
		return appPreviewImage{}, nil
	}
	if err != nil {
		return appPreviewImage{}, err
	}
	return appPreviewImage{MediaType: out.MediaType, Content: out.Data, Width: natural.X, Height: natural.Y}, nil
}

func readCardPicture(original string) (out appPreviewImage, err error) {
	raw, err := os.ReadFile(original + cardPictureSuffix)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}

func writeCardPicture(original, workspaceID, sha string, small appPreviewImage) error {
	raw, err := json.Marshal(small)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(original), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // fails once it is renamed
	_, err = tmp.Write(raw)
	if err = errors.Join(err, tmp.Chmod(0o640), tmp.Close()); err != nil {
		return err
	}
	// The lock of whoever removes the original: no copy stays behind it.
	defer lockAttachmentBlob(workspaceID, sha)()
	if _, err := os.Stat(original); err != nil {
		return fmt.Errorf("the original is gone: %w", err)
	}
	return os.Rename(tmp.Name(), original+cardPictureSuffix)
}

// sweepCardPicture removes the file at path when it is a copy whose original
// is gone or one of another size, and reports whether it is a copy at all.
func sweepCardPicture(path, workspaceID string) bool {
	sha, kind, found := strings.Cut(filepath.Base(path), ".")
	if !found || !isAttachmentDigest(sha) || !strings.HasPrefix(kind, "card") {
		return false
	}
	defer lockAttachmentBlob(workspaceID, sha)()
	if "."+kind != cardPictureSuffix || !blobExists(filepath.Join(filepath.Dir(path), sha)) {
		_ = os.Remove(path)
	}
	return true
}
