// Package photo turns a picture from a person or an agent into copies that are
// safe to show to anybody.
//
// A photo from a phone carries the place where it was taken, the device and
// the time. Nothing of the source is copied: the pixels are decoded, turned
// upright, converted to sRGB, made smaller and encoded again. Metadata,
// embedded previews and bytes behind the end of the picture have no way into
// the result.
package photo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"sync"
	"time"

	"golang.org/x/image/webp"
)

const (
	// MaxBytes and MaxPixels bound a source. 8192 x 6144 is what phones call
	// 50 megapixels.
	MaxBytes  = 32 << 20
	MaxPixels = 8192 * 6144
	// MaxLarge and MaxSmall are the longer sides of the two copies. A smaller
	// source is never enlarged.
	MaxLarge = 2560
	MaxSmall = 640

	// maxMemory bounds what decoding may need, estimated from the header.
	maxMemory   = 512 << 20
	jpegQuality = 88

	// maxPlaces are the callers that may hold a source in memory at once.
	maxPlaces = 4
)

// maxTime ends a file that is built to take long, such as a JPEG with
// thousands of passes over a large picture. It is a variable for tests.
var maxTime = time.Minute

// maxShrinkTime is the same for a copy somebody waits for and can do without.
const maxShrinkTime = 5 * time.Second

// Codes of an Error.
const (
	CodeType     = "photo_type"
	CodeHEIC     = "photo_heic"
	CodeSize     = "photo_size"
	CodePixels   = "photo_dimensions"
	CodeDamaged  = "photo_damaged"
	CodeAnimated = "photo_animated"
	CodeColors   = "photo_colors"
	CodeSlow     = "photo_slow"
	CodeBusy     = "photo_busy"
)

// Error refuses a picture. Message tells the person what to do about it.
type Error struct{ Code, Message string }

func (e *Error) Error() string { return e.Message }

func refuse(code, message string) error { return &Error{code, message} }

func damaged() error {
	return refuse(CodeDamaged, "This photo is damaged or incomplete. Save or send it again.")
}

// Image is one encoded copy.
type Image struct {
	Data []byte
	// MediaType is image/jpeg or image/png.
	MediaType     string
	Width, Height int
}

// Photo is a cleaned picture. A source of at most MaxSmall has two equal
// copies.
type Photo struct{ Large, Small Image }

// slot admits one picture at a time on the whole server, because one can need
// hundreds of megabytes while it is decoded. places bounds those that wait
// for it with their source in memory; more are refused, not queued.
var (
	slot   = make(chan struct{}, 1)
	places = make(chan struct{}, maxPlaces)
	// background is the place of work nobody waits for. It is not one of
	// places, so it never refuses a person's photo.
	background = make(chan struct{}, 1)
)

// Place is the right to clean pictures, one after another.
type Place struct {
	from chan struct{}
	once sync.Once
}

// Begin takes a place for one request with any number of pictures, or returns
// an *Error with CodeBusy. End must follow.
func Begin() (*Place, error) { return begin(places) }

// BeginBackground is Begin for work nobody waits for. There is one such place.
// Its pictures still take turns with people's, one at a time.
func BeginBackground() (*Place, error) { return begin(background) }

func begin(from chan struct{}) (*Place, error) {
	select {
	case from <- struct{}{}:
		return &Place{from: from}, nil
	default:
		return nil, refuse(CodeBusy, "The server is working on other photos. Try again in a moment.")
	}
}

// End gives the place back. Calling it again does nothing.
func (p *Place) End() { p.once.Do(func() { <-p.from }) }

// Clean returns the two copies of the JPEG, PNG or WebP picture in r, whatever
// the file is called. A JPEG stays a JPEG and a PNG stays a PNG; a WebP becomes
// a PNG when it is transparent and a JPEG otherwise. It returns an *Error for a
// picture it refuses, ctx's error when that ends, also while it waits for its
// turn, and r's own error as it is. Of r it reads at most a byte over
// MaxBytes. A place holds one picture at a time, so calls must not overlap.
func (p *Place) Clean(ctx context.Context, r io.Reader) (out *Photo, err error) {
	err = p.read(ctx, r, maxTime, func(ctx context.Context, source []byte, h header) error {
		out, err = clean(ctx, source, h)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Shrink returns one copy with its longer side at most limit, for a place that
// shows the picture small, and the size of the picture itself, upright. It
// refuses what Clean refuses, and gives up sooner. The copy is a JPEG of the
// given quality, or a PNG when it is transparent.
func (p *Place) Shrink(ctx context.Context, r io.Reader, limit, quality int) (out Image, natural image.Point, err error) {
	err = p.read(ctx, r, maxShrinkTime, func(ctx context.Context, source []byte, h header) error {
		img, err := decode(ctx, source, h)
		if err != nil {
			return err
		}
		small, err := scale(ctx, h.width, h.height, limit, pixelRows(img, h.kind == kindWebP), h.colors)
		if err != nil {
			return err
		}
		if natural = image.Pt(h.width, h.height); h.orientation >= 5 {
			natural = image.Pt(h.height, h.width)
		}
		small = upright(small, h.orientation)
		out, err = encode(ctx, small, !small.Opaque(), quality)
		return err
	})
	return out, natural, err
}

// Thumbnail returns a JPEG of at most MaxSmall and of at most most bytes, with
// transparent parts white, as paper. The source is decoded once. It refuses and
// gives up as Shrink does, and with CodeSize when no copy is small enough.
func (p *Place) Thumbnail(ctx context.Context, r io.Reader, most int) (Image, error) {
	return p.fit(ctx, r, most, maxShrinkTime, []try{{MaxSmall, 75}, {MaxSmall, 50}, {400, 50}})
}

// Readable is Thumbnail for a picture to read, as a slide: up to twice as wide,
// and narrower only when a wider one takes more than most bytes.
func (p *Place) Readable(ctx context.Context, r io.Reader, most int) (Image, error) {
	return p.readable(ctx, r, most, maxShrinkTime)
}

func (p *Place) readable(ctx context.Context, r io.Reader, most int, limit time.Duration) (Image, error) {
	return p.fit(ctx, r, most, limit, []try{{2 * MaxSmall, 75}, {2 * MaxSmall, 55}, {960, 65}, {960, 50}, {MaxSmall, 75}, {MaxSmall, 50}, {400, 50}})
}

type try struct{ side, quality int }

// fit takes the first of the tries, from the largest, that is small enough.
func (p *Place) fit(ctx context.Context, r io.Reader, most int, limit time.Duration, tries []try) (out Image, err error) {
	err = p.read(ctx, r, limit, func(ctx context.Context, source []byte, h header) error {
		img, err := decode(ctx, source, h)
		if err != nil {
			return err
		}
		small, err := scale(ctx, h.width, h.height, tries[0].side, pixelRows(img, h.kind == kindWebP), h.colors)
		if err != nil {
			return err
		}
		small = upright(small, h.orientation)
		onWhite(small)
		for _, try := range tries {
			if max(small.Rect.Dx(), small.Rect.Dy()) > try.side {
				if small, err = scale(ctx, small.Rect.Dx(), small.Rect.Dy(), try.side, pixelRows(small, false), nil); err != nil {
					return err
				}
			}
			if out, err = encode(ctx, small, false, try.quality); err != nil || len(out.Data) <= most {
				return err
			}
		}
		return refuse(CodeSize, "This picture has no copy that is small enough.")
	})
	if err != nil {
		return Image{}, err
	}
	return out, nil
}

func onWhite(m *image.NRGBA) {
	for i := 0; i < len(m.Pix); i += 4 {
		pixel := m.Pix[i : i+4 : i+4]
		alpha := int(pixel[3])
		for c := range 3 {
			pixel[c] = uint8((int(pixel[c])*alpha + 255*(255-alpha) + 127) / 255)
		}
		pixel[3] = 255
	}
}

// read admits one picture and hands it to use for at most the given time.
func (p *Place) read(ctx context.Context, r io.Reader, most time.Duration, use func(context.Context, []byte, header) error) error {
	source, err := io.ReadAll(io.LimitReader(&contextReader{ctx, r}, MaxBytes+1))
	if err != nil {
		return err
	}
	if len(source) > MaxBytes {
		return refuse(CodeSize, fmt.Sprintf("This photo is larger than %d MB. Save a smaller copy.", MaxBytes>>20))
	}
	h, err := readHeader(source)
	if err != nil {
		return err
	}
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	limited, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	err = use(limited, source, h)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case limited.Err() != nil:
		return refuse(CodeSlow, "This photo takes too long to read. Save it as a standard JPEG.")
	}
	return err
}

func clean(ctx context.Context, source []byte, h header) (*Photo, error) {
	img, err := decode(ctx, source, h)
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	large, err := scale(ctx, b.Dx(), b.Dy(), MaxLarge, pixelRows(img, h.kind == kindWebP), h.colors)
	if err != nil {
		return nil, err
	}
	large = upright(large, h.orientation)
	img = nil // the source's pixels are no longer needed
	small := large
	if max(large.Rect.Dx(), large.Rect.Dy()) > MaxSmall {
		if small, err = scale(ctx, large.Rect.Dx(), large.Rect.Dy(), MaxSmall, pixelRows(large, false), nil); err != nil {
			return nil, err
		}
	}
	asPNG := h.kind == kindPNG || !large.Opaque()
	out := &Photo{}
	if out.Large, err = encode(ctx, large, asPNG, jpegQuality); err != nil {
		return nil, err
	}
	out.Small = out.Large
	if small != large {
		out.Small, err = encode(ctx, small, asPNG, jpegQuality)
	}
	return out, err
}

// decode reads the pixels. The decoders are the standard library's and
// golang.org/x/image's; a panic in one is a damaged file, not a crash.
func decode(ctx context.Context, source []byte, h header) (img image.Image, err error) {
	defer func() {
		if recover() != nil {
			img, err = nil, damaged()
		}
	}()
	r := &contextReader{ctx, bytes.NewReader(source)}
	switch h.kind {
	case kindJPEG:
		img, err = jpeg.Decode(r)
	case kindPNG:
		img, err = png.Decode(r)
	default:
		img, err = webp.Decode(r)
	}
	var unsupportedJPEG jpeg.UnsupportedError
	var unsupportedPNG png.UnsupportedError
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.As(err, &unsupportedJPEG), errors.As(err, &unsupportedPNG):
		return nil, refuse(CodeType, "This kind of photo can't be read here. Save it as a standard JPEG.")
	case err != nil, img.Bounds().Dx() != h.width, img.Bounds().Dy() != h.height:
		return nil, damaged()
	}
	return img, nil
}

func encode(ctx context.Context, img *image.NRGBA, asPNG bool, quality int) (Image, error) {
	var buf bytes.Buffer
	out := Image{MediaType: "image/jpeg", Width: img.Rect.Dx(), Height: img.Rect.Dy()}
	w := &contextWriter{ctx, &buf}
	var err error
	if asPNG {
		out.MediaType = "image/png"
		err = png.Encode(w, img)
	} else {
		// Opaque, so the same bytes are valid without alpha.
		err = jpeg.Encode(w, &image.RGBA{Pix: img.Pix, Stride: img.Stride, Rect: img.Rect}, &jpeg.Options{Quality: quality})
	}
	out.Data = buf.Bytes()
	return out, err
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type contextWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c *contextWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(p)
}
