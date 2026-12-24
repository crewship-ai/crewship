package craftagent

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

// phonePhoto is a w × h photo: red left, blue right, its upper half darker,
// with an orientation note and a colour profile.
func phonePhoto(t *testing.T, w, h int, order string, orientation byte) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := range w {
		for y := range h {
			c := color.RGBA{240, 0, 0, 255}
			if x >= w/2 {
				c = color.RGBA{0, 0, 240, 255}
			}
			if y < h/2 {
				c.R, c.B = c.R/2, c.B/2
			}
			m.Set(x, y, c)
		}
	}
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, m, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	o := string([]byte{orientation})
	tiff := "MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00" + o + "\x00\x00"
	if order == "II" {
		tiff = "II\x2a\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00" + o + "\x00\x00\x00"
	}
	segment := func(marker byte, content string) string {
		return string([]byte{0xff, marker, 0, byte(len(content) + 2)}) + content
	}
	return []byte("\xff\xd8" + segment(0xe1, "Exif\x00\x00"+tiff) + segment(0xe2, "ICC_PROFILE\x00\x01\x01profile") + plain.String()[2:])
}

func TestAPhoneNotePutsThePhotoUpright(t *testing.T) {
	// What each corner shows, from the top left clockwise: red or blue, dark or light.
	for orientation, want := range map[byte]string{
		1: "RDBDBLRL", 2: "BDRDRLBL", 3: "BLRLRDBD", 4: "RLBLBDRD",
		5: "RDRLBLBD", 6: "RLRDBDBL", 7: "BLBDRDRL", 8: "BDBLRLRD",
	} {
		for _, order := range []string{"MM", "II"} {
			file := phonePhoto(t, 64, 32, order, orientation)
			read := func() Picture {
				ctx := EngineScoped{Files: func(context.Context, string, int64) ([]byte, error) { return file, nil }}.ctx(t.Context())
				p, err := ReadPictures(ctx, []string{"/crew/shared/photo.jpg"})
				if err != nil {
					t.Fatalf("%d: %v", orientation, err)
				}
				return p[0]
			}
			p := read()
			m, err := jpeg.Decode(bytes.NewReader(p.Data))
			if err != nil {
				t.Fatal(err)
			}
			w, h := m.Bounds().Dx(), m.Bounds().Dy()
			if w != p.Width || h != p.Height || (orientation >= 5) != (w < h) {
				t.Errorf("%d: %d × %d, said %d × %d", orientation, w, h, p.Width, p.Height)
			}
			got := ""
			for _, at := range [][2]int{{4, 4}, {w - 5, 4}, {w - 5, h - 5}, {4, h - 5}} {
				r, _, b, _ := m.At(at[0], at[1]).RGBA()
				side, light := "R", "D"
				if b > r {
					side = "B"
				}
				if max(r, b) > 180<<8 {
					light = "L"
				}
				got += side + light
			}
			if got != want {
				t.Errorf("%d %s: %s, want %s", orientation, order, got, want)
			}
			if !bytes.Contains(p.Data, []byte("ICC_PROFILE\x00\x01\x01profile")) {
				t.Errorf("%d: the colour profile is gone", orientation)
			}
			if orientation == 1 != bytes.Equal(p.Data, file) {
				t.Errorf("%d: an upright photo is kept as it is, a turned one is not", orientation)
			}
			if orientation != 1 && jpegOrientation(p.Data) != 1 {
				t.Errorf("%d: would be turned again", orientation)
			}
			if !bytes.Equal(read().Data, p.Data) {
				t.Errorf("%d: read twice, it differs", orientation)
			}
		}
	}
}

func TestATurnedPhotoKeepsToTheLimits(t *testing.T) {
	file := phonePhoto(t, 64, 32, "MM", 6)
	if _, err := uprightJPEG(t.Context(), file, 6, 100); err == nil {
		t.Error("larger than the limit")
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	turning <- struct{}{}
	_, err := uprightJPEG(stopped, file, 6, MaxPictureBytes)
	<-turning
	if err == nil {
		t.Error("a stopped call went on")
	}
	// Notes that make no sense leave the photo as it is.
	for name, b := range map[string][]byte{"cut": file[:24], "none": []byte("\xff\xd8\xff\xda"), "png": []byte("\x89PNG\r\n"), "empty": nil, "nine": phonePhoto(t, 8, 8, "MM", 9), "zero": phonePhoto(t, 8, 8, "II", 0)} {
		if o := jpegOrientation(b); o != 1 {
			t.Errorf("%s: %d", name, o)
		}
	}
	for _, size := range [][2]int{{33, 17}, {1, 1}, {7, 40}} {
		odd := phonePhoto(t, size[0], size[1], "MM", 8)
		out, err := uprightJPEG(t.Context(), odd, 8, MaxPictureBytes)
		if err != nil {
			t.Fatal(err)
		}
		if c, err := jpeg.DecodeConfig(bytes.NewReader(out)); err != nil || c.Width != size[1] || c.Height != size[0] {
			t.Errorf("%v: %+v %v", size, c, err)
		}
	}
}
