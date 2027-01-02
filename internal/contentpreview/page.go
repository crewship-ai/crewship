package contentpreview

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/crewship-ai/crewship/internal/craftagent/cadcraft"
	"github.com/crewship-ai/crewship/internal/craftagent/deckcraft"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// probeBytes is about as much as the picture of a page needs.
const probeBytes = 1 << 20

// probe says whether dir takes a file of that size. The engine wrote in dir
// before, so the name is one it cannot have put a link at.
func probe(dir string) error {
	f, err := os.CreateTemp(dir, "probe-")
	if err != nil {
		return err
	}
	_, err = f.Write(make([]byte, probeBytes))
	return errors.Join(err, f.Close())
}

// RenderPDF draws the first page of a PDF. The engine refuses a file with a
// password and one that does not allow its pages to be copied.
func RenderPDF(ctx context.Context, e craftengine.Engine, data []byte) ([]byte, error) {
	return renderPage(ctx, e, "document.pdf", data, func(document, picture string) []string {
		return []string{"render", document, "--page", "1", "--dpi", "72", "--out", picture}
	}, EncodePicture)
}

// RenderWord draws the first page of a Word document in its stored form.
func RenderWord(ctx context.Context, e craftengine.Engine, data []byte) ([]byte, error) {
	return renderPage(ctx, e, "document.json", data, func(document, picture string) []string {
		return []string{"render", document, picture, "--page", "1", "--scale", "1"}
	}, EncodePicture)
}

// RenderPresentation draws the first slide of a .pptx that is not hidden: a
// card is no place to show what its author hid.
func RenderPresentation(ctx context.Context, e craftengine.Engine, data []byte) ([]byte, error) {
	if len(data) > MaxSource {
		return nil, ErrTooLarge
	}
	first, err := deckcraft.FirstShown(ctx, data)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, ErrInvalid
	case first < 0:
		return nil, ErrUnsupported
	}
	return renderPage(ctx, e, "document.pptx", data, slideArgs(first, 1), EncodePicture)
}

func slideArgs(place, scale int) func(document, picture string) []string {
	return func(document, picture string) []string {
		return []string{"render", document, "--slide", strconv.Itoa(place), "--scale", strconv.Itoa(scale), picture}
	}
}

// MaxSlides is how many slides of a presentation are drawn to read it.
const MaxSlides = 200

// Slide is one slide of a presentation to read, and what else there is.
type Slide struct {
	Picture
	// Slides can be read, Hidden are left out as its author hid them, and More
	// are past MaxSlides.
	Slides int `json:"slides"`
	Hidden int `json:"hidden"`
	More   int `json:"more"`
}

// RenderSlide draws one of the slides that show when presenting, from 1.
func RenderSlide(ctx context.Context, e craftengine.Engine, data []byte, number int) ([]byte, error) {
	if len(data) > MaxSource {
		return nil, ErrTooLarge
	}
	places, hidden, err := deckcraft.Shown(ctx, data)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, ErrInvalid
	}
	out := Slide{Slides: min(len(places), MaxSlides), Hidden: hidden}
	out.More = len(places) - out.Slides
	if number < 1 || number > out.Slides {
		return nil, ErrUnsupported
	}
	// Twice the size, so that small text can be read. A slide too large for
	// that is drawn as it is.
	body, err := renderPage(ctx, e, "document.pptx", data, slideArgs(places[number-1], 2), encodeReadable)
	if errors.Is(err, ErrTooLarge) || errors.Is(err, ErrInvalid) {
		body, err = renderPage(ctx, e, "document.pptx", data, slideArgs(places[number-1], 1), encodeReadable)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &out.Picture); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// RenderCAD draws the model of a DXF drawing.
func RenderCAD(ctx context.Context, e craftengine.Engine, data []byte) ([]byte, error) {
	if len(data) > MaxSource {
		return nil, ErrTooLarge
	}
	picture, err := cadcraft.Picture(ctx, e, data)
	if errors.Is(err, cadcraft.ErrPlotSource) || errors.Is(err, craftengine.ErrRefused) {
		return nil, ErrInvalid
	}
	if err != nil {
		return nil, err
	}
	return EncodePicture(ctx, picture)
}

// renderPage runs the engine on a private copy of the document and reads the
// picture it wrote. What the engine prints is dropped: it can quote the file.
func renderPage(ctx context.Context, e craftengine.Engine, name string, data []byte, args func(document, picture string) []string, encode func(context.Context, []byte) ([]byte, error)) ([]byte, error) {
	if len(data) > MaxSource {
		return nil, ErrTooLarge
	}
	dir, err := os.MkdirTemp("", "craft-preview-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		return nil, err
	}
	root := e.Root(dir)
	if err := e.Run(ctx, dir, args(root+"/"+name, root+"/page.png"), io.Discard, io.Discard); err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, craftengine.ErrRefused):
			// An engine that could not write its picture ends the same way.
			if full := probe(dir); full != nil {
				return nil, full
			}
			return nil, ErrInvalid
		}
		return nil, err // the server's trouble, not the file's
	}
	picture := filepath.Join(dir, "page.png")
	info, err := os.Lstat(picture)
	switch {
	case err != nil || !info.Mode().IsRegular():
		return nil, ErrInvalid
	case info.Size() > maxPicture:
		return nil, ErrTooLarge
	}
	content, err := os.ReadFile(picture)
	if err != nil {
		return nil, err
	}
	return encode(ctx, content)
}
