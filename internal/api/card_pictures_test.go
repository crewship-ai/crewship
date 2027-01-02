package api

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/photo"
)

// largePicture is a JPEG of 1200 x 900 with enough detail to weigh something.
func largePicture(t *testing.T) string {
	t.Helper()
	random := rand.New(rand.NewPCG(1, 2))
	m := image.NewRGBA(image.Rect(0, 0, 1200, 900))
	for y := range 900 {
		for x := range 1200 {
			m.SetRGBA(x, y, color.RGBA{uint8(x / 5), uint8(y / 4), uint8(random.IntN(60)), 255})
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, m, nil); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// newCardPictureRig has a page that shows one large picture, and returns where
// the picture is stored.
func newCardPictureRig(t *testing.T, content string) (contentPreviewRig, string) {
	t.Helper()
	rig := newAppPreviewRig(t)
	rig.attach(t, 2, "photos/a.png", "image/jpeg", content, 0)
	var sha string
	if err := rig.db.QueryRow(`SELECT sha256 FROM artifact_version_files WHERE page_id='native-page' AND version=2`).Scan(&sha); err != nil {
		t.Fatal(err)
	}
	blob, err := attachmentBlobPath(rig.d.human.pages.storagePath, rig.wsID, sha)
	if err != nil {
		t.Fatal(err)
	}
	return rig, blob
}

func onlyPicture(t *testing.T, w *httptest.ResponseRecorder) appPreviewImage {
	t.Helper()
	var out contentPreviewResponse
	var body appPreviewBody
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || json.Unmarshal(out.Body, &body) != nil || len(body.Images) != 1 || body.Images[0].Path != "photos/a.png" {
		t.Fatalf("%d %.300s", w.Code, w.Body)
	}
	return body.Images[0]
}

// The first card makes the copy, every later one reads it, and the picture
// keeps its shape and says how wide the original is.
func TestCardGetsASmallPictureMadeOnce(t *testing.T) {
	content := largePicture(t)
	rig, blob := newCardPictureRig(t, content)
	first := rig.ask(rig.owner, "")
	picture := onlyPicture(t, first)
	size, _, err := image.DecodeConfig(bytes.NewReader(picture.Content))
	if err != nil || size.Width != cardPictureSide || size.Height != 480 || picture.Width != 1200 || picture.Height != 900 || picture.MediaType != "image/jpeg" || len(picture.Content) >= len(content)/2 {
		t.Fatalf("%v, %+v, original %d x %d, %s, %d of %d bytes", err, size, picture.Width, picture.Height, picture.MediaType, len(picture.Content), len(content))
	}
	if first.Header().Get("ETag") == "" {
		t.Error("the whole answer has no tag")
	}
	// Another content in its place shows whether the copy is used or made again.
	kept, err := json.Marshal(appPreviewImage{MediaType: "image/jpeg", Content: []byte("the copy that was kept"), Width: 1200})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob+cardPictureSuffix, kept, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := onlyPicture(t, rig.ask(rig.owner, "")); string(got.Content) != "the copy that was kept" {
		t.Error("the copy was made again")
	}
	// A copy that cannot be read is made again.
	if err := os.WriteFile(blob+cardPictureSuffix, kept[:9], 0o600); err != nil {
		t.Fatal(err)
	}
	if got := onlyPicture(t, rig.ask(rig.owner, "")); !bytes.Equal(got.Content, picture.Content) {
		t.Error("a torn copy was not replaced")
	}
	// It opens nothing: the reader's version does not show this picture.
	reader := craftNativePreviewPeer(t, rig.pagesTransferRig, "read")
	if w := rig.ask(reader, ""); w.Code != 200 || strings.Contains(w.Body.String(), "photos/a.png\",\"media") {
		t.Errorf("a reader of the shared version: %d", w.Code)
	}
	mustExec(t, rig.db, `DELETE FROM page_grants WHERE page_id='native-page'`)
	if w := rig.ask(reader, first.Header().Get("ETag")); w.Code != http.StatusNotFound {
		t.Errorf("without access: %d", w.Code)
	}
}

// What cannot be made smaller goes as it is, and is not tried again.
func TestCardGetsTheOriginalWhenThereIsNoSmallPicture(t *testing.T) {
	content := largePicture(t)
	torn := content[:len(content)/2]
	rig, blob := newCardPictureRig(t, torn)
	w := rig.ask(rig.owner, "")
	if got := onlyPicture(t, w); string(got.Content) != torn || got.Width != 0 || w.Header().Get("ETag") == "" {
		t.Errorf("%d of %d bytes, width %d, tag %q", len(got.Content), len(torn), got.Width, w.Header().Get("ETag"))
	}
	if small, err := readCardPicture(blob); err != nil || len(small.Content) != 0 {
		t.Errorf("the refusal is not remembered: %v, %d bytes", err, len(small.Content))
	}
}

// A request does not wait forever for its turn. What it got instead has no
// tag, so the next one asks for the small picture.
func TestCardDoesNotWaitLongForASmallPicture(t *testing.T) {
	content := largePicture(t)
	rig, blob := newCardPictureRig(t, content)
	file := artifacts.AttachedFile{Path: "photos/a.png", SHA256: filepath.Base(blob), MediaType: "image/jpeg", Size: int64(len(content))}
	pages := rig.d.human.pages
	cardPictureTurn <- struct{}{}
	over, cancel := context.WithCancel(t.Context())
	cancel()
	small, final := pages.cardPicture(over, rig.wsID, file)
	<-cardPictureTurn
	if final || len(small.Content) != 0 {
		t.Fatalf("final %v, %d bytes", final, len(small.Content))
	}
	if small, final = pages.cardPicture(t.Context(), rig.wsID, file); !final || small.Width != 1200 {
		t.Errorf("the next request: final %v, width %d", final, small.Width)
	}
}

// The time is one for the whole request: a picture reached after it goes as it
// is, unless its copy is there already.
func TestCardPicturesShareOneTime(t *testing.T) {
	content := largePicture(t)
	rig, blob := newCardPictureRig(t, content)
	file := artifacts.AttachedFile{Path: "photos/a.png", SHA256: filepath.Base(blob), MediaType: "image/jpeg", Size: int64(len(content))}
	app := &appPreviewContent{pageID: "native-page", images: []artifacts.AttachedFile{file}}
	over, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if whole := rig.d.human.pages.addAppPreviewImages(over, rig.wsID, app); whole || len(app.body.Images) != 1 || string(app.body.Images[0].Content) != content {
		t.Fatalf("after the time: whole %v, %d pictures", whole, len(app.body.Images))
	}
	if cardPicturePaused(blob) || blobExists(blob+cardPictureSuffix) {
		t.Error("a picture nobody tried is held to be slow")
	}
	var left time.Duration
	setShrinkCardPicture(t, func(p *photo.Place, ctx context.Context, r io.Reader, limit, quality int) (photo.Image, image.Point, error) {
		deadline, _ := ctx.Deadline()
		left = time.Until(deadline)
		return p.Shrink(ctx, r, limit, quality)
	})
	if got := onlyPicture(t, rig.ask(rig.owner, "")); got.Width != 1200 || left <= 0 || left > cardPictureWait {
		t.Errorf("width %d, %v left for the copy", got.Width, left)
	}
	app.body.Images = nil
	if whole := rig.d.human.pages.addAppPreviewImages(over, rig.wsID, app); !whole || len(app.body.Images) != 1 || app.body.Images[0].Width != 1200 {
		t.Errorf("a copy that is there: whole %v, %d pictures", whole, len(app.body.Images))
	}
}

// Running out of time says nothing about the picture: it is not kept as one
// that cannot be made smaller, and is tried again, but not by the next request.
func TestCardTriesASlowPictureAgainLater(t *testing.T) {
	for name, slow := range map[string]error{
		"the picture's own time": &photo.Error{Code: photo.CodeSlow},
		"the request's time":     context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			content := largePicture(t)
			rig, blob := newCardPictureRig(t, content)
			tries := 0
			setShrinkCardPicture(t, func(p *photo.Place, ctx context.Context, r io.Reader, limit, quality int) (photo.Image, image.Point, error) {
				if tries++; tries == 1 {
					return photo.Image{}, image.Point{}, slow
				}
				return p.Shrink(ctx, r, limit, quality)
			})
			for range 2 {
				w := rig.ask(rig.owner, "")
				if got := onlyPicture(t, w); string(got.Content) != content || w.Header().Get("ETag") != "" || tries != 1 || blobExists(blob+cardPictureSuffix) {
					t.Fatalf("%d tries, %d bytes, tag %q, kept %v", tries, len(got.Content), w.Header().Get("ETag"), blobExists(blob+cardPictureSuffix))
				}
			}
			cardPicturePauses.Lock()
			cardPicturePauses.until[blob] = time.Now().Add(-time.Second)
			cardPicturePauses.Unlock()
			if got := onlyPicture(t, rig.ask(rig.owner, "")); got.Width != 1200 || tries != 2 {
				t.Errorf("after the pause: width %d, %d tries", got.Width, tries)
			}
		})
	}
}

func setShrinkCardPicture(t *testing.T, shrink func(*photo.Place, context.Context, io.Reader, int, int) (photo.Image, image.Point, error)) {
	t.Helper()
	before := shrinkCardPicture
	shrinkCardPicture = shrink
	t.Cleanup(func() { shrinkCardPicture = before })
}

// The copy goes with its original, by the delete and by the sweep.
func TestCardPictureGoesWithItsOriginal(t *testing.T) {
	for name, remove := range map[string]func(contentPreviewRig, string){
		"delete": func(rig contentPreviewRig, sha string) {
			unlinkAttachmentBlobIfUnreferenced(t.Context(), rig.db, newTestLogger(), rig.d.human.pages.storagePath, rig.wsID, sha)
		},
		"sweep": func(rig contentPreviewRig, _ string) {
			if _, err := reclaimAttachmentBlobs(t.Context(), rig.db, rig.d.human.pages.storagePath, rig.wsID); err != nil {
				t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig, blob := newCardPictureRig(t, largePicture(t))
			onlyPicture(t, rig.ask(rig.owner, ""))
			sha := filepath.Base(blob)
			old := blob + ".card0"
			if err := os.WriteFile(old, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			remove(rig, sha)
			if !blobExists(blob) || !blobExists(blob+cardPictureSuffix) || name == "sweep" && blobExists(old) {
				t.Fatal("removed while the App uses it, or a copy of an old size is left")
			}
			mustExec(t, rig.db, `DELETE FROM artifact_version_files WHERE page_id='native-page'`)
			mustExec(t, rig.db, `DELETE FROM artifact_file_blobs WHERE page_id='native-page'`)
			remove(rig, sha)
			if blobExists(blob) || blobExists(blob+cardPictureSuffix) {
				t.Error("the original or its copy is left")
			}
			// A copy finished after that does not come back.
			if err := writeCardPicture(blob, rig.wsID, sha, appPreviewImage{Content: []byte("late")}); err == nil || blobExists(blob+cardPictureSuffix) {
				t.Errorf("a late copy was kept: %v", err)
			}
		})
	}
}
