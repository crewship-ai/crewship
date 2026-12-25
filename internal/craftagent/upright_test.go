package craftagent

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
			if orientation == 1 && !bytes.Equal(p.Data[2:], file[4+binary.BigEndian.Uint16(file[4:]):]) {
				t.Errorf("%d: upright image data changed", orientation)
			}
			if bytes.Contains(p.Data, []byte("Exif")) || cleanJPEG(p.Data).orientation != 1 {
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
	if _, err := uprightJPEG(t.Context(), cleanJPEG(file), 100); err == nil {
		t.Error("larger than the limit")
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	turning <- struct{}{}
	_, err := uprightJPEG(stopped, cleanJPEG(file), MaxPictureBytes)
	<-turning
	if err == nil {
		t.Error("a stopped call went on")
	}
	// Notes that make no sense leave the photo as it is.
	for name, b := range map[string][]byte{"cut": file[:24], "none": []byte("\xff\xd8\xff\xda"), "png": []byte("\x89PNG\r\n"), "empty": nil, "nine": phonePhoto(t, 8, 8, "MM", 9), "zero": phonePhoto(t, 8, 8, "II", 0)} {
		if o := cleanJPEG(b).orientation; o > 1 {
			t.Errorf("%s: %d", name, o)
		}
	}
	for _, size := range [][2]int{{33, 17}, {1, 1}, {7, 40}} {
		odd := phonePhoto(t, size[0], size[1], "MM", 8)
		out, err := uprightJPEG(t.Context(), cleanJPEG(odd), MaxPictureBytes)
		if err != nil {
			t.Fatal(err)
		}
		if c, err := jpeg.DecodeConfig(bytes.NewReader(out)); err != nil || c.Width != size[1] || c.Height != size[0] {
			t.Errorf("%v: %+v %v", size, c, err)
		}
	}
}

func jpegSegment(marker byte, data []byte) []byte {
	return append(binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(len(data)+2)), data...)
}

func readPhoto(t *testing.T, data []byte) ([]byte, error) {
	t.Helper()
	original := bytes.Clone(data)
	ctx := EngineScoped{Files: func(context.Context, string, int64) ([]byte, error) { return data, nil }}.ctx(t.Context())
	got, err := ReadPictures(ctx, []string{"photo"})
	if !bytes.Equal(data, original) {
		t.Fatal("source changed")
	}
	if err != nil {
		return nil, err
	}
	return got[0].Data, nil
}

func TestPrivatePhotoMetadata(t *testing.T) {
	for _, orientation := range []byte{1, 6} {
		file := phonePhoto(t, 64, 32, "MM", orientation)
		// Add an EXIF GPS pointer to the orientation directory.
		end := 4 + int(binary.BigEndian.Uint16(file[4:]))
		exif := bytes.Clone(file[6:end])
		binary.BigEndian.PutUint16(exif[14:], 2)
		// GPSInfo at TIFF offset 38, with GPSLatitudeRef and GPSLatitude.
		exif = append(exif, "\x88\x25\x00\x04\x00\x00\x00\x01\x00\x00\x00\x26\x00\x00\x00\x00"...)
		exif = append(exif, "\x00\x02\x00\x01\x00\x02\x00\x00\x00\x02N\x00\x00\x00"...)
		exif = append(exif, "\x00\x02\x00\x05\x00\x00\x00\x03\x00\x00\x00\x44\x00\x00\x00\x00"...)
		for _, value := range []uint32{45, 1, 23, 1, 12, 1} {
			exif = binary.BigEndian.AppendUint32(exif, value)
		}
		source := jpegSegment(0xe1, exif)
		source = append(source, jpegSegment(0xe1, []byte("http://ns.adobe.com/xap/1.0/\x00GPS-private"))...)
		source = append(source, file[end:len(file)-2]...)
		source = append(source, jpegSegment(0xed, []byte("Photoshop 3.0\x00GPS-private"))...)
		source = append(source, 0xff, 0xd9)
		got, err := readPhoto(t, append([]byte{0xff, 0xd8}, source...))
		if err != nil || bytes.Contains(got, []byte("Exif")) || bytes.Contains(got, []byte("GPS-private")) || !bytes.Contains(got, []byte("ICC_PROFILE")) {
			t.Fatalf("orientation %d: metadata or profile incorrect: %v", orientation, err)
		}
		if orientation == 1 && !bytes.Equal(got[2:], file[end:]) {
			t.Fatal("upright JPEG was recompressed")
		}
		if cfg, err := jpeg.DecodeConfig(bytes.NewReader(got)); err != nil || (cfg.Width == 32) != (orientation == 6) {
			t.Fatalf("wrong orientation: %v %v", cfg, err)
		}
	}
}

func TestDamagedPhotoMetadata(t *testing.T) {
	file := phonePhoto(t, 64, 32, "MM", 6)
	for name, b := range map[string][]byte{
		"missing ICC part":       bytes.Replace(file, []byte("\x01\x01profile"), []byte("\x01\x02profile"), 1),
		"bad ICC index":          bytes.Replace(file, []byte("\x01\x01profile"), []byte("\x00\x01profile"), 1),
		"truncated EXIF segment": append(bytes.Clone(file[:12]), 0xff, 0xd9),
	} {
		if _, err := readPhoto(t, b); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	end := 4 + int(binary.BigEndian.Uint16(file[4:]))
	for _, bad := range []string{"Exif\x00\x00MM", "Exif\x00\x00II\x2a\x00\xff\xff\xff\xff", "Exif\x00\x00XX" + string(file[14:end])} {
		src := append([]byte{0xff, 0xd8}, jpegSegment(0xe1, []byte(bad))...)
		got, err := readPhoto(t, append(src, file[end:]...))
		if err != nil || !bytes.Equal(got, append([]byte{0xff, 0xd8}, file[end:]...)) {
			t.Errorf("broken EXIF was retained or used: %v", err)
		}
	}
}

func TestRemovePNGMetadata(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	src := bytes.Clone(buf.Bytes()[:33])
	for _, name := range []string{"eXIf", "iTXt", "zTXt", "tEXt", "prIv", "vpAg"} {
		body := []byte(name + "GPS-private")
		src = binary.BigEndian.AppendUint32(src, uint32(len(body)-4))
		src = append(src, body...)
		src = binary.BigEndian.AppendUint32(src, crc32.ChecksumIEEE(body))
	}
	src = append(src, buf.Bytes()[33:]...)
	got, err := readPhoto(t, src)
	if err != nil || !bytes.Equal(got, buf.Bytes()) {
		t.Fatalf("PNG not cleaned losslessly: %v", err)
	}
	src[42] ^= 1
	if _, err := readPhoto(t, src); err == nil {
		t.Error("invalid metadata checksum accepted")
	}
}

func TestRejectUnknownCriticalPNGChunkWithValidCRC(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 4, 3))); err != nil {
		t.Fatal(err)
	}
	// Insert the same private chunk immediately after IHDR. Only its critical
	// bit differs, and each variant carries its own valid checksum.
	withChunk := func(name string) []byte {
		body := []byte(name + "payload")
		src := binary.BigEndian.AppendUint32(bytes.Clone(buf.Bytes()[:33]), uint32(len(body)-4))
		src = append(src, body...)
		src = binary.BigEndian.AppendUint32(src, crc32.ChecksumIEEE(body))
		return append(src, buf.Bytes()[33:]...)
	}
	if got, err := readPhoto(t, withChunk("vpAg")); err != nil || !bytes.Equal(got, buf.Bytes()) {
		t.Fatalf("ancillary chunk should be stripped: %v", err)
	}
	if _, err := readPhoto(t, withChunk("VpAg")); err == nil || AsRefusal(err).Reason != ReasonInvalid {
		t.Fatalf("expected rejection of unknown critical chunk, got %v", err)
	}
}

func TestPicturesBudgetCountsOriginalBytes(t *testing.T) {
	// Fill an upright JPEG to 5 MiB, then add 4 MiB of removable APP1.
	file := phonePhoto(t, 64, 32, "MM", 1)
	clean := cleanJPEG(file).data
	src := make([]byte, 0, 9<<20)
	src = append(src, clean[:2]...)
	// Use legal fill bytes before the end marker for the retained bytes.
	for range 64 {
		src = append(src, jpegSegment(0xe1, make([]byte, (1<<16)-4))...)
	}
	src = append(src, clean[2:len(clean)-2]...)
	src = append(src, bytes.Repeat([]byte{0xff}, (5<<20)-len(clean))...)
	src = append(src, 0xff, 0xd9)
	if len(src) != 9<<20 || len(cleanJPEG(src).data) != 5<<20 {
		t.Fatal("bad fixture")
	}
	var limits []int64
	ctx := EngineScoped{Files: func(_ context.Context, _ string, limit int64) ([]byte, error) {
		limits = append(limits, limit)
		return src, nil
	}}.ctx(t.Context())
	if _, err := ReadPictures(ctx, []string{"a", "b", "c"}); err == nil || len(limits) != 3 || limits[2] != 6<<20 {
		t.Errorf("three 9 MiB sources: limits %v, error %v", limits, err)
	}
}

func TestOnlyRenderingJPEGSegmentsSurvive(t *testing.T) {
	file := phonePhoto(t, 64, 32, "MM", 1)
	end := 4 + int(binary.BigEndian.Uint16(file[4:]))
	jfif := []byte("JFIF\x00\x01\x02\x00\x00\x01\x00\x01")
	src := append([]byte{0xff, 0xd8}, jpegSegment(0xe0, append(jfif, 1, 1, 'G', 'P', 'S'))...)
	for marker := byte(0xe0); marker <= 0xef; marker++ {
		src = append(src, jpegSegment(marker, []byte("private camera data"))...)
	}
	src = append(src, jpegSegment(0xe2, []byte("MPF\x00second picture"))...)
	src = append(src, jpegSegment(0xfe, []byte("private comment"))...)
	src = append(src, file[2:]...)
	src = append(src, phonePhoto(t, 16, 16, "II", 6)...)
	got, err := readPhoto(t, src)
	want := append([]byte{0xff, 0xd8}, jpegSegment(0xe0, append(jfif, 0, 0))...)
	want = append(want, file[end:]...)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("expected only JFIF, ICC and original image data, got %d bytes, want %d: %v", len(got), len(want), err)
	}
}

func TestAdobeCMYKColorsSurvive(t *testing.T) {
	root, err := exec.CommandContext(t.Context(), "go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(root)), "src", "image", "testdata", "video-001.cmyk.jpeg"))
	if err != nil {
		t.Fatal(err)
	}
	src := append([]byte{0xff, 0xd8}, jpegSegment(0xec, []byte("camera location"))...)
	got, err := readPhoto(t, append(src, file[2:]...))
	if err != nil || !bytes.Contains(got, []byte("Adobe")) || bytes.Contains(got, []byte("camera location")) {
		t.Fatalf("unexpected Adobe JPEG metadata: %v", err)
	}
	pixels := func(b []byte) []byte {
		m, err := jpeg.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		return m.(*image.CMYK).Pix
	}
	if !bytes.Equal(pixels(file), pixels(got)) {
		t.Fatal("CMYK pixels changed")
	}
}
