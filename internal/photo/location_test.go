package photo

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"image"
	"image/color/palette"
	"image/gif"
	"slices"
	"strings"
	"testing"
)

// exifPlace is EXIF whose GPS directory holds these tags.
func exifPlace(tags ...uint16) []byte {
	b := append([]byte("MM\x00*"), 0, 0, 0, 8, 0, 1, 0x88, 0x25, 0, 4, 0, 0, 0, 1, 0, 0, 0, 26, 0, 0, 0, 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(tags)))
	for _, tag := range tags {
		b = append(binary.BigEndian.AppendUint16(b, tag), 0, 2, 0, 0, 0, 2, 'N', 0, 0, 0)
	}
	return append(b, 0, 0, 0, 0)
}

func iptc(record byte, text string) string {
	data := string([]byte{0x1c, 2, record, 0, byte(len(text))}) + text
	if len(data)%2 == 1 {
		data += "\x00"
	}
	return "Photoshop 3.0\x008BIM\x04\x04\x00\x00\x00\x00\x00" + string([]byte{byte(len(data))}) + data
}

// put adds parts to a file after its first bytes.
func put(file []byte, at int, parts ...[]byte) []byte {
	return slices.Concat(file[:at], slices.Concat(parts...), file[at:])
}
func inJPEG(b []byte, parts ...[]byte) []byte { return put(b, 2, parts...) }
func inPNG(b []byte, parts ...[]byte) []byte  { return put(b, 8+25, parts...) }

func packed(s string) []byte {
	var b bytes.Buffer
	w := zlib.NewWriter(&b)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return b.Bytes()
}

func animation(t *testing.T, loop int) []byte {
	t.Helper()
	frame := image.NewPaletted(image.Rect(0, 0, 9, 7), palette.Plan9)
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, &gif.GIF{Image: []*image.Paletted{frame, frame}, Delay: []int{5, 5}, LoopCount: loop}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestLocation(t *testing.T) {
	const xmp, more = "http://ns.adobe.com/xap/1.0/\x00", "http://ns.adobe.com/xmp/extension/\x00"
	place, plain := xmp+`<rdf:Description exif:GPSLatitude="50,5.25N"/>`, xmp+`<rdf:Description xmp:CreatorTool="Camera"/>`
	turned := []byte("MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00")
	jpg, png := asJPEG(t, corners(40, 30)), asPNG(t, corners(40, 30))
	webp := func(chunks ...[]byte) []byte {
		file := sample(t, "blue-purple-pink.lossy.webp")
		return webpFile(append([][]byte{file[12:]}, chunks...)...)
	}
	anim := animation(t, 0)
	inGIF := func(block string) []byte { return append(append(bytes.Clone(anim[:len(anim)-1]), block...), 0x3b) }
	heic := func(items string) []byte { return []byte("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic" + items) }

	for name, c := range map[string]struct {
		file    []byte
		found   bool
		blocked string
	}{
		"plain JPEG":             {jpg, false, ""},
		"JPEG turned":            {inJPEG(jpg, segment(0xe1, "Exif\x00\x00"+string(turned))), false, ""},
		"JPEG GPS":               {inJPEG(jpg, segment(0xe1, "Exif\x00\x00"+string(exifPlace(0, 1, 2)))), true, ""},
		"JPEG no fix":            {inJPEG(jpg, segment(0xe1, "Exif\x00\x00"+string(exifPlace(0, 7, 0x1d)))), false, ""},
		"JPEG torn EXIF":         {inJPEG(jpg, segment(0xe1, "Exif\x00\x00"+string(exifPlace(1)[:28]))), true, ""},
		"JPEG XMP place":         {inJPEG(jpg, segment(0xe1, place)), true, ""},
		"JPEG XMP plain":         {inJPEG(jpg, segment(0xe1, plain)), false, ""},
		"JPEG XMP in two parts":  {inJPEG(jpg, segment(0xe1, more+strings.Repeat("a", 40)+"exif:GPSLat"), segment(0xe1, more+strings.Repeat("a", 40)+"itude=")), true, ""},
		"JPEG city":              {inJPEG(jpg, segment(0xed, iptc(90, "Praha"))), true, ""},
		"JPEG caption":           {inJPEG(jpg, segment(0xed, iptc(120, "Beds"))), false, ""},
		"JPEG comment":           {inJPEG(jpg, segment(0xfe, "GPS 50.08 N 14.42 E")), true, ""},
		"JPEG other comment":     {inJPEG(jpg, segment(0xfe, "Made with care")), false, ""},
		"JPEG second picture":    {append(bytes.Clone(jpg), jpg...), true, ""},
		"JPEG padded":            {append(bytes.Clone(jpg), 0, 0, 0), false, ""},
		"plain PNG":              {png, false, ""},
		"PNG GPS":                {inPNG(png, pngChunk("eXIf", exifPlace(1))), true, ""},
		"PNG XMP":                {inPNG(png, pngChunk("iTXt", []byte("XML:com.adobe.xmp\x00\x00\x00\x00\x00"+place))), true, ""},
		"PNG packed XMP":         {inPNG(png, pngChunk("iTXt", append([]byte("XML:com.adobe.xmp\x00\x01\x00\x00\x00"), packed(place)...))), true, ""},
		"PNG packed text":        {inPNG(png, pngChunk("zTXt", append([]byte("Comment\x00\x00"), packed("latitude 50")...))), true, ""},
		"PNG raw profile":        {inPNG(png, pngChunk("zTXt", append([]byte("Raw profile type exif\x00\x00"), packed("x")...))), true, ""},
		"PNG software":           {inPNG(png, pngChunk("tEXt", []byte("Software\x00Editor"))), false, ""},
		"PNG and more":           {append(bytes.Clone(png), "more"...), true, ""},
		"plain WebP":             {webp(), false, ""},
		"WebP GPS":               {webp(webpChunk("EXIF", exifPlace(2))), true, ""},
		"WebP XMP":               {webp(webpChunk("XMP ", []byte(place))), true, ""},
		"WebP and more":          {append(webp(), "more"...), true, ""},
		"GIF":                    {anim, false, ""},
		"GIF once":               {animation(t, -1), false, ""},
		"GIF comment":            {inGIF("\x21\xfe\x05hello\x00"), true, CodeType},
		"GIF XMP":                {inGIF("\x21\xff\x0bXMP DataXMP\x03abc\x00"), true, CodeType},
		"GIF hidden in timing":   {inGIF("\x21\xf9\x04\x00\x00\x00\x00\x03GPS\x00"), true, CodeType},
		"GIF hidden in repeat":   {inGIF("\x21\xff\x0bNETSCAPE2.0\x03\x01\x00\x00\x03GPS\x00"), true, CodeType},
		"GIF and more":           {append(bytes.Clone(anim), "more"...), true, CodeType},
		"GIF cut short":          {anim[:len(anim)-1], true, CodeType},
		"HEIC with EXIF":         {heic("....Exif...."), true, CodeHEIC},
		"HEIC without":           {heic("....hvc1...."), false, ""},
		"TIFF with GPS":          {exifPlace(1), true, CodeType},
		"TIFF":                   {turned, false, ""},
		"print colours with GPS": {inJPEG(jpg[:2], segment(0xe1, "Exif\x00\x00"+string(exifPlace(1))), segment(0xc0, "\x08\x00\x09\x00\x09\x04\x01\x11\x00\x02\x11\x00\x03\x11\x00\x04\x11\x00"), segment(0xda, "")), true, CodeColors},
		"JPEG XL":                {[]byte("\xff\x0a\xfa\x7f"), true, CodeType},
		"JPEG XL in a box":       {[]byte("\x00\x00\x00\x0cJXL \r\n\x87\n"), true, CodeType},
		"JPEG 2000":              {[]byte("\x00\x00\x00\x0cjP  \r\n\x87\n"), true, CodeType},
		"PDF":                    {[]byte("%PDF-1.7 GPSLatitude"), false, ""},
		"empty":                  {nil, false, ""},
	} {
		found, blocked := Location(t.Context(), c.file)
		if found != c.found || code(blocked) != c.blocked {
			t.Errorf("%s: %v %v, want %v %q", name, found, blocked, c.found, c.blocked)
		}
		if len(c.file) > 0 && IsPicture(c.file[:min(16, len(c.file))]) != (name != "PDF") {
			t.Errorf("%s: wrong about being a picture", name)
		}
		// What can be cleaned has no location afterwards, and damage only stops it.
		if c.found && c.blocked == "" && !strings.HasPrefix(name, "WebP and") {
			for _, copy := range []Image{mustClean(t, c.file).Large, mustClean(t, c.file).Small} {
				if found, _ := Location(t.Context(), copy.Data); found {
					t.Errorf("%s: the cleaned copy still has one", name)
				}
			}
		}
		for i := range c.file {
			if i < 200 || i > len(c.file)-60 {
				Location(t.Context(), c.file[:i])
				torn := bytes.Clone(c.file)
				torn[i] ^= 0xff
				Location(t.Context(), torn)
			}
		}
	}
}
