package contentpreview

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"testing"
)

func testPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func testZip(t *testing.T, name string, content []byte, extra int) []byte {
	t.Helper()
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	for range extra {
		if _, err := z.Create("images/x"); err != nil {
			t.Fatal(err)
		}
	}
	w, err := z.Create(name)
	if err == nil {
		_, err = w.Write(content)
	}
	if err = errors.Join(err, z.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func testPicture(t *testing.T, body []byte) (Picture, image.Image) {
	t.Helper()
	var out Picture
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(out.Content))
	if err != nil || out.MediaType != "image/jpeg" || img.Bounds().Dx() != out.Width || img.Bounds().Dy() != out.Height || len(body) > MaxBody {
		t.Fatalf("%s %dx%d, %d bytes: %v", out.MediaType, out.Width, out.Height, len(body), err)
	}
	return out, img
}

func TestRenderFigShowsTheSavedPicture(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 1280, 400)) // transparent
	for y := range 400 {
		for x := range 640 {
			img.Set(x, y, color.NRGBA{R: 200, A: 255})
		}
	}
	body, err := RenderFig(t.Context(), testZip(t, "thumbnail.png", testPNG(t, img), 3))
	if err != nil {
		t.Fatal(err)
	}
	out, small := testPicture(t, body)
	if out.Width != 640 || out.Height != 200 {
		t.Fatalf("%dx%d", out.Width, out.Height)
	}
	if r, g, _, _ := small.At(100, 100).RGBA(); r>>8 < 180 || g>>8 > 20 {
		t.Fatalf("the drawing's colour: %d %d", r>>8, g>>8)
	}
	if r, g, b, _ := small.At(600, 100).RGBA(); min(r, g, b)>>8 < 250 {
		t.Fatalf("transparent parts are not white: %d %d %d", r>>8, g>>8, b>>8)
	}
}

func TestAPictureAlwaysFitsItsLimit(t *testing.T) {
	noise := image.NewNRGBA(image.Rect(0, 0, 900, 900))
	random := rand.New(rand.NewPCG(1, 2))
	for i := range noise.Pix {
		noise.Pix[i] = byte(random.Uint32())
	}
	body, err := EncodePicture(t.Context(), testPNG(t, noise))
	if errors.Is(err, ErrTooLarge) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	testPicture(t, body)
}

func TestRenderFigRefusesWhatItCannotTrust(t *testing.T) {
	small := testPNG(t, image.NewNRGBA(image.Rect(0, 0, 4, 4)))
	// The end of the archive states one entry; the directory has them all.
	understated := testZip(t, "thumbnail.png", small, figEntries)
	copy(understated[len(understated)-14:], []byte{1, 0, 1, 0})
	for name, tc := range map[string]struct {
		file []byte
		want error
	}{
		"no picture":          {testZip(t, "document.json", []byte("{}"), 0), ErrUnsupported},
		"not an archive":      {[]byte("PK\x03\x04 nothing"), ErrInvalid},
		"not a PNG":           {testZip(t, "thumbnail.png", []byte("<svg onload='x'/>"), 0), ErrInvalid},
		"a damaged PNG":       {testZip(t, "thumbnail.png", small[:len(small)-20], 0), ErrInvalid},
		"too many pixels":     {testZip(t, "thumbnail.png", testPNG(t, image.NewGray(image.Rect(0, 0, maxPictureSide+1, 1))), 0), ErrTooLarge},
		"unpacks too far":     {testZip(t, "thumbnail.png", make([]byte, maxPicture+1), 0), ErrTooLarge},
		"understated entries": {understated, ErrTooLarge},
		"too many entries":    {testZip(t, "thumbnail.png", small, figEntries), ErrTooLarge},
	} {
		if _, err := RenderFig(t.Context(), tc.file); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
}
