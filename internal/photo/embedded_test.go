package photo

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
)

// pdfOf is a PDF with these streams, each a dictionary and its bytes.
func pdfOf(streams ...string) []byte {
	var b strings.Builder
	b.WriteString("%PDF-1.7\n1 0 obj\n<</Type/Catalog/Pages 2 0 R>>\nendobj\n")
	for i := 0; i+1 < len(streams); i += 2 {
		fmt.Fprintf(&b, "%d 0 obj\n<<%s/Length %d>>\nstream\n%s\nendstream\nendobj\n", 10+i, streams[i], len(streams[i+1]), streams[i+1])
	}
	return []byte(b.String() + "trailer\n<</Root 1 0 R>>\n%%EOF\n")
}

// modelOf is a 3D model with pictures as its textures.
func modelOf(kind string, pictures ...[]byte) []byte {
	views, images, data := `{"buffer":0,"byteLength":36}`, "", make([]byte, 36)
	for i, p := range pictures {
		views += fmt.Sprintf(`,{"buffer":0,"byteOffset":%d,"byteLength":%d}`, len(data), len(p))
		images += fmt.Sprintf(`,{"bufferView":%d,"mimeType":%q}`, i+1, kind)
		data = append(data, p...)
	}
	for len(data)%4 != 0 {
		data = append(data, 0)
	}
	json := fmt.Sprintf(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":%d}],"bufferViews":[%s],"images":[%s],"accessors":[{"bufferView":0,"componentType":5126,"count":3,"type":"VEC3"}],`+
		`"meshes":[{"primitives":[{"attributes":{"POSITION":0}}]}],"nodes":[{"mesh":0}],"scenes":[{"nodes":[0]}]}`, len(data), views, strings.TrimPrefix(images, ","))
	json += strings.Repeat(" ", (4-len(json)%4)%4)
	le := binary.LittleEndian
	out := le.AppendUint32([]byte("glTF"), 2)
	out = le.AppendUint32(out, uint32(28+len(json)+len(data)))
	out = append(le.AppendUint32(out, uint32(len(json))), "JSON"+json...)
	return append(append(le.AppendUint32(out, uint32(len(data))), "BIN\x00"...), data...)
}

func TestEmbedded(t *testing.T) {
	const image, xmp = "/Type/XObject/Subtype/Image/Width 40/Height 30", `<rdf:Description exif:GPSLatitude="50,5.25N"/>`
	plain := string(asJPEG(t, corners(40, 30)))
	place := string(inJPEG([]byte(plain), segment(0xe1, "Exif\x00\x00"+string(exifPlace(1, 2)))))
	page := string(packed("BT /F1 12 Tf (GPSLatitude) Tj ET"))
	for name, c := range map[string]struct {
		file []byte
		want Finding
	}{
		"PDF of text":               {pdfOf("/Filter/FlateDecode", page), NoLocation},
		"PDF of plain text":         {pdfOf("", "(a stream\nof text) Tj GPSLatitude"), NoLocation},
		"PDF with pixels":           {pdfOf(image+"/Filter/FlateDecode", page), NoLocation},
		"PDF with a photo":          {pdfOf("/Filter/FlateDecode", page, image+"/Filter/DCTDecode", plain), NoLocation},
		"PDF with a place":          {pdfOf("/Filter/FlateDecode", page, image+"/Filter[/DCTDecode]", plain, image+"/Filter /DCTDecode", place), HasLocation},
		"PDF with a packed photo":   {pdfOf(image+"/Filter[/FlateDecode/DCTDecode]", string(packed(plain))), NoLocation},
		"PDF with a packed place":   {pdfOf(image+"/Filter[/FlateDecode /DCTDecode]", string(packed(place))), HasLocation},
		"PDF with a description":    {pdfOf("/Type/Metadata/Subtype/XML", xmp), HasLocation},
		"PDF, packed description":   {pdfOf("/Type/Metadata/Subtype/XML/Filter/FlateDecode", string(packed(xmp))), HasLocation},
		"PDF, other description":    {pdfOf("/Type/Metadata/Subtype/XML", "<rdf:Description/>"), NoLocation},
		"PDF with JPEG 2000":        {pdfOf(image+"/Filter/JPXDecode", "x"), Unchecked},
		"PDF, unknown packing":      {pdfOf(image+"/Filter[/ASCII85Decode/DCTDecode]", "x"), Unchecked},
		"PDF, packing elsewhere":    {pdfOf(image+"/Filter 9 0 R", place), Unchecked},
		"PDF with a file":           {pdfOf("/Type/EmbeddedFile", place), Unchecked},
		"PDF with a file of a kind": {pdfOf("/Type/EmbeddedFile/Subtype/application#2Foctet-stream", place), Unchecked},
		"PDF, unknown then a place": {pdfOf(image+"/Filter/JPXDecode", "x", image+"/Filter/DCTDecode", place), HasLocation},
		"PDF, damaged photo":        {pdfOf(image+"/Filter/DCTDecode", "x"), Unchecked},
		"PDF, encrypted":            {bytes.Replace(pdfOf(image+"/Filter/DCTDecode", "x"), []byte("/Root"), []byte("/Encrypt 5 0 R/Root"), 1), Unchecked},
		"PDF, letters as numbers":   {pdfOf(image+"/F#69lter/DCT#44ecode", place), HasLocation},
		"PDF, a comment":            {pdfOf(image+"/Filter %x\n/DCTDecode", place), HasLocation},
		"PDF, a comment in a list":  {pdfOf(image+"/Filter[/FlateDecode %/x\n]", page), Unchecked},
		"PDF, short name":           {pdfOf(image+"/Filter/DCT", place), Unchecked},
		"PDF, two filters":          {pdfOf(image+"/Filter/FlateDecode/Filter/DCTDecode", place), Unchecked},
		"PDF, one filter twice":     {pdfOf("/Filter /FlateDecode/Length 9/Filter /FlateDecode", page), NoLocation},
		"PDF, a word before":        {pdfOf(image+"/Filter/DCTDecode/Name(obj)", place), HasLocation},
		"PDF, a blank after stream": {bytes.ReplaceAll(pdfOf(image+"/Filter/DCTDecode", place), []byte(">>\nstream\n"), []byte(">>\nstream \r\n")), HasLocation},
		"PDF, no line after stream": {bytes.ReplaceAll(pdfOf(image+"/Filter/DCTDecode", place), []byte(">>\nstream\n"), []byte(">>\nstream")), HasLocation},
		"PDF, a comment before":     {bytes.ReplaceAll(pdfOf(image+"/Filter/DCTDecode", place), []byte(">>\nstream\n"), []byte(">> %x\nstream\n")), Unchecked},
		"PDF, encrypted, numbers":   {bytes.Replace(pdfOf("", "x"), []byte("/Root"), []byte("/#45ncrypt 5 0 R/Root"), 1), Unchecked},
		"model":                     {modelOf("image/jpeg", []byte(plain)), NoLocation},
		"model with a place":        {modelOf("image/jpeg", []byte(plain), []byte(place)), HasLocation},
		"PNG model with a place":    {modelOf("image/png", inPNG(asPNG(t, corners(40, 30)), pngChunk("eXIf", exifPlace(1)))), HasLocation},
		"model, cut short":          {modelOf("image/jpeg", []byte(plain))[:200], Unchecked},
	} {
		if got := Embedded(t.Context(), c.file); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
		if !IsDocument(c.file[:min(HeadBytes, len(c.file))]) || IsVideo("", c.file) || IsPicture(c.file) {
			t.Errorf("%s: wrong about what it is", name)
		}
	}
}

func TestIsVideo(t *testing.T) {
	packet := "\x47" + strings.Repeat("\x00", 187)
	for name, head := range map[string]string{
		"segment": "\x00\x00\x00\x18stypmsdh\x00\x00\x00\x00", "preview": "\x00\x00\x00\x14pnot\x00\x00\x00\x00", "own box": "\x00\x00\x00\x18uuid\x00\x00\x00\x00",
		"iPhone": "\x00\x00\x00\x14ftypqt  \x00\x00\x00\x00qt  ", "MP4": "\x00\x00\x00\x20ftypisom\x00\x00\x02\x00", "old QuickTime": "\x00\x00\x00\x08wide\x00\x00\x00\x00mdat",
		"recording": "\x00\x00\x00\x1cftypM4A \x00\x00\x00\x00", "WebM": "\x1a\x45\xdf\xa3\x01\x00\x00\x00\x00\x00\x00\x1f", "AVI": "RIFF\x00\x00\x00\x00AVI LIST",
		"WMV": "\x30\x26\xb2\x75\x8e\x66\xcf\x11\xa6\xd9\x00\xaa", "MPEG": "\x00\x00\x01\xba\x44\x00\x04\x00\x04\x01\x00\x00", "transport stream": packet + packet, "camera stream": "\x00\x00\x00\x00" + packet + "\x00\x00\x00\x00" + packet,
	} {
		if !IsVideo("", []byte(head)) || IsPicture([]byte(head)) {
			t.Error(name)
		}
	}
	if !IsVideo("clips/Walk.MP4", []byte("anything")) {
		t.Error("the name says it is a video")
	}
	for name, head := range map[string]string{"HEIC": "\x00\x00\x00\x18ftypheic\x00\x00\x00\x00", "WebP": "RIFF\x00\x00\x00\x00WEBPVP8 ", "ZIP": "PK\x03\x04\x14\x00\x06\x00\x08\x00\x00\x00", "text": "Good morning, garden", "short": "ftyp", "": ""} {
		if IsVideo("a.jpg", []byte(head)) {
			t.Error(name)
		}
	}
}

// repeated is a TIFF whose directory has n records of XMP, all of the same m bytes.
func repeated(n, m int) []byte {
	le := binary.LittleEndian
	b := le.AppendUint16([]byte("II*\x00\x08\x00\x00\x00"), uint16(n))
	for range n {
		b = le.AppendUint32(append(b, 0xbc, 0x02, 1, 0), uint32(m))
		b = le.AppendUint32(b, uint32(8+2+12*n+4))
	}
	return append(le.AppendUint32(b, 0), bytes.Repeat([]byte("a"), m)...)
}

// looked counts how often the search looks whether it should go on.
type looked struct {
	context.Context
	times, end int
}

func (l *looked) Err() error {
	if l.times++; l.times > l.end {
		return context.Canceled
	}
	return nil
}

func TestSearchEnds(t *testing.T) {
	tiff := repeated(1000, 1<<20)
	ctx := &looked{t.Context(), 0, 1 << 30}
	found, blocked := Location(ctx, tiff)
	if !found || code(blocked) != CodeType || !strings.Contains(blocked.Error(), "too much hidden data") {
		t.Errorf("a TIFF that repeats itself: %v %v", found, blocked)
	}
	// Two looks for each record, until maxSearch is used up.
	if ctx.times > 2*maxSearch>>20 {
		t.Errorf("%d looks", ctx.times)
	}
	ctx = &looked{t.Context(), 0, 5}
	if found, _ = Location(ctx, repeated(10, 1000)); !found || ctx.times > 10 {
		t.Errorf("after the request ended: %v, %d looks", found, ctx.times)
	}
	if found, _ = Location(t.Context(), repeated(3, 1<<20)); found {
		t.Error("an honest TIFF is stopped")
	}
	// Small packed texts that are large when unpacked.
	bomb := pngChunk("zTXt", append([]byte("Comment\x00\x00"), packed(strings.Repeat("a", maxProfile))...))
	if found, _ = Location(t.Context(), inPNG(asPNG(t, corners(9, 9)), bytes.Repeat(bomb, 100))); !found {
		t.Error("a PNG was unpacked without end")
	}
	// All the pictures of one file share the limit.
	texture := inPNG(asPNG(t, corners(9, 9)), pngChunk("eXIf", repeated(50, 1<<20)))
	if got := Embedded(t.Context(), modelOf("image/png", texture, texture, texture)); got != Unchecked {
		t.Errorf("model: %d", got)
	}
}

func TestOnlyTheFirstProfileOfAPNGIsRead(t *testing.T) {
	wrong := pngChunk("iCCP", append([]byte("x\x00\x00"), packed("no profile")...))
	p3 := pngChunk("iCCP", append([]byte("Display P3\x00\x00"), packed(string(profile([3][3]float64{{0.51512, 0.2412, -0.00105}, {0.29198, 0.69225, 0.04189}, {0.1571, 0.06657, 0.78407}})))...))
	for name, c := range map[string]struct {
		chunks [][]byte
		want   bool
	}{"one": {[][]byte{p3}, true}, "then another": {[][]byte{p3, wrong}, true}, "behind another": {[][]byte{wrong, p3}, false}} {
		h, err := readHeader(withPNG(asPNG(t, corners(9, 9)), c.chunks...))
		if err != nil || (h.colors != nil) != c.want {
			t.Errorf("%s: %v %v", name, h.colors != nil, err)
		}
	}
}
