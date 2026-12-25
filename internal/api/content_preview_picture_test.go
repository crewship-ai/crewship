package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/contentpreview"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

func previewTestPNG(t *testing.T, width int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewGray(image.Rect(0, 0, width, 20))); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func previewTestFig(t *testing.T, width int) []byte {
	t.Helper()
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	w, err := z.Create("thumbnail.png")
	if err == nil {
		_, err = w.Write(previewTestPNG(t, width))
	}
	if err = errors.Join(err, z.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

const previewTestDeckType = "application/vnd.openxmlformats-officedocument.presentationml.presentation"

// previewTestDeck is a presentation that carries its picture for previewTestEngine.
func previewTestDeck(t *testing.T, width int) []byte {
	t.Helper()
	blank, err := zip.OpenReader("../../public/craft-samples/blank.pptx")
	if err != nil {
		t.Fatal(err)
	}
	defer blank.Close()
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	for _, f := range blank.File {
		if err := z.Copy(f); err != nil {
			t.Fatal(err)
		}
	}
	w, err := z.Create("page.png")
	if err == nil {
		_, err = w.Write(previewTestPNG(t, width))
	}
	if err = errors.Join(err, z.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

type picturePreviewCase struct {
	app, kind, entry, media string
	// file is a document whose picture is as wide as asked.
	file func(t *testing.T, width int) []byte
	// drawn is set when an engine draws it.
	drawn bool
}

var picturePreviewCases = []picturePreviewCase{
	{app: craftapps.Fig, kind: "fig", entry: "document.figcraft", media: "application/vnd.figcraft", file: previewTestFig},
	{app: craftapps.PDF, kind: "pdf", entry: "document.pdf", media: "application/pdf", file: previewTestPNG, drawn: true},
	{app: craftapps.Word, kind: "word", entry: "document.json", media: "application/json", file: previewTestPNG, drawn: true},
	{app: craftapps.CAD, kind: "cad", entry: "document.dxf", media: "image/vnd.dxf", file: previewTestPNG, drawn: true},
	{app: craftapps.Deck, kind: "presentation", entry: "document.pptx", media: previewTestDeckType, file: previewTestDeck, drawn: true},
}

// newPicturePreviewRig has a document with version 1 shared, whose picture is
// 30 pixels wide, and version 2 not, with 40.
func newPicturePreviewRig(t *testing.T, tc picturePreviewCase) contentPreviewRig {
	t.Helper()
	rig := newContentPreviewRig(t)
	rig.seedPage(t, "native-doc", "native-doc", "Doc", rig.userID, "")
	mustExec(t, rig.db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES('native-doc',?,?,?,?,?)`, rig.wsID, tc.app, strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64))
	store := artifacts.NewVersionStore(rig.db, artifacts.VersionOptions{Enabled: true, ContentType: tc.app})
	key := artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-doc"}
	for base, width := range []int{30, 40} {
		if _, err := store.Apply(t.Context(), key, artifacts.VersionRequest{BaseVersion: int64(base), EntryPoint: tc.entry,
			Files: map[string]artifacts.VersionFile{tc.entry: {Content: tc.file(t, width), MediaType: tc.media}}}, rig.allow); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Share(t.Context(), key, 2, 1, rig.allow); err != nil {
		t.Fatal(err)
	}
	rig.d.previews.engine = func(app string) craftengine.Engine {
		if app != tc.app {
			return nil
		}
		return previewTestEngine{app: app, sha: strings.Repeat("e", 64)}
	}
	return rig
}

// previewTestEngine "draws" a document that is a PNG already.
type previewTestEngine struct {
	app, sha string
	err      error
}

func (e previewTestEngine) Application() string    { return e.app }
func (e previewTestEngine) Runtime() string        { return craftengine.RuntimeProcess }
func (e previewTestEngine) SHA256() string         { return e.sha }
func (e previewTestEngine) Root(dir string) string { return dir }
func (e previewTestEngine) Run(_ context.Context, dir string, args []string, stdout, _ io.Writer) error {
	if e.err != nil {
		return e.err
	}
	if e.app == craftapps.CAD { // takes the drawing and gives the picture as data
		var open struct {
			Data []byte `json:"data"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(args[2], "open ")), &open); err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(open)
	}
	content, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	if e.app == craftapps.Deck {
		z, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
		if err != nil {
			return err
		}
		if content, err = fs.ReadFile(z, "page.png"); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "page.png"), content, 0o600)
}

func (rig contentPreviewRig) doc(t *testing.T, ctx context.Context) (int, contentPreviewResponse) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@native-doc/preview", nil).WithContext(ctx)
	r.SetPathValue("slug", "@native-doc")
	w := httptest.NewRecorder()
	rig.d.contentPreview(w, r)
	var out contentPreviewResponse
	if w.Code == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return w.Code, out
}

func TestPicturePreviewFollowsTheReadersVersion(t *testing.T) {
	for _, tc := range picturePreviewCases {
		t.Run(tc.kind, func(t *testing.T) {
			rig := newPicturePreviewRig(t, tc)
			reader := craftNativePreviewPeer(t, rig.pagesTransferRig, "read")
			if code, _ := rig.doc(t, reader); code != 404 {
				t.Fatalf("without a grant: %d", code)
			}
			mustExec(t, rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('native-doc','user',?,'read',?)`, UserFromContext(reader).ID, rig.userID)
			for _, who := range []struct {
				ctx     context.Context
				version string
				width   int
			}{{rig.owner, "2", 40}, {reader, "1", 30}} {
				if code, out := rig.doc(t, who.ctx); code != 200 || out.State != "pending" || out.Kind != tc.kind || out.Version != who.version {
					t.Fatalf("first request: %d %+v", code, out)
				}
				rig.work(t)
				code, out := rig.doc(t, who.ctx)
				var picture contentpreview.Picture
				if err := json.Unmarshal(out.Body, &picture); err != nil || code != 200 || out.State != "ready" || out.Version != who.version ||
					picture.MediaType != "image/jpeg" || picture.Width != who.width || !strings.HasPrefix(out.Renderer, tc.kind+"/") {
					t.Fatalf("prepared: %d %+v %v", code, out, err)
				}
			}
			mustExec(t, rig.db, `DELETE FROM page_grants WHERE page_id='native-doc'`)
			if code, _ := rig.doc(t, reader); code != 404 {
				t.Fatalf("after revocation: %d", code)
			}
			admin := craftNativeVersionsMember(t, rig.pagesTransferRig, "picture-admin", "Admin", "ADMIN", "")
			if code, _ := rig.doc(t, admin); code != 404 {
				t.Fatalf("an administrator without a grant: %d", code)
			}
			if err := rig.d.previews.sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, out := rig.doc(t, rig.owner); out.State != "ready" {
				t.Fatalf("after a sweep: %+v", out)
			}
		})
	}
}

// Without its application a kind has no preview and keeps the ones it has;
// another engine makes them again.
func TestPicturePreviewFollowsTheEngine(t *testing.T) {
	for _, tc := range picturePreviewCases {
		if !tc.drawn {
			continue
		}
		t.Run(tc.kind, func(t *testing.T) {
			rig := newPicturePreviewRig(t, tc)
			p := rig.d.previews
			rows := func() (n int) {
				t.Helper()
				if err := rig.db.QueryRow(`SELECT count(*) FROM content_previews`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return
			}
			rig.doc(t, rig.owner)
			rig.work(t)
			installed := p.engine
			p.engine = func(string) craftengine.Engine { return nil }
			if err := p.sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			if code, out := rig.doc(t, rig.owner); code != 200 || out.State != "unsupported" || out.Kind != tc.kind || len(p.queue) != 0 || rows() != 1 {
				t.Fatalf("not installed: %d %+v, %d rows", code, out, rows())
			}
			p.engine = installed
			if _, out := rig.doc(t, rig.owner); out.State != "ready" {
				t.Fatalf("installed again: %+v", out)
			}
			p.engine = func(string) craftengine.Engine { return previewTestEngine{app: tc.app, sha: strings.Repeat("f", 64)} }
			if _, out := rig.doc(t, rig.owner); out.State != "pending" {
				t.Fatalf("another engine: %+v", out)
			}
			rig.work(t)
			if err := p.sweep(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, out := rig.doc(t, rig.owner); out.State != "ready" || rows() != 1 {
				t.Fatalf("made again: %+v, %d rows", out, rows())
			}
		})
	}
}

// A file the engine refuses, such as a PDF with a password, keeps its icon. A
// failure of the server is tried again when somebody asks after an hour.
func TestPicturePreviewTellsTheFileFromTheServer(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		reason string
		tries  int
		again  bool
	}{
		"a password":      {craftengine.ErrRefused, "invalid", 1, false},
		"a killed engine": {craftengine.ErrFailed, "engine", contentPreviewAttempts, true},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newPicturePreviewRig(t, picturePreviewCases[1])
			p := rig.d.previews
			working := p.engine
			p.engine = func(app string) craftengine.Engine {
				return previewTestEngine{app: app, sha: strings.Repeat("e", 64), err: tc.err}
			}
			older := func(by time.Duration) {
				t.Helper()
				mustExec(t, rig.db, `UPDATE content_previews SET updated_at=?`, tsformat.Format(time.Now().Add(-by)))
			}
			rig.doc(t, rig.owner)
			for range contentPreviewAttempts {
				rig.work(t)
				older(2 * contentPreviewRetry)
			}
			if state, reason, attempts := rig.row(t); state != "failed" || reason != tc.reason || attempts != tc.tries {
				t.Fatalf("%s %s after %d", state, reason, attempts)
			}
			p.engine = working
			if _, out := rig.doc(t, rig.owner); out.State != "failed" || len(p.queue) != 0 {
				t.Fatalf("at once: %+v, %d queued", out, len(p.queue))
			}
			older(contentPreviewAgain + time.Minute)
			_, out := rig.doc(t, rig.owner)
			if !tc.again {
				if out.State != "failed" || len(p.queue) != 0 {
					t.Fatalf("after an hour: %+v, %d queued", out, len(p.queue))
				}
				return
			}
			if out.State != "pending" || len(p.queue) != 1 {
				t.Fatalf("after an hour: %+v, %d queued", out, len(p.queue))
			}
			rig.work(t)
			if _, out := rig.doc(t, rig.owner); out.State != "ready" {
				t.Fatalf("tried again: %+v", out)
			}
		})
	}
}

type loadingPreviewEngine struct {
	previewTestEngine
	loads *int
	fail  *error
}

func (e loadingPreviewEngine) Prepare(context.Context) error {
	*e.loads++
	return *e.fail
}

// An engine that cannot be loaded or started holds up its kind for a while. No
// document loses an attempt by it, and other kinds go on.
func TestPicturePreviewsWaitForTheirEngine(t *testing.T) {
	for _, tc := range picturePreviewCases {
		if !tc.drawn {
			continue
		}
		for _, name := range []string{"load", "start"} {
			t.Run(tc.kind+" "+name, func(t *testing.T) {
				rig := newPicturePreviewRig(t, tc)
				p := rig.d.previews
				var loads int
				var loadErr, runErr error
				if name == "load" {
					loadErr = craftengine.ErrUnavailable
				} else {
					runErr = craftengine.ErrUnavailable
				}
				p.engine = func(app string) craftengine.Engine {
					return loadingPreviewEngine{previewTestEngine{app: app, sha: strings.Repeat("e", 64), err: runErr}, &loads, &loadErr}
				}
				rig.doc(t, rig.owner)
				for range 5 {
					rig.work(t)
				}
				if state, _, attempts := rig.row(t); state != "pending" || attempts != 0 || loads != 1 {
					t.Fatalf("%s after %d attempts and %d loads", state, attempts, loads)
				}
				rig.get(t, rig.owner)
				rig.work(t)
				if _, out := rig.get(t, rig.owner); out.State != "ready" {
					t.Fatalf("a Sheet meanwhile: %+v", out)
				}
				loadErr, runErr = nil, nil
				p.maker(tc.kind).restUntil = time.Time{}
				rig.work(t)
				if _, out := rig.doc(t, rig.owner); out.State != "ready" {
					t.Fatalf("%+v", out)
				}
			})
		}
	}
}

// A new version may leave out on purpose what the one before still shows. The
// server cannot tell a redacted PDF, so no earlier picture of one is offered,
// not even to its owner.
func TestPicturePreviewLastKnownLook(t *testing.T) {
	for _, tc := range picturePreviewCases {
		t.Run(tc.kind, func(t *testing.T) {
			rig := newPicturePreviewRig(t, tc)
			craftNativeEnableVersionHistory(t, rig.db, true)
			last := func() (out contentPreviewResponse) {
				t.Helper()
				r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@native-doc/preview?last=1", nil).WithContext(rig.owner)
				r.SetPathValue("slug", "@native-doc")
				w := httptest.NewRecorder()
				rig.d.contentPreview(w, r)
				if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
					t.Fatalf("%d %v", w.Code, err)
				}
				return out
			}
			last()
			rig.work(t)
			if out := last(); out.State != "ready" || out.Last != nil {
				t.Fatalf("prepared: %+v", out)
			}
			store := artifacts.NewVersionStore(rig.db, artifacts.VersionOptions{Enabled: true, ContentType: tc.app})
			if _, err := store.Apply(t.Context(), artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-doc"}, artifacts.VersionRequest{BaseVersion: 2, EntryPoint: tc.entry,
				Files: map[string]artifacts.VersionFile{tc.entry: {Content: tc.file(t, 50), MediaType: tc.media}}}, rig.allow); err != nil {
				t.Fatal(err)
			}
			out := last()
			if out.State != "pending" || out.Version != "3" || out.Body != nil {
				t.Fatalf("new version: %+v", out)
			}
			if offered := out.Last != nil; offered != (tc.kind != "pdf") {
				t.Fatalf("an earlier picture offered: %v", offered)
			}
		})
	}
}
