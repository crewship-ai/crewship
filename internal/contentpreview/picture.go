package contentpreview

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"io"

	"github.com/crewship-ai/crewship/internal/photo"
)

// Versions of the renderers that draw a picture. A change of what one draws
// needs a new number.
const (
	CADRenderer          = "cad/1"
	FigRenderer          = "fig/1"
	PDFRenderer          = "pdf/1"
	PresentationRenderer = "presentation/1"
	WordRenderer         = "word/1"
)

const (
	// maxPicture is the largest picture taken from a file or an engine.
	maxPicture = 16 << 20
	// maxPictureSide is its longer side: 4096 pixels are A0 at 72 dpi.
	maxPictureSide = 4096
	// maxContent keeps a Picture under MaxBody once it is base64 in JSON.
	maxContent = 45 << 10
	// figThumbnail is the picture FigCraft saves inside its file.
	figThumbnail = "thumbnail.png"
	// figEntries bounds the files inside a .figcraft archive.
	figEntries = 10_000
)

// Picture is a small JPEG of a document. Its pixels are decoded and encoded
// again here, so nothing else of the file reaches the browser.
type Picture struct {
	MediaType string `json:"media_type"`
	Content   []byte `json:"content"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

// EncodePicture returns the JSON of a Picture for a PNG. Its size is read and
// checked before any pixel is decoded. Transparent parts become white, as paper.
func EncodePicture(ctx context.Context, source []byte) ([]byte, error) {
	return encodePicture(ctx, source, (*photo.Place).Thumbnail)
}

// encodeReadable is EncodePicture for a page people read, not only recognize.
func encodeReadable(ctx context.Context, source []byte) ([]byte, error) {
	return encodePicture(ctx, source, (*photo.Place).Readable)
}

func encodePicture(ctx context.Context, source []byte, copyOf func(*photo.Place, context.Context, io.Reader, int) (photo.Image, error)) ([]byte, error) {
	head, err := png.DecodeConfig(bytes.NewReader(source))
	switch {
	case err != nil || head.Width < 1 || head.Height < 1:
		return nil, ErrInvalid
	case len(source) > maxPicture || max(head.Width, head.Height) > maxPictureSide:
		return nil, ErrTooLarge
	}
	place, err := photo.BeginBackground()
	if err != nil {
		return nil, err // tried again later
	}
	defer place.End()
	small, err := copyOf(place, ctx, bytes.NewReader(source), maxContent)
	var refused *photo.Error
	switch {
	case err == nil:
		return json.Marshal(Picture{small.MediaType, small.Data, small.Width, small.Height})
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case !errors.As(err, &refused) || refused.Code == photo.CodeSlow:
		return nil, err
	case refused.Code == photo.CodeSize:
		return nil, ErrTooLarge
	}
	return nil, ErrInvalid
}

// RenderFig shows the picture a .figcraft file carries. The engine is not run:
// a file without one has no preview.
func RenderFig(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) > MaxSource {
		return nil, ErrTooLarge
	}
	// The reader takes in every entry it finds, whatever number the archive
	// states, and each costs far more memory than its bytes. So they are counted
	// first, by their mark; one that is only a part of other data counts too.
	if bytes.Count(data, []byte("PK\x01\x02")) > figEntries {
		return nil, ErrTooLarge
	}
	z, err := zip.NewReader(contextReader{ctx, bytes.NewReader(data)}, int64(len(data)))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrInvalid
	}
	for _, f := range z.File {
		if f.Name != figThumbnail {
			continue
		}
		if f.UncompressedSize64 > maxPicture {
			return nil, ErrTooLarge
		}
		r, err := f.Open()
		if err != nil {
			return nil, ErrInvalid
		}
		defer r.Close()
		picture, err := io.ReadAll(io.LimitReader(r, maxPicture+1))
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case err != nil:
			return nil, ErrInvalid
		case len(picture) > maxPicture:
			return nil, ErrTooLarge
		}
		return EncodePicture(ctx, picture)
	}
	return nil, ErrUnsupported
}
