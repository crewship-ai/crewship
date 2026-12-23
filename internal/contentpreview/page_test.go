package contentpreview

import (
	"context"
	"errors"
	"image"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
