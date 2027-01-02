package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/contentpreview"
	"github.com/crewship-ai/crewship/internal/craftagent/deckcraft"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// slideEngine draws every slide as the same picture and notes which it was.
type slideEngine struct {
	previewTestEngine
	picture []byte
	drawn   *[]string
}

func (e slideEngine) Run(_ context.Context, dir string, args []string, _, _ io.Writer) error {
	*e.drawn = append(*e.drawn, args[3])
	return os.WriteFile(dir+"/page.png", e.picture, 0o600)
}

func (rig contentPreviewRig) slide(t *testing.T, ctx context.Context, number string) (out contentPreviewResponse, slide contentpreview.Slide) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/pages/@native-doc/preview?slide="+number, nil).WithContext(ctx)
	r.SetPathValue("slug", "@native-doc")
	w := httptest.NewRecorder()
	rig.d.contentPreview(w, r)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("slide %s: %d %s", number, w.Code, w.Body)
	}
	if out.State == "ready" {
		if err := json.Unmarshal(out.Body, &slide); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func TestPresentationSlidesToRead(t *testing.T) {
	var tc picturePreviewCase
	for _, c := range picturePreviewCases {
		if c.app == craftapps.Deck {
			tc = c
		}
	}
	rig := newPicturePreviewRig(t, tc)
	deck, err := os.ReadFile("../craftagent/deckcraft/testdata/animated.pptx")
	if err != nil {
		t.Fatal(err)
	}
	places, hidden, err := deckcraft.Shown(t.Context(), deck)
	if err != nil || len(places) < 2 {
		t.Fatal(places, err)
	}
	store := artifacts.NewVersionStore(rig.db, artifacts.VersionOptions{Enabled: true, ContentType: tc.app})
	key := artifacts.VersionKey{WorkspaceID: rig.wsID, PageID: "native-doc"}
	save := func(base int64, content []byte) {
		t.Helper()
		if _, err := store.Apply(t.Context(), key, artifacts.VersionRequest{BaseVersion: base, EntryPoint: tc.entry,
			Files: map[string]artifacts.VersionFile{tc.entry: {Content: content, MediaType: tc.media}}}, rig.allow); err != nil {
			t.Fatal(err)
		}
	}
	save(2, deck)
	var drawn []string
	rig.d.previews.engine = func(string) craftengine.Engine {
		return slideEngine{previewTestEngine{app: tc.app, sha: strings.Repeat("e", 64)}, previewTestPNG(t, 40), &drawn}
	}
	// Any slide asked for before the first is drawn prepares the first.
	if out, _ := rig.slide(t, rig.owner, "2"); out.State != "pending" || out.Version != "3" || out.RetryAfterMS == 0 {
		t.Fatalf("before the first: %+v", out)
	}
	rig.work(t)
	if out, first := rig.slide(t, rig.owner, "1"); out.State != "ready" || out.Kind != "presentation" || first.Slides != len(places) || first.Hidden != hidden || first.Width != 40 {
		t.Fatalf("first: %+v %+v", out, first)
	}
	if out, _ := rig.slide(t, rig.owner, "2"); out.State != "pending" {
		t.Fatalf("second: %+v", out)
	}
	// The card's picture is another one, and it goes first.
	if _, out := rig.doc(t, rig.owner); out.State != "pending" {
		t.Fatalf("card: %+v", out)
	}
	rig.work(t)
	if out, _ := rig.slide(t, rig.owner, "2"); out.State != "ready" || strings.Join(drawn, " ") != "0 0 1" {
		t.Fatalf("second: %+v, drawn %q", out, drawn)
	}
	if _, out := rig.doc(t, rig.owner); out.State != "ready" || strings.Contains(string(out.Body), "slides") {
		t.Fatalf("card: %+v", out)
	}
	for _, number := range []string{"0", "-1", "x", "201", "99"} {
		if out, _ := rig.slide(t, rig.owner, number); out.State != "unsupported" || out.Body != nil {
			t.Errorf("slide %s: %+v", number, out)
		}
	}
	// Someone who reads the shared version only keeps the card's picture.
	reader := craftNativePreviewPeer(t, rig.pagesTransferRig, "read")
	mustExec(t, rig.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES('native-doc','user',?,'read',?)`, UserFromContext(reader).ID, rig.userID)
	if out, _ := rig.slide(t, reader, "1"); out.State != "unsupported" || out.Body != nil || out.Version != "" {
		t.Fatalf("reader: %+v", out)
	}
	if len(rig.d.previews.queue) != 0 {
		t.Fatal("a refused slide is being drawn")
	}
	rows := func() (n int) {
		t.Helper()
		if err := rig.d.previews.sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := rig.db.QueryRow(`SELECT count(*) FROM content_previews WHERE renderer LIKE '%/slide-%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	if n := rows(); n != 2 {
		t.Fatalf("%d slides after a sweep", n)
	}
	save(3, tc.file(t, 50))
	if n := rows(); n != 0 {
		t.Fatalf("%d slides of an earlier version", n)
	}
}

func TestSlidesAreOnlyForPresentations(t *testing.T) {
	for _, tc := range picturePreviewCases {
		if tc.app == craftapps.Deck {
			continue
		}
		rig := newPicturePreviewRig(t, tc)
		if out, _ := rig.slide(t, rig.owner, "1"); out.State != "unsupported" || len(rig.d.previews.queue) != 0 {
			t.Errorf("%s: %+v", tc.kind, out)
		}
	}
}
