package photo

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"io"
	"strings"
)

// maxSearch bounds the bytes searched for a place in one file. Records of a file
// can point to the same bytes again and again, or be packed, so its size bounds
// nothing. What an honest file holds beside its pixels is far below.
const maxSearch = 128 << 20

// search is one look for a place in a file, with what is left of its limit.
type search struct {
	ctx  context.Context
	left int64
	// over: it ended before everything was looked at.
	over bool
}

// spend counts n more bytes. When it returns false the search is over and its
// caller answers that there may be a place.
func (s *search) spend(n int) bool {
	s.left -= int64(n)
	s.over = s.over || s.left < 0 || s.ctx.Err() != nil
	return !s.over
}

// Location reports whether the picture in b holds the place where it was
// taken, or data that may hold it and can't be read here: a second picture or
// anything else behind its end. blocked is then why Clean would refuse it, an
// *Error, or nil. Of a GIF only frames, their timing and repetition pass,
// because nothing can be removed from one. What is not a picture has no
// location. A picture with too much to search counts as one with a location.
// So does one whose search ctx ended; the caller has to look at ctx.
func Location(ctx context.Context, b []byte) (found bool, blocked error) {
	s := &search{ctx: ctx, left: maxSearch}
	if found = s.location(b); !found {
		return false, nil
	}
	switch _, blocked = readHeader(b); {
	case unreadPicture(b):
		blocked = refuse(CodeType, "This kind of picture can't be checked for a location. Save it as a JPEG or PNG.")
	case isGIF(b):
		blocked = refuse(CodeType, "This GIF holds comments or other hidden data, which can't be removed here. Save it again without them, or as a PNG or JPEG.")
	case s.over && blocked != nil:
		blocked = refuse(CodeType, "This picture holds too much hidden data to check it for a location. Save it as a JPEG or PNG.")
	}
	return true, blocked
}

func isGIF(b []byte) bool {
	return bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a"))
}

func (s *search) location(b []byte) bool {
	switch {
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		return s.jpegLocation(b)
	case bytes.HasPrefix(b, []byte(pngSignature)):
		return s.pngLocation(b)
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return s.webpLocation(b)
	case isGIF(b):
		return gifHasMore(b)
	case bytes.HasPrefix(b, []byte("II*\x00")), bytes.HasPrefix(b, []byte("MM\x00*")):
		return s.exifLocation(b) || s.textLocation(b)
	case bytes.HasPrefix(b, []byte("II+\x00")), bytes.HasPrefix(b, []byte("MM\x00+")):
		return true // BigTIFF is not read
	case unreadPicture(b):
		return true
	case heifPicture(b):
		// The names of its items are plain text; their contents are not looked for.
		return bytes.Contains(b, []byte("Exif")) || bytes.Contains(b, []byte("rdf+xml"))
	}
	return false
}

// IsPicture reports whether head, the first bytes of a file, begins one of the
// pictures Location reads.
func IsPicture(head []byte) bool {
	for _, start := range []string{"\xff\xd8\xff", pngSignature, "GIF87a", "GIF89a", "II*\x00", "MM\x00*", "II+\x00", "MM\x00+"} {
		if bytes.HasPrefix(head, []byte(start)) {
			return true
		}
	}
	return heifPicture(head) || unreadPicture(head) || len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP"
}

// unreadPicture: JPEG XL or JPEG 2000. Both can hold a place, and nothing here
// reads them.
func unreadPicture(b []byte) bool {
	for _, start := range []string{"\xff\x0a", "\x00\x00\x00\x0cJXL \r\n\x87\n", "\xff\x4f\xff\x51", "\x00\x00\x00\x0cjP  \r\n\x87\n"} {
		if bytes.HasPrefix(b, []byte(start)) {
			return true
		}
	}
	return false
}

func heifPicture(b []byte) bool {
	if len(b) < 12 || string(b[4:8]) != "ftyp" {
		return false
	}
	switch string(b[8:12]) {
	case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1", "avif", "avis":
		return true
	}
	return false
}

// jpegLocation reads every segment to the end of the picture, also those
// between its scans.
func (s *search) jpegLocation(b []byte) bool {
	var xmp []byte
	for i := 2; ; {
		// Over the picture itself, where 0xff is followed by 0 or a restart.
		for i < len(b) && b[i] != 0xff {
			i++
		}
		for i < len(b) && b[i] == 0xff {
			i++
		}
		if i >= len(b) {
			return s.textLocation(xmp)
		}
		marker := b[i]
		i++
		if marker <= 1 || marker >= 0xd0 && marker <= 0xd8 {
			continue
		}
		if marker == 0xd9 {
			return s.textLocation(xmp) || !blank(b[i:])
		}
		if i+2 > len(b) {
			return s.textLocation(xmp)
		}
		n := int(binary.BigEndian.Uint16(b[i:]))
		if n < 2 || i+n > len(b) {
			return true
		}
		data := b[i+2 : i+n]
		i += n
		switch marker {
		case 0xe1:
			const more = "http://ns.adobe.com/xmp/extension/\x00"
			switch {
			case bytes.HasPrefix(data, []byte("Exif\x00")) && len(data) > 6:
				if s.exifLocation(data[6:]) {
					return true
				}
			case bytes.HasPrefix(data, []byte(more)) && len(data) >= len(more)+40:
				xmp = append(xmp, data[len(more)+40:]...)
			default:
				xmp = append(xmp, data...)
			}
		case 0xed:
			if s.iptcLocation(data) {
				return true
			}
		case 0xfe:
			if s.commentLocation(data) {
				return true
			}
		}
	}
}

func (s *search) pngLocation(b []byte) bool {
	for i := len(pngSignature); i+12 <= len(b); {
		n := int64(binary.BigEndian.Uint32(b[i:]))
		if n > int64(len(b)-i-12) {
			return false // cut short: nothing follows
		}
		name, data := string(b[i+4:i+8]), b[i+8:i+8+int(n)]
		i += 12 + int(n)
		switch name {
		case "eXIf":
			if s.exifLocation(data) {
				return true
			}
		case "tEXt", "zTXt", "iTXt":
			if s.pngTextLocation(name, data) {
				return true
			}
		case "IEND":
			return !blank(b[i:])
		}
	}
	return false
}

func (s *search) pngTextLocation(name string, data []byte) bool {
	key, value, _ := bytes.Cut(data, []byte{0})
	if bytes.HasPrefix(key, []byte("Raw profile type")) {
		return true // EXIF, XMP or IPTC, written as hexadecimal text
	}
	packed := name == "zTXt"
	if packed && len(value) > 0 {
		value = value[1:]
	}
	if name == "iTXt" && len(value) >= 2 {
		packed = value[0] == 1
		value = value[2:]
		for range 2 { // the language and the translated key
			_, value, _ = bytes.Cut(value, []byte{0})
		}
	}
	if packed {
		r, err := zlib.NewReader(bytes.NewReader(value))
		if err != nil {
			return true
		}
		if value, err = io.ReadAll(io.LimitReader(r, maxProfile+1)); err != nil || len(value) > maxProfile || !s.spend(len(value)) {
			return true
		}
	}
	return s.commentLocation(key) || s.commentLocation(value)
}

func (s *search) webpLocation(b []byte) bool {
	end := min(int64(len(b)), int64(binary.LittleEndian.Uint32(b[4:]))+8)
	if !blank(b[end:]) {
		return true
	}
	b = b[:end]
	for i := 12; i+8 <= len(b); {
		n := int64(binary.LittleEndian.Uint32(b[i+4:]))
		data := b[i+8 : i+8+int(min(n, int64(len(b)-i-8)))]
		switch string(b[i : i+4]) {
		case "EXIF":
			if s.exifLocation(bytes.TrimPrefix(data, []byte("Exif\x00\x00"))) {
				return true
			}
		case "XMP ":
			if s.textLocation(data) {
				return true
			}
		}
		if n >= int64(len(b)-i-8) {
			break
		}
		i += 8 + int(n+(n&1))
	}
	return false
}

// gifHasMore: the file holds something other than frames, their timing and how
// often they repeat, or can't be read to its end.
func gifHasMore(b []byte) bool {
	if len(b) < 13 {
		return true
	}
	table := func(flags byte) int {
		if flags&0x80 == 0 {
			return 0
		}
		return 3 << (flags&7 + 1)
	}
	// blocks returns the place behind a list of data blocks and their length.
	blocks := func(i int) (next, size int) {
		for i < len(b) && b[i] != 0 {
			size += int(b[i])
			i += 1 + int(b[i])
		}
		return i + 1, size
	}
	for i := 13 + table(b[10]); i < len(b); {
		switch b[i] {
		case 0x3b:
			return !blank(b[i+1:])
		case 0x2c:
			if i+10 > len(b) {
				return true
			}
			i, _ = blocks(i + 11 + table(b[i+9]))
		case 0x21:
			if i+3 > len(b) {
				return true
			}
			next, size := blocks(i + 2)
			timing := b[i+1] == 0xf9 && size == 4
			repeat := b[i+1] == 0xff && size == 14 && (bytes.HasPrefix(b[i+2:], []byte("\x0bNETSCAPE2.0\x03\x01")) || bytes.HasPrefix(b[i+2:], []byte("\x0bANIMEXTS1.0\x03\x01")))
			if !timing && !repeat {
				return true
			}
			i = next
		default:
			return true
		}
	}
	return true
}

// exifLocation: a directory of tiff points to the GPS data, holds XMP or IPTC
// with a place, or can't be followed.
func (s *search) exifLocation(tiff []byte) bool {
	if len(tiff) < 8 {
		return len(tiff) > 0
	}
	var order binary.ByteOrder = binary.BigEndian
	if tiff[0] == 'I' {
		order = binary.LittleEndian
	}
	entries := func(at int64) ([]byte, int64, bool) {
		if at < 8 || at+2 > int64(len(tiff)) {
			return nil, 0, false
		}
		end := at + 2 + 12*int64(order.Uint16(tiff[at:]))
		if end > int64(len(tiff)) || !s.spend(int(end-at)) {
			return nil, 0, false
		}
		var next int64
		if end+4 <= int64(len(tiff)) {
			next = int64(order.Uint32(tiff[end:]))
		}
		return tiff[at+2 : end], next, true
	}
	at := int64(order.Uint32(tiff[4:]))
	for range 8 { // pages of a TIFF, or the picture and its preview
		if at == 0 {
			return false
		}
		list, next, ok := entries(at)
		if !ok {
			return true
		}
		for ; len(list) > 0; list = list[12:] {
			switch order.Uint16(list) {
			case 0x8825:
				gps, _, ok := entries(int64(order.Uint32(list[8:])))
				if !ok {
					return true
				}
				for ; len(gps) > 0; gps = gps[12:] {
					// Its version and the time of the fix are written without a fix too.
					if tag := order.Uint16(gps); tag != 0 && tag != 7 && tag != 0x1d {
						return true
					}
				}
			case 0x02bc, 0x83bb: // XMP and IPTC
				n, from := int64(order.Uint32(list[4:])), int64(order.Uint32(list[8:]))
				if order.Uint16(list[2:]) == 4 {
					n *= 4
				}
				if from+n > int64(len(tiff)) {
					return true
				}
				if data := tiff[from : from+n]; s.textLocation(data) || s.iptcRecords(data) {
					return true
				}
			}
		}
		at = next
	}
	return true
}

// textLocation looks for a place in XMP.
func (s *search) textLocation(text []byte) bool {
	if !s.spend(len(text)) {
		return true
	}
	low := strings.ToLower(string(bytes.ReplaceAll(text, []byte{0}, nil))) // UTF-16 too
	for _, name := range []string{"gpslatitude", "gpslongitude", "gpsposition", "gpsdest", "geo:lat", "geo:long", "iptc4xmpcore:location", "iptc4xmpext:location", "photoshop:city", "photoshop:state", "photoshop:country"} {
		if strings.Contains(low, name) {
			return true
		}
	}
	return false
}

// commentLocation looks for a place in what is meant to be read by people.
func (s *search) commentLocation(text []byte) bool {
	if !s.spend(len(text)) {
		return true
	}
	low := strings.ToLower(string(text))
	for _, word := range []string{"gps", "latitude", "longitude", "geotag"} {
		if strings.Contains(low, word) {
			return true
		}
	}
	return s.textLocation(text)
}

// iptcLocation reads the resources Photoshop keeps in a JPEG.
func (s *search) iptcLocation(b []byte) bool {
	b, ok := bytes.CutPrefix(b, []byte("Photoshop 3.0\x00"))
	for ok && len(b) >= 12 && string(b[:4]) == "8BIM" {
		id, name := binary.BigEndian.Uint16(b[4:]), 1+int(b[6])
		name += name & 1
		if 6+name+4 > len(b) {
			return true
		}
		n := int64(binary.BigEndian.Uint32(b[6+name:]))
		b = b[6+name+4:]
		if n > int64(len(b)) {
			return true
		}
		if id == 0x0404 && s.iptcRecords(b[:n]) || id == 0x0422 && s.exifLocation(b[:n]) || id == 0x0424 && s.textLocation(b[:n]) {
			return true
		}
		b = b[min(int(n+n&1), len(b)):]
	}
	return false
}

// iptcRecords: one of the records names a place.
func (s *search) iptcRecords(b []byte) bool {
	if !s.spend(len(b)) {
		return true
	}
	for len(b) >= 5 && b[0] == 0x1c {
		n := int(binary.BigEndian.Uint16(b[3:]))
		if b[1] == 2 && n > 0 {
			switch b[2] {
			case 26, 27, 90, 92, 95, 100, 101: // content location, city, place, state, country
				return true
			}
		}
		if n >= 0x8000 || 5+n > len(b) {
			return true
		}
		b = b[5+n:]
	}
	return false
}

// blank: only the padding some programs leave behind a picture.
func blank(b []byte) bool {
	return len(bytes.Trim(b, "\x00\r\n ")) == 0
}
