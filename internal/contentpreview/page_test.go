package contentpreview

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftagent/deckcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// pageEngine stands for an engine: write leaves the picture in the folder.
type pageEngine struct {
	args  []string
	seen  string
	err   error
	link  string // where a link the engine leaves behind points
	gone  bool   // with the error, nothing can be written any more
	write func(picture string) error
}

func (e *pageEngine) Application() string { return "pdfcraft" }
func (e *pageEngine) Runtime() string     { return craftengine.RuntimeProcess }
func (e *pageEngine) SHA256() string      { return strings.Repeat("a", 64) }
func (e *pageEngine) Root(string) string  { return craftengine.GuestRoot }
func (e *pageEngine) Run(_ context.Context, dir string, args []string, _, _ io.Writer) error {
	e.args = args
	document, _ := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(args[1], craftengine.GuestRoot+"/")))
	e.seen = string(document)
	if e.err != nil {
		if e.link != "" {
			if err := os.Symlink(e.link, filepath.Join(dir, "probe")); err != nil {
				return err
			}
		}
		if e.gone {
			_ = os.RemoveAll(dir)
		}
		return e.err
	}
	return e.write(filepath.Join(dir, "page.png"))
}

func TestRenderPageAsksTheEngineForTheFirstPage(t *testing.T) {
	page := testPNG(t, image.NewGray(image.Rect(0, 0, 595, 842)))
	for name, tc := range map[string]struct {
		render func(context.Context, craftengine.Engine, []byte) ([]byte, error)
		args   string
	}{
		"pdf":  {RenderPDF, "render ROOT/document.pdf --page 1 --dpi 72 --out ROOT/page.png"},
		"word": {RenderWord, "render ROOT/document.json ROOT/page.png --page 1 --scale 1"},
	} {
		e := &pageEngine{write: func(picture string) error { return os.WriteFile(picture, page, 0o600) }}
		body, err := tc.render(t.Context(), e, []byte("content"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if out, _ := testPicture(t, body); out.Height != 640 {
			t.Errorf("%s: %dx%d", name, out.Width, out.Height)
		}
		if got := strings.ReplaceAll(strings.Join(e.args, " "), craftengine.GuestRoot, "ROOT"); got != tc.args || e.seen != "content" {
			t.Errorf("%s: %q on %q", name, got, e.seen)
		}
	}
}

const decks = "../craftagent/deckcraft/testdata/"

// hideSlides hides the first n slides of a presentation.
func hideSlides(t *testing.T, deck []byte, n int) []byte {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(deck), int64(len(deck)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		for i := range n {
			if f.Name == fmt.Sprintf("ppt/slides/slide%d.xml", i+1) {
				content = bytes.Replace(content, []byte("<p:sld "), []byte(`<p:sld show="0" `), 1)
			}
		}
		part, err := w.Create(f.Name)
		if err == nil {
			_, err = part.Write(content)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestRenderPresentationDrawsTheFirstSlideThatShows(t *testing.T) {
	page := testPNG(t, image.NewGray(image.Rect(0, 0, 960, 540)))
	deck, err := os.ReadFile(decks + "animated.pptx")
	if err != nil {
		t.Fatal(err)
	}
	draw := func(data []byte) (*pageEngine, error) {
		e := &pageEngine{write: func(picture string) error { return os.WriteFile(picture, page, 0o600) }}
		_, err := RenderPresentation(t.Context(), e, data)
		return e, err
	}
	for hidden, slide := range []string{"0", "1"} {
		e, err := draw(hideSlides(t, deck, hidden))
		want := "render ROOT/document.pptx --slide " + slide + " --scale 1 ROOT/page.png"
		if got := strings.ReplaceAll(strings.Join(e.args, " "), craftengine.GuestRoot, "ROOT"); err != nil || got != want {
			t.Errorf("%d hidden: %q, %v", hidden, got, err)
		}
	}
	for name, tc := range map[string]struct {
		data []byte
		want error
	}{
		"all hidden":         {hideSlides(t, deck, 100), ErrUnsupported},
		"not a presentation": {[]byte("PK"), ErrInvalid},
		"too large":          {make([]byte, MaxSource+1), ErrTooLarge},
	} {
		if e, err := draw(tc.data); !errors.Is(err, tc.want) || e.args != nil {
			t.Errorf("%s: %v, engine ran with %q", name, err, e.args)
		}
	}
}

func TestRenderSlideCountsTheSlidesThatShow(t *testing.T) {
	page := testPNG(t, image.NewGray(image.Rect(0, 0, 1920, 1080)))
	deck, err := os.ReadFile(decks + "animated.pptx")
	if err != nil {
		t.Fatal(err)
	}
	places, _, err := deckcraft.Shown(t.Context(), deck)
	if err != nil || len(places) < 2 {
		t.Fatalf("%v %v", places, err)
	}
	draw := func(data []byte, number int) (Slide, string, error) {
		e := &pageEngine{write: func(picture string) error { return os.WriteFile(picture, page, 0o600) }}
		body, err := RenderSlide(t.Context(), e, data, number)
		var out Slide
		if err == nil {
			err = json.Unmarshal(body, &out)
		}
		return out, strings.Join(e.args, " "), err
	}
	for hidden := range 2 {
		data := hideSlides(t, deck, hidden)
		for number := 1; number <= len(places)-hidden; number++ {
			out, args, err := draw(data, number)
			if err != nil || out.Slides != len(places)-hidden || out.Hidden != hidden || out.More != 0 || out.Width != 1280 || out.Height != 720 || len(out.Content) == 0 ||
				!strings.Contains(args, fmt.Sprintf(" --slide %d --scale 2 ", number-1+hidden)) {
				t.Errorf("slide %d, %d hidden: %+v %q %v", number, hidden, out, args, err)
			}
		}
		for _, number := range []int{-1, 0, len(places) - hidden + 1} {
			if _, args, err := draw(data, number); !errors.Is(err, ErrUnsupported) || args != "" {
				t.Errorf("slide %d, %d hidden: %v, engine ran with %q", number, hidden, err, args)
			}
		}
	}
	if _, args, err := draw(hideSlides(t, deck, 100), 1); !errors.Is(err, ErrUnsupported) || args != "" {
		t.Errorf("all hidden: %v %q", err, args)
	}
	// What cannot be drawn twice as large is drawn as it is.
	page = testPNG(t, image.NewGray(image.Rect(0, 0, maxPictureSide+2, 10)))
	e := &pageEngine{}
	e.write = func(picture string) error {
		if !strings.Contains(strings.Join(e.args, " "), "--scale 2") {
			page = testPNG(t, image.NewGray(image.Rect(0, 0, 960, 540)))
		}
		return os.WriteFile(picture, page, 0o600)
	}
	body, err := RenderSlide(t.Context(), e, deck, 1)
	var out Slide
	if err != nil || json.Unmarshal(body, &out) != nil || out.Width != 960 {
		t.Errorf("a very large slide: %d wide, %v", out.Width, err)
	}
}

func TestRenderPageTellsTheFileFromTheServer(t *testing.T) {
	for name, tc := range map[string]struct {
		engine pageEngine
		want   error
	}{
		"the engine refuses the file": {pageEngine{err: craftengine.ErrRefused}, ErrInvalid},
		"the engine was killed":       {pageEngine{err: craftengine.ErrFailed}, craftengine.ErrFailed},
		"the engine cannot run":       {pageEngine{err: craftengine.ErrUnavailable}, craftengine.ErrUnavailable},
		"no picture":                  {pageEngine{write: func(string) error { return nil }}, ErrInvalid},
		"a link in its place":         {pageEngine{write: func(picture string) error { return os.Symlink(picture+".x", picture) }}, ErrInvalid},
		"too large":                   {pageEngine{write: func(picture string) error { return os.WriteFile(picture, make([]byte, maxPicture+1), 0o600) }}, ErrTooLarge},
	} {
		if _, err := RenderPDF(t.Context(), &tc.engine, []byte("content")); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RenderPDF(t.Context(), &pageEngine{err: craftengine.ErrRefused, link: outside}, []byte("content")); !errors.Is(err, ErrInvalid) {
		t.Errorf("a refused file beside a link: %v", err)
	}
	if kept, err := os.ReadFile(outside); err != nil || string(kept) != "kept" {
		t.Errorf("a link of the engine was followed: %d bytes, %v", len(kept), err)
	}
	if _, err := RenderPDF(t.Context(), &pageEngine{err: craftengine.ErrRefused, gone: true}, []byte("content")); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("no room for the picture: %v", err)
	}
	if _, err := RenderPDF(t.Context(), &pageEngine{}, make([]byte, MaxSource+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a large file: %v", err)
	}
}
