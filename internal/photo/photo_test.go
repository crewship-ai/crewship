package photo

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"slices"
	"testing"
	"testing/iotest"
	"time"
)

// secrets must not be in any copy: the texts below and the coordinates as
// EXIF stores them.
var secrets = [][]byte{
	[]byte("Exif"), []byte("PhoneMaker"), []byte("2026:12:22"), []byte("GPSLatitude"), []byte("50.0875"), []byte("Photoshop"), []byte("a private note"),
	[]byte("ICC_PROFILE"), []byte("behind the end"), []byte("preview"), gpsLatitude, []byte("eXIf"), []byte("iTXt"), []byte("tEXt"), []byte("iCCP"),
}

// gpsLatitude is 50° 5' 15.08" as three EXIF fractions.
var gpsLatitude = []byte{0, 0, 0, 50, 0, 0, 0, 1, 0, 0, 0, 5, 0, 0, 0, 1, 0, 0, 5, 228, 0, 0, 0, 100}

// exif is a TIFF block as a phone writes it: maker, orientation, time, a GPS
// directory with a place and an embedded preview.
func exif(orientation int) []byte {
	be := binary.BigEndian
	out := []byte("MM\x00*\x00\x00\x00\x08")
	entry := func(tag, kind uint16, count, value uint32) {
		out = be.AppendUint16(out, tag)
		out = be.AppendUint16(out, kind)
		out = be.AppendUint32(out, count)
		out = be.AppendUint32(out, value)
	}
	const ifd, gps = 8 + 2 + 4*12 + 4, 100
	out = be.AppendUint16(out, 4)
	entry(0x010f, 2, 11, ifd)                    // Make
	entry(0x0112, 3, 1, uint32(orientation)<<16) // Orientation
	entry(0x0132, 2, 20, ifd+11)                 // DateTime
	entry(0x8825, 4, 1, gps)                     // GPSInfo
	out = be.AppendUint32(out, 0)
	out = append(out, "PhoneMaker\x002026:12:22 10:00:00\x00"...)
	out = append(out, make([]byte, gps-len(out))...)
	out = be.AppendUint16(out, 2)
	entry(1, 2, 2, uint32('N')<<24) // GPSLatitudeRef
	entry(2, 5, 3, gps+2+2*12+4)    // GPSLatitude
	out = be.AppendUint32(out, 0)
	out = append(out, gpsLatitude...)
	return append(out, "\xff\xd8 preview \xff\xd9"...)
}

const xmp = `<x:xmpmeta><rdf:li exif:GPSLatitude="50.0875" xmp:CreatorTool="Photoshop"/></x:xmpmeta>`

func segment(marker byte, data string) []byte {
	return append(binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(len(data)+2)), data...)
}

// withJPEG puts segments behind the start of a JPEG and bytes behind its end.
func withJPEG(b []byte, segments ...[]byte) []byte {
	out := slices.Clone(b[:2])
	for _, s := range segments {
		out = append(out, s...)
	}
	return append(append(out, b[2:]...), "behind the end 50.0875"...)
}

func pngChunk(name string, data []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	out = append(append(out, name...), data...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out[4:]))
}

// withPNG puts chunks behind the header of a PNG and bytes behind its end.
func withPNG(b []byte, chunks ...[]byte) []byte {
	const head = 8 + 25
	out := slices.Clone(b[:head])
	for _, c := range chunks {
		out = append(out, c...)
	}
	return append(append(out, b[head:]...), "behind the end 50.0875"...)
}

func webpChunk(name string, data []byte) []byte {
	out := append(binary.LittleEndian.AppendUint32([]byte(name), uint32(len(data))), data...)
	if len(data)%2 == 1 {
		out = append(out, 0)
	}
	return out
}

func webpFile(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
}

func vp8x(flags byte, w, h int) []byte {
	return webpChunk("VP8X", []byte{flags, 0, 0, 0, byte(w - 1), byte((w - 1) >> 8), byte((w - 1) >> 16), byte(h - 1), byte((h - 1) >> 8), byte((h - 1) >> 16)})
}

func sample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func asJPEG(t testing.TB, m image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func asPNG(t testing.TB, m image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func filled(w, h int, at func(x, y int) color.NRGBA) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			m.SetNRGBA(x, y, at(x, y))
		}
	}
	return m
}

// corners is red, green, blue and white from the top left, clockwise.
func corners(w, h int) *image.NRGBA {
	return filled(w, h, func(x, y int) color.NRGBA {
		switch {
		case y < h/2 && x < w/2:
			return color.NRGBA{255, 0, 0, 255}
		case y < h/2:
			return color.NRGBA{0, 255, 0, 255}
		case x >= w/2:
			return color.NRGBA{0, 0, 255, 255}
		}
		return color.NRGBA{255, 255, 255, 255}
	})
}

func clean1(ctx context.Context, b []byte) (*Photo, error) {
	place, err := Begin()
	if err != nil {
		return nil, err
	}
	defer place.End()
	return place.Clean(ctx, bytes.NewReader(b))
}

func mustClean(t *testing.T, b []byte) *Photo {
	t.Helper()
	out, err := clean1(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	for _, copy := range []Image{out.Large, out.Small} {
		checkBytes(t, copy)
	}
	return out
}

// checkBytes reads the structure of a copy: only what draws the picture is
// there, nothing follows its end, and no secret is in it.
func checkBytes(t *testing.T, out Image) {
	t.Helper()
	b := out.Data
	for _, secret := range secrets {
		if bytes.Contains(b, secret) {
			t.Errorf("%s holds %q", out.MediaType, secret)
		}
	}
	m, format, err := image.Decode(bytes.NewReader(b))
	if err != nil || "image/"+format != out.MediaType || m.Bounds().Dx() != out.Width || m.Bounds().Dy() != out.Height {
		t.Fatalf("%s %dx%d: %s %v", out.MediaType, out.Width, out.Height, format, err)
	}
	if format == "png" {
		i := 8
		for i < len(b) {
			name := string(b[i+4 : i+8])
			if !slices.Contains([]string{"IHDR", "IDAT", "IEND"}, name) {
				t.Errorf("chunk %q", name)
			}
			i += 12 + int(binary.BigEndian.Uint32(b[i:]))
		}
		if i != len(b) || string(b[len(b)-8:len(b)-4]) != "IEND" {
			t.Error("bytes behind the end")
		}
		return
	}
	i := 2
	for b[i+1] != 0xda {
		if !slices.Contains([]byte{0xdb, 0xc0, 0xc4}, b[i+1]) {
			t.Errorf("segment %x", b[i+1])
		}
		i += 2 + int(binary.BigEndian.Uint16(b[i+2:]))
	}
	if end := i + bytes.Index(b[i:], []byte{0xff, 0xd9}); end != len(b)-2 {
		t.Errorf("the picture ends at %d of %d", end, len(b))
	}
}

func pixels(t *testing.T, out Image) image.Image {
	t.Helper()
	m, _, err := image.Decode(bytes.NewReader(out.Data))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func near(got color.Color, want color.NRGBA, tolerance int) bool {
	c := color.NRGBAModel.Convert(got).(color.NRGBA)
	for _, d := range []int{int(c.R) - int(want.R), int(c.G) - int(want.G), int(c.B) - int(want.B), int(c.A) - int(want.A)} {
		if d > tolerance || d < -tolerance {
			return false
		}
	}
	return true
}

func code(err error) string {
	var refused *Error
	if errors.As(err, &refused) {
		return refused.Code
	}
	return ""
}

func TestCleanDropsWhereThePhotoWasTaken(t *testing.T) {
	picture := corners(80, 60)
	itxt := append([]byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00"), xmp...)
	lossy := sample(t, "blue-purple-pink.lossy.webp")
	for name, tc := range map[string]struct {
		source    []byte
		mediaType string
	}{
		"jpeg": {withJPEG(asJPEG(t, picture), segment(0xe1, "Exif\x00\x00"+string(exif(1))), segment(0xe1, "http://ns.adobe.com/xap/1.0/\x00"+xmp),
			segment(0xed, "Photoshop 3.0\x008BIM\x04\x04\x00\x00\x00\x00\x00\x00 a private note"), segment(0xfe, "a private note")), "image/jpeg"},
		"png":  {withPNG(asPNG(t, picture), pngChunk("eXIf", exif(1)), pngChunk("iTXt", itxt), pngChunk("tEXt", []byte("Comment\x00a private note"))), "image/png"},
		"webp": {append(webpFile(vp8x(0x0c, 150, 100), lossy[12:], webpChunk("EXIF", exif(1)), webpChunk("XMP ", []byte(xmp))), "behind the end 50.0875"...), "image/jpeg"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, secret := range [][]byte{gpsLatitude, []byte("50.0875"), []byte("behind the end")} {
				if !bytes.Contains(tc.source, secret) {
					t.Fatalf("the source has no %q", secret)
				}
			}
			if out := mustClean(t, tc.source); out.Large.MediaType != tc.mediaType {
				t.Fatalf("became %s", out.Large.MediaType)
			}
		})
	}
}

// What a person sees must not change: top left stays top left.
func TestCleanTurnsUpright(t *testing.T) {
	red, green, blue, white := color.NRGBA{255, 0, 0, 255}, color.NRGBA{0, 255, 0, 255}, color.NRGBA{0, 0, 255, 255}, color.NRGBA{255, 255, 255, 255}
	// The corners of the upright picture, clockwise from the top left.
	want := [][4]color.NRGBA{
		1: {red, green, blue, white}, 2: {green, red, white, blue}, 3: {blue, white, red, green}, 4: {white, blue, green, red},
		5: {red, white, blue, green}, 6: {white, red, green, blue}, 7: {blue, green, red, white}, 8: {green, blue, white, red},
	}
	picture := corners(80, 48)
	for orientation := 1; orientation <= 8; orientation++ {
		for name, source := range map[string][]byte{
			"jpeg": withJPEG(asJPEG(t, picture), segment(0xe1, "Exif\x00\x00"+string(exif(orientation)))),
			"png":  withPNG(asPNG(t, picture), pngChunk("eXIf", exif(orientation))),
		} {
			out := mustClean(t, source).Large
			w, h := 80, 48
			if orientation >= 5 {
				w, h = h, w
			}
			if out.Width != w || out.Height != h {
				t.Fatalf("%s %d: %dx%d", name, orientation, out.Width, out.Height)
			}
			m := pixels(t, out)
			for i, at := range []image.Point{{8, 8}, {w - 9, 8}, {w - 9, h - 9}, {8, h - 9}} {
				if !near(m.At(at.X, at.Y), want[orientation][i], 12) {
					t.Errorf("%s %d: corner %d is %v", name, orientation, i, m.At(at.X, at.Y))
				}
			}
		}
	}
	// WebP keeps EXIF behind the picture. 150x100 becomes 100x150.
	source := webpFile(vp8x(8, 150, 100), sample(t, "blue-purple-pink.lossy.webp")[12:], webpChunk("EXIF", append([]byte("Exif\x00\x00"), exif(6)...)))
	if out := mustClean(t, source).Large; out.Width != 100 || out.Height != 150 {
		t.Fatalf("webp: %dx%d", out.Width, out.Height)
	}
}

// profile is a matrix profile with sRGB's curve.
func profile(primaries [3][3]float64) []byte {
	be := binary.BigEndian
	fix := func(v float64) uint32 { return uint32(int32(math.Round(v * 65536))) }
	out := make([]byte, 128)
	copy(out[16:], "RGB XYZ ")
	copy(out[36:], "acsp")
	out = be.AppendUint32(out, 6)
	at := uint32(128 + 4 + 6*12)
	var data []byte
	for i, name := range []string{"rXYZ", "gXYZ", "bXYZ"} {
		out = be.AppendUint32(append(out, name...), at+uint32(len(data)))
		out = be.AppendUint32(out, 20)
		data = append(data, "XYZ \x00\x00\x00\x00"...)
		for _, v := range primaries[i] {
			data = be.AppendUint32(data, fix(v))
		}
	}
	for _, name := range []string{"rTRC", "gTRC", "bTRC"} {
		out = be.AppendUint32(append(out, name...), at+uint32(len(data)))
		out = be.AppendUint32(out, 32)
	}
	data = append(data, "para\x00\x00\x00\x00\x00\x03\x00\x00"...)
	for _, v := range []float64{2.4, 1 / 1.055, 0.055 / 1.055, 1 / 12.92, 0.04045} {
		data = be.AppendUint32(data, fix(v))
	}
	return append(out, data...)
}

func TestCleanKeepsColours(t *testing.T) {
	p3 := profile([3][3]float64{{0.51512, 0.2412, -0.00105}, {0.29198, 0.69225, 0.04189}, {0.1571, 0.06657, 0.78407}})
	srgb := profile([3][3]float64{{0.43607, 0.22249, 0.01392}, {0.38515, 0.71687, 0.09708}, {0.14307, 0.06061, 0.7141}})
	var packed bytes.Buffer
	z := zlib.NewWriter(&packed)
	_, _ = z.Write(p3)
	_ = z.Close()
	icc := func(p []byte) []byte { return segment(0xe2, "ICC_PROFILE\x00\x01\x01"+string(p)) }
	one := func(c color.NRGBA) image.Image { return filled(32, 32, func(int, int) color.NRGBA { return c }) }
	// The values of the same colours in sRGB, from the CSS Color 4 formulas.
	mild, inSRGB := color.NRGBA{180, 100, 60, 255}, color.NRGBA{193, 95, 49, 255}
	red, clipped := color.NRGBA{255, 0, 0, 255}, color.NRGBA{255, 0, 0, 255}
	for name, tc := range map[string]struct {
		source []byte
		want   color.NRGBA
	}{
		"P3 in a JPEG":              {withJPEG(asJPEG(t, one(mild)), icc(p3)), inSRGB},
		"P3 in two parts":           {withJPEG(asJPEG(t, one(mild)), segment(0xe2, "ICC_PROFILE\x00\x02\x02"+string(p3[200:])), segment(0xe2, "ICC_PROFILE\x00\x01\x02"+string(p3[:200]))), inSRGB},
		"P3 in a PNG":               {withPNG(asPNG(t, one(mild)), pngChunk("iCCP", append([]byte("Display P3\x00\x00"), packed.Bytes()...))), inSRGB},
		"P3 named in a PNG":         {withPNG(asPNG(t, one(mild)), pngChunk("cICP", []byte{12, 13, 0, 1})), inSRGB},
		"P3 red is out of sRGB":     {withJPEG(asJPEG(t, one(red)), icc(p3)), clipped},
		"P3 grey stays grey":        {withPNG(asPNG(t, one(color.NRGBA{128, 128, 128, 255})), pngChunk("cICP", []byte{12, 13, 0, 1})), color.NRGBA{128, 128, 128, 255}},
		"sRGB profile":              {withJPEG(asJPEG(t, one(mild)), icc(srgb)), mild},
		"no profile":                {asJPEG(t, one(mild)), mild},
		"broken profile is ignored": {withJPEG(asJPEG(t, one(mild)), icc(p3[:150])), mild},
	} {
		if m := pixels(t, mustClean(t, tc.source).Large); !near(m.At(16, 16), tc.want, 2) {
			t.Errorf("%s: %v, want %v", name, m.At(16, 16), tc.want)
		}
	}

	// Without a profile a PNG that needs no smaller copy keeps every value.
	all := filled(256, 3, func(x, y int) color.NRGBA { return color.NRGBA{uint8(x), uint8(255 - x), uint8(x * (y + 1)), 255} })
	m := pixels(t, mustClean(t, asPNG(t, all)).Large)
	for y := range 3 {
		for x := range 256 {
			if !near(m.At(x, y), all.NRGBAAt(x, y), 0) {
				t.Fatalf("%d,%d: %v became %v", x, y, all.At(x, y), m.At(x, y))
			}
		}
	}

	// The same picture as lossy and lossless WebP has the same colours.
	mean := func(name string) (sum [3]float64) {
		m := pixels(t, mustClean(t, sample(t, name)).Large)
		for y := range m.Bounds().Dy() {
			for x := range m.Bounds().Dx() {
				r, g, b, _ := m.At(x, y).RGBA()
				sum[0], sum[1], sum[2] = sum[0]+float64(r)/257/15000, sum[1]+float64(g)/257/15000, sum[2]+float64(b)/257/15000
			}
		}
		return sum
	}
	lossy, lossless := mean("blue-purple-pink.lossy.webp"), mean("blue-purple-pink.lossless.webp")
	for i := range lossy {
		if math.Abs(lossy[i]-lossless[i]) > 1 {
			t.Errorf("lossy %v, lossless %v", lossy, lossless)
		}
	}
}

func TestCleanMakesTwoSizes(t *testing.T) {
	stripes := func(w, h int) image.Image {
		return filled(w, h, func(x, _ int) color.NRGBA {
			if x%2 == 0 {
				return color.NRGBA{255, 255, 255, 255}
			}
			return color.NRGBA{0, 0, 0, 255}
		})
	}
	for name, tc := range map[string]struct{ w, h, lw, lh, sw, sh int }{
		"wide": {5120, 40, 2560, 20, 640, 5}, "tall": {30, 3000, 26, 2560, 7, 640}, "middle": {1000, 500, 1000, 500, 640, 320},
		"small stays": {300, 200, 300, 200, 300, 200}, "a line": {1, 9000, 1, 2560, 1, 640},
	} {
		out := mustClean(t, asPNG(t, stripes(tc.w, tc.h)))
		if got := [4]int{out.Large.Width, out.Large.Height, out.Small.Width, out.Small.Height}; got != [4]int{tc.lw, tc.lh, tc.sw, tc.sh} {
			t.Errorf("%s: %v", name, got)
		}
	}
	// Half the light is 188 in sRGB, not 128: fine detail keeps its brightness.
	m := pixels(t, mustClean(t, asPNG(t, stripes(5120, 40))).Large)
	if !near(m.At(1000, 10), color.NRGBA{188, 188, 188, 255}, 1) {
		t.Errorf("stripes became %v", m.At(1000, 10))
	}
}

func TestCleanKeepsTransparency(t *testing.T) {
	logo := filled(1000, 1000, func(x, _ int) color.NRGBA {
		if x < 501 {
			return color.NRGBA{200, 30, 30, 255}
		}
		return color.NRGBA{0, 255, 0, 0} // a colour nobody sees
	})
	out := mustClean(t, asPNG(t, logo))
	small := pixels(t, out.Small)
	if out.Small.MediaType != "image/png" || !near(small.At(100, 300), color.NRGBA{200, 30, 30, 255}, 1) || !near(small.At(600, 300), color.NRGBA{}, 0) {
		t.Fatalf("%s %v %v", out.Small.MediaType, small.At(100, 300), small.At(600, 300))
	}
	// The edge is half transparent and has no green in it.
	if edge := color.NRGBAModel.Convert(small.At(320, 300)).(color.NRGBA); edge.A < 100 || edge.A > 200 || edge.G > 35 {
		t.Fatalf("edge %v", edge)
	}
	if out := mustClean(t, sample(t, "yellow_rose.lossy-with-alpha.webp")); out.Large.MediaType != "image/png" {
		t.Fatalf("a transparent WebP became %s", out.Large.MediaType)
	}
}

// resized claims other dimensions in the header of a small file.
func resized(b []byte, at int, w, h uint16) []byte {
	b = slices.Clone(b)
	binary.BigEndian.PutUint16(b[at:], h)
	binary.BigEndian.PutUint16(b[at+2:], w)
	return b
}

func TestCleanRefuses(t *testing.T) {
	photo := asJPEG(t, corners(400, 300))
	still := asPNG(t, corners(400, 300))
	lossy := sample(t, "blue-purple-pink.lossy.webp")
	size := bytes.Index(photo, []byte{0xff, 0xc0}) + 5
	progressive := resized(photo, size, 8000, 6000)
	progressive[size-4] = 0xc2
	for i := range 3 {
		progressive[size+4+1+3*i+1] = 0x11
	}
	cmyk := segment(0xc0, "\x08\x00\x10\x00\x10\x04\x01\x11\x00\x02\x11\x00\x03\x11\x00\x04\x11\x00")
	huge := slices.Clone(still)
	binary.BigEndian.PutUint32(huge[16:], 100000)
	binary.BigEndian.PutUint32(huge[20:], 100000)
	binary.BigEndian.PutUint32(huge[29:], crc32.ChecksumIEEE(huge[12:29]))
	giant := slices.Clone(lossy)
	binary.LittleEndian.PutUint16(giant[26:], 16383)
	binary.LittleEndian.PutUint16(giant[28:], 16383)
	for name, tc := range map[string]struct {
		source []byte
		want   string
	}{
		"empty":                        {nil, CodeType},
		"text":                         {[]byte("<svg onload=alert(1)>"), CodeType},
		"GIF":                          {[]byte("GIF89a\x01\x00\x01\x00"), CodeType},
		"HEIC":                         {[]byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic"), CodeHEIC},
		"AVIF":                         {[]byte("\x00\x00\x00\x18ftypavif\x00\x00\x00\x00mif1avif"), CodeType},
		"too long a file":              {append(slices.Clone(photo), make([]byte, MaxBytes)...), CodeSize},
		"huge JPEG in a small file":    {resized(photo, size, 65535, 65535), CodePixels},
		"huge PNG in a small file":     {huge, CodePixels},
		"huge WebP in a small file":    {giant, CodePixels},
		"huge WebP under a small one":  {webpFile(vp8x(0, 150, 100), giant[12:]), CodePixels},
		"more memory than allowed":     {progressive, CodePixels},
		"canvas unlike its picture":    {webpFile(vp8x(0, 151, 100), lossy[12:]), CodeDamaged},
		"print colours":                {append(append([]byte{0xff, 0xd8}, cmyk...), segment(0xda, "")...), CodeColors},
		"animated WebP":                {webpFile(vp8x(2, 150, 100), webpChunk("ANIM", make([]byte, 6)), lossy[12:]), CodeAnimated},
		"animated PNG":                 {withPNG(still, pngChunk("acTL", make([]byte, 8))), CodeAnimated},
		"JPEG cut in its header":       {photo[:100], CodeDamaged},
		"JPEG cut in the picture":      {photo[:len(photo)*2/3], CodeDamaged},
		"JPEG without its end":         {photo[:len(photo)-2], CodeDamaged},
		"PNG cut in the picture":       {still[:len(still)*2/3], CodeDamaged},
		"PNG without its end":          {still[:len(still)-12], CodeDamaged},
		"WebP cut in the picture":      {lossy[:len(lossy)*2/3], CodeDamaged},
		"only the first bytes of each": {[]byte("\xff\xd8\xff"), CodeDamaged},
		"PNG signature":                {[]byte(pngSignature), CodeDamaged},
		"WebP signature":               {[]byte("RIFF\x04\x00\x00\x00WEBP"), CodeDamaged},
	} {
		out, err := clean1(t.Context(), tc.source)
		if out != nil || code(err) != tc.want {
			t.Errorf("%s: %q %v", name, code(err), err)
		}
	}
	// The limits themselves are let in.
	for name, h := range map[string]header{"48 megapixels from a phone": {memory: jpegMemory(8064*6048, []byte{1, 0x22, 0, 2, 0x11, 1, 3, 0x11, 1}, true)}} {
		if h.memory > maxMemory {
			t.Errorf("%s needs %d MB", name, h.memory>>20)
		}
	}
}

// Damage anywhere is an error or a picture, never a crash or a leak.
func TestCleanSurvivesDamage(t *testing.T) {
	sources := map[string][]byte{
		"jpeg": withJPEG(asJPEG(t, corners(40, 30)), segment(0xe1, "Exif\x00\x00"+string(exif(6)))),
		"png":  withPNG(asPNG(t, corners(40, 30)), pngChunk("eXIf", exif(6))),
		"webp": webpFile(vp8x(8, 150, 100), sample(t, "blue-purple-pink.lossy.webp")[12:], webpChunk("EXIF", exif(6))),
	}
	for name, source := range sources {
		for i := 0; i < len(source); i += 1 + len(source)/300 {
			for _, broken := range [][]byte{source[:i], slices.Concat(source[:i], []byte{0xff}, source[i+1:]), slices.Concat(source[:i], []byte{0}, source[i+1:])} {
				out, err := clean1(t.Context(), broken)
				if err != nil && code(err) == "" {
					t.Fatalf("%s at %d: %v", name, i, err)
				}
				if err == nil && bytes.Contains(out.Large.Data, gpsLatitude) {
					t.Fatalf("%s at %d: a place", name, i)
				}
			}
		}
	}
}

func TestCleanStops(t *testing.T) {
	source := asJPEG(t, corners(400, 300))
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if out, err := clean1(ended, source); out != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("after the end: %v", err)
	}
	// One at a time: the second waits and gives up with its own context.
	slot <- struct{}{}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := clean1(short, source); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("while waiting: %v", err)
	}
	<-slot
	// A file that takes too long is refused, and the next one gets its turn.
	normal := maxTime
	maxTime = 0
	_, err := clean1(t.Context(), source)
	maxTime = normal
	if code(err) != CodeSlow {
		t.Fatalf("too long: %v", err)
	}
	mustClean(t, source)
}

// Those that wait hold their files in memory, so there are only a few.
func TestBeginBoundsWhoWaits(t *testing.T) {
	var held []*Place
	for range maxPlaces {
		place, err := Begin()
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, place)
	}
	if _, err := Begin(); code(err) != CodeBusy {
		t.Fatalf("one more: %v", err)
	}
	held[0].End()
	held[0].End() // twice frees one place, not two
	again, err := Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Begin(); code(err) != CodeBusy {
		t.Fatalf("one more after the second end: %v", err)
	}
	again.End()
	for _, place := range held[1:] {
		place.End()
	}
	if len(places) != 0 {
		t.Fatalf("%d places left behind", len(places))
	}
	// A source that breaks is the caller's error, not a damaged photo.
	place, _ := Begin()
	defer place.End()
	if _, err := place.Clean(t.Context(), iotest.ErrReader(io.ErrUnexpectedEOF)); !errors.Is(err, io.ErrUnexpectedEOF) || code(err) != "" {
		t.Fatal(err)
	}
}

func TestShrink(t *testing.T) {
	place, err := Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer place.End()
	shrink := func(b []byte, limit int) (Image, image.Point, error) {
		return place.Shrink(t.Context(), bytes.NewReader(b), limit, 75)
	}
	opaque := filled(300, 200, func(x, y int) color.NRGBA { return color.NRGBA{uint8(x), uint8(y), 90, 255} })
	clear := filled(300, 200, func(x, y int) color.NRGBA { return color.NRGBA{uint8(x), uint8(y), 90, uint8(y)} })
	for name, tc := range map[string]struct {
		source    []byte
		limit     int
		mediaType string
		w, h      int
		natural   image.Point
	}{
		"JPEG":               {asJPEG(t, opaque), 60, "image/jpeg", 60, 40, image.Pt(300, 200)},
		"opaque PNG":         {asPNG(t, opaque), 60, "image/jpeg", 60, 40, image.Pt(300, 200)},
		"transparent PNG":    {asPNG(t, clear), 60, "image/png", 60, 40, image.Pt(300, 200)},
		"turned by a camera": {withJPEG(asJPEG(t, opaque), segment(0xe1, "Exif\x00\x00"+string(exif(6)))), 60, "image/jpeg", 40, 60, image.Pt(200, 300)},
		"small already":      {asJPEG(t, opaque), 900, "image/jpeg", 300, 200, image.Pt(300, 200)},
	} {
		out, natural, err := shrink(tc.source, tc.limit)
		if err != nil || out.MediaType != tc.mediaType || out.Width != tc.w || out.Height != tc.h || natural != tc.natural {
			t.Errorf("%s: %v, %s %dx%d of %v", name, err, out.MediaType, out.Width, out.Height, natural)
			continue
		}
		checkBytes(t, out)
	}
	if _, _, err := shrink(asJPEG(t, opaque)[:400], 60); code(err) != CodeDamaged {
		t.Errorf("a torn picture: %v", err)
	}
	large := asJPEG(t, opaque)
	if _, _, err := shrink(resized(large, bytes.Index(large, []byte{0xff, 0xc0})+5, 60000, 60000), 60); err == nil {
		t.Error("a picture of 60000 x 60000 was read")
	}
}

func TestThumbnail(t *testing.T) {
	var people []*Place
	for range maxPlaces {
		place, err := Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer place.End()
		people = append(people, place)
	}
	// Neither takes a place from the other.
	place, err := BeginBackground()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BeginBackground(); code(err) != CodeBusy {
		t.Errorf("a second place in the background: %v", err)
	}
	people[0].End()
	if again, err := Begin(); err != nil {
		t.Errorf("a person beside the background: %v", err)
	} else {
		again.End()
	}
	source := asPNG(t, filled(900, 300, func(x, y int) color.NRGBA {
		if x < 450 {
			return color.NRGBA{200, 0, 0, 255}
		}
		return color.NRGBA{}
	}))
	out, err := place.Thumbnail(t.Context(), bytes.NewReader(source), 45<<10)
	if err != nil || out.MediaType != "image/jpeg" || out.Width != MaxSmall || out.Height != 213 {
		t.Fatalf("%s %dx%d: %v", out.MediaType, out.Width, out.Height, err)
	}
	img := pixels(t, out)
	if !near(img.At(100, 100), color.NRGBA{200, 0, 0, 255}, 12) || !near(img.At(600, 100), color.NRGBA{255, 255, 255, 255}, 6) {
		t.Errorf("colours %v and %v", img.At(100, 100), img.At(600, 100))
	}
	if _, err := place.Thumbnail(t.Context(), bytes.NewReader(source), 10); code(err) != CodeSize {
		t.Errorf("no copy fits: %v", err)
	}
	// To read, it is wider, and never larger than allowed.
	if out, err = place.Readable(t.Context(), bytes.NewReader(source), 45<<10); err != nil || out.Width != 900 {
		t.Errorf("to read: %d wide, %v", out.Width, err)
	}
	noise := asPNG(t, filled(1920, 1080, func(x, y int) color.NRGBA {
		v := uint8((x*7919 ^ y*104729) >> 3)
		return color.NRGBA{v, v ^ 90, v ^ 200, 255}
	}))
	// Race instrumentation slows down every pixel of the full-size input.
	if out, err = place.readable(t.Context(), bytes.NewReader(noise), 45<<10, noisyPictureLimit); err != nil && code(err) != CodeSize || len(out.Data) > 45<<10 || out.Width == 2*MaxSmall {
		t.Errorf("a busy picture to read: %d wide, %d bytes, %v", out.Width, len(out.Data), err)
	}
	place.End()
	if place, err = BeginBackground(); err != nil {
		t.Fatal(err)
	}
	place.End()
}

func TestThumbnailTimeoutReleasesSlot(t *testing.T) {
	place, err := BeginBackground()
	if err != nil {
		t.Fatal(err)
	}
	defer place.End()
	source := asPNG(t, image.NewNRGBA(image.Rect(0, 0, 16, 16)))
	if _, err := place.readable(t.Context(), bytes.NewReader(source), 45<<10, 0); code(err) != CodeSlow {
		t.Errorf("immediate deadline: got %v, want %s", err, CodeSlow)
	}
	select {
	case slot <- struct{}{}:
		<-slot
	default:
		t.Fatal("timeout held the decoder slot")
	}
	place.End()
	next, err := BeginBackground()
	if err != nil {
		t.Fatal(err)
	}
	next.End()
}
