package craftagent

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

func TestReadPicturesChecksWhatAFileIs(t *testing.T) {
	var p, j bytes.Buffer
	if png.Encode(&p, image.NewGray(image.Rect(0, 0, 30, 20))) != nil || jpeg.Encode(&j, image.NewGray(image.Rect(0, 0, 8, 9)), nil) != nil {
		t.Fatal("not encoded")
	}
	sized := func(w, h uint32) []byte { // a whole file whose header claims the size
		raw := bytes.Clone(p.Bytes())
		binary.BigEndian.PutUint32(raw[16:], w)
		binary.BigEndian.PutUint32(raw[20:], h)
		binary.BigEndian.PutUint32(raw[29:], crc32.ChecksumIEEE(raw[12:29]))
		return raw
	}
	bent := bytes.Clone(p.Bytes())
	bent[45] ^= 1
	files := map[string][]byte{
		"png": p.Bytes(), "jpg": j.Bytes(), "short": p.Bytes()[:p.Len()-20], "bent": bent, "short.jpg": j.Bytes()[:j.Len()-2],
		"half": sized(8000, 4000), "pixel": sized(1, 1),
		"large": sized(7000, 7000), "huge": sized(50000, 50000), "svg": []byte("<svg/>"), "logo.png": []byte("%PDF-1.7"),
		"gif": []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"),
	}
	ctx := EngineScoped{Files: func(_ context.Context, source string, limit int64) ([]byte, error) {
		if b, ok := files[source]; ok && int64(len(b)) <= limit {
			return b, nil
		}
		return nil, Refuse(ReasonSource, nil)
	}}.ctx(t.Context())

	got, err := ReadPictures(ctx, []string{"png", "", "jpg"})
	if err != nil || len(got) != 3 || got[0].Width != 30 || got[0].Height != 20 || got[1].Data != nil || got[2].Height != 9 || !bytes.Equal(got[2].Data, j.Bytes()) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := ReadPictures(ctx, []string{"half", "half"}); err != nil {
		t.Fatalf("64,000,000 pixels should fit: %v", err)
	}
	for sources, want := range map[string]string{
		"short": "cut short", "bent": "damaged", "short.jpg": "cut short", "svg": "Convert it", "logo.png": "Convert it", "gif": "Convert it",
		"huge": "Make it smaller", "large large": "together", "half half pixel": "64 million",
	} {
		_, err := ReadPictures(ctx, strings.Fields(sources))
		if r := AsRefusal(err); err == nil || r.Reason != ReasonInvalid || !strings.Contains(fmt.Sprint(r.Detail), want) {
			t.Errorf("%s: %+v", sources, err)
		}
	}
	if _, err := ReadPictures(ctx, []string{"none"}); err == nil || AsRefusal(err).Reason != ReasonSource {
		t.Errorf("%v", err)
	}
	if _, err := ReadPictures(t.Context(), []string{"png"}); err == nil {
		t.Error("read without the host")
	}
}

// A photo that lies on its side in its file is told to the agent, once.
func TestATurnedPhotoIsToldInTheAnswer(t *testing.T) {
	exif := func(order string, orientation byte) []byte {
		value, count, tag, size, first, one := "\x00"+string(orientation)+"\x00\x00", "\x00\x01", "\x01\x12\x00\x03", "\x00\x00\x00\x01", "\x00\x00\x00\x08", "\x00\x2a"
		if order == "II" {
			value, count, tag, size, first, one = string(orientation)+"\x00\x00\x00", "\x01\x00", "\x12\x01\x03\x00", "\x01\x00\x00\x00", "\x08\x00\x00\x00", "\x2a\x00"
		}
		body := "Exif\x00\x00" + order + one + first + count + tag + size + value
		return []byte("\xff\xd8\xff\xe1\x00" + string(rune(len(body)+2)) + body + "\xff\xda")
	}
	for name, c := range map[string]struct {
		file   []byte
		turned bool
	}{
		"big endian": {exif("MM", 6), true}, "little endian": {exif("II", 8), true}, "upright": {exif("MM", 1), false},
		"none": {[]byte("\xff\xd8\xff\xda"), false}, "cut": {exif("MM", 6)[:24], false}, "png": {[]byte("\x89PNG\r\n"), false}, "empty": {nil, false},
	} {
		s := EngineScoped{Files: func(context.Context, string, int64) ([]byte, error) { return c.file, nil }}
		ctx, note := s.noting(t.Context())
		for range 2 {
			if _, err := ReadFile(ctx, "/crew/shared/a.jpg", 1); err != nil {
				t.Fatal(err)
			}
		}
		var out Candidate
		note(&out)
		if len(out.Files) != 1 || (len(out.Warnings) == 1) != c.turned || len(out.Warnings) > 1 {
			t.Errorf("%s: %+v", name, out)
		}
	}
}
