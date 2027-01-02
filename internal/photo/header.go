package photo

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"io"
)

type kind int

const (
	kindJPEG kind = iota + 1
	kindPNG
	kindWebP
)

// header is what is known of a picture before any pixel is decoded.
type header struct {
	kind          kind
	width, height int
	// orientation is EXIF's, 1 to 8.
	orientation int
	// colors converts to sRGB; nil when the picture is sRGB already.
	colors *colors
	// memory is about what the decoder will allocate.
	memory int64
}

// maxProfile bounds a colour profile, which a PNG holds compressed.
const maxProfile = 4 << 20

// readHeader recognizes the picture by its content and refuses it when its
// size, colours or kind cannot be handled.
func readHeader(b []byte) (h header, err error) {
	var ok bool
	var animated bool
	switch {
	case bytes.HasPrefix(b, []byte("\xff\xd8\xff")):
		var cmyk bool
		if h, cmyk, ok = jpegHeader(b); cmyk {
			return h, refuse(CodeColors, "This photo is saved in print colours (CMYK). Save it as an RGB JPEG.")
		}
	case bytes.HasPrefix(b, []byte(pngSignature)):
		h, animated, ok = pngHeader(b)
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		h, animated, ok = webpHeader(b)
	case len(b) >= 12 && string(b[4:8]) == "ftyp":
		switch string(b[8:12]) {
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1":
			return h, refuse(CodeHEIC, "This photo is in HEIC, which can't be read here. Save it as a JPEG.")
		}
		return h, refuse(CodeType, "Only JPEG, PNG and WebP photos can be used. Save it as a JPEG.")
	default:
		return h, refuse(CodeType, "This file is not a JPEG, PNG or WebP photo.")
	}
	if animated {
		return h, refuse(CodeAnimated, "This picture is an animation. Save one still picture of it.")
	}
	if !ok || h.width < 1 || h.height < 1 {
		return h, damaged()
	}
	if int64(h.width)*int64(h.height) > MaxPixels || h.memory > maxMemory {
		return h, refuse(CodePixels, "This photo has too many pixels. Save a copy with at most 50 megapixels as a standard JPEG.")
	}
	if h.orientation < 1 || h.orientation > 8 {
		h.orientation = 1
	}
	return h, nil
}

// jpegHeader reads the segments before the first scan.
func jpegHeader(b []byte) (h header, cmyk, ok bool) {
	h.kind = kindJPEG
	profile := map[byte][]byte{}
	for i := 2; ; {
		// As the decoder does: skip to the next marker, over fill bytes.
		for i < len(b) && b[i] != 0xff {
			i++
		}
		for i < len(b) && b[i] == 0xff {
			i++
		}
		if i >= len(b) {
			return h, cmyk, false
		}
		marker := b[i]
		i++
		if marker == 0 || marker >= 0xd0 && marker <= 0xd8 {
			continue
		}
		if marker == 0xd9 || i+2 > len(b) {
			return h, cmyk, false
		}
		n := int(binary.BigEndian.Uint16(b[i:]))
		if n < 2 || i+n > len(b) {
			return h, cmyk, false
		}
		data := b[i+2 : i+n]
		i += n
		switch {
		case marker == 0xda:
			var joined []byte
			for part := 1; part <= len(profile); part++ {
				joined = append(joined, profile[byte(part)]...)
			}
			h.colors = iccColors(joined)
			return h, cmyk, h.width > 0
		case marker == 0xe1 && bytes.HasPrefix(data, []byte("Exif\x00\x00")):
			if h.orientation == 0 {
				h.orientation = exifOrientation(data[6:])
			}
		case marker == 0xe2 && bytes.HasPrefix(data, []byte("ICC_PROFILE\x00")) && len(data) > 14:
			profile[data[12]] = data[14:]
		case marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc:
			if len(data) < 6 || h.width > 0 || len(data) < 6+3*int(data[5]) {
				return h, cmyk, false
			}
			h.height, h.width = int(binary.BigEndian.Uint16(data[1:])), int(binary.BigEndian.Uint16(data[3:]))
			cmyk = data[5] == 4
			h.memory = jpegMemory(int64(h.width)*int64(h.height), data[6:6+3*int(data[5])], marker == 0xc2)
		}
	}
}

// jpegMemory: a byte for every sample, four more for its coefficient in a
// progressive file, and a copy of the picture when it may hold plain RGB.
func jpegMemory(pixels int64, components []byte, progressive bool) int64 {
	var most, all int64 = 1, 0
	even := true
	for i := 0; i < len(components); i += 3 {
		n := int64(components[i+1]>>4) * int64(components[i+1]&15)
		even = even && components[i+1] == components[1]
		most, all = max(most, n), all+n
	}
	samples := pixels * all / most
	memory := samples
	if progressive {
		memory += 4 * samples
	}
	if len(components) > 3 && even {
		memory += 4 * pixels
	}
	return memory
}

const pngSignature = "\x89PNG\r\n\x1a\n"

func pngHeader(b []byte) (h header, animated, ok bool) {
	h.kind = kindPNG
	var tagged bool // cICP says more than an ICC profile beside it
	var profiled bool
	for i := len(pngSignature); i+12 <= len(b); {
		n := int64(binary.BigEndian.Uint32(b[i:]))
		if n > int64(len(b)-i-12) {
			break
		}
		name, data := string(b[i+4:i+8]), b[i+8:i+8+int(n)]
		i += 12 + int(n)
		switch name {
		case "IHDR":
			if n != 13 || ok {
				return h, false, false
			}
			ok = true
			w, height := binary.BigEndian.Uint32(data), binary.BigEndian.Uint32(data[4:])
			if w > 1<<30 || height > 1<<30 {
				w, height = 1<<30, 1<<30 // refused for its size
			}
			h.width, h.height = int(w), int(height)
			h.memory = int64(w) * int64(height) * 4
			if data[8] == 16 {
				h.memory *= 2
			}
			if data[12] != 0 {
				h.memory *= 2 // every pass is a picture of its own
			}
		case "acTL":
			animated = true
		case "eXIf":
			h.orientation = exifOrientation(data)
		case "cICP":
			if n == 4 && (data[0] == 1 || data[0] == 12) {
				tagged = true
				h.colors = nil
				if data[0] == 12 {
					h.colors = displayP3()
				}
			}
		case "iCCP":
			// A picture has one. Any other is not unpacked, so a file can't ask
			// for that again and again.
			first := !profiled
			profiled = true
			if end := bytes.IndexByte(data, 0); first && !tagged && end > 0 && end+2 <= len(data) {
				if r, err := zlib.NewReader(bytes.NewReader(data[end+2:])); err == nil {
					if profile, err := io.ReadAll(io.LimitReader(r, maxProfile+1)); err == nil && len(profile) <= maxProfile {
						h.colors = iccColors(profile)
					}
				}
			}
		}
	}
	return h, animated, ok
}

func webpHeader(b []byte) (h header, animated, ok bool) {
	h.kind = kindWebP
	b = b[:min(int64(len(b)), int64(binary.LittleEndian.Uint32(b[4:]))+8)]
	// A picture inside may not be larger than the canvas claims; the decoder
	// checks that they agree, this only takes the larger.
	size := func(w, height int) {
		h.width, h.height = max(h.width, w), max(h.height, height)
	}
	var lossless bool
	for i := 12; i+8 <= len(b); {
		n := int64(binary.LittleEndian.Uint32(b[i+4:]))
		name := string(b[i : i+4])
		data := b[i+8 : i+8+int(min(n, int64(len(b)-i-8)))]
		switch {
		case name == "VP8X" && len(data) >= 10:
			animated = data[0]&2 != 0
			size(1+(int(data[4])|int(data[5])<<8|int(data[6])<<16), 1+(int(data[7])|int(data[8])<<8|int(data[9])<<16))
		case name == "ANIM" || name == "ANMF":
			animated = true
		case name == "VP8 " && len(data) >= 10:
			ok = true
			size(int(binary.LittleEndian.Uint16(data[6:])&0x3fff), int(binary.LittleEndian.Uint16(data[8:])&0x3fff))
		case name == "VP8L" && len(data) >= 5:
			ok, lossless = true, true
			bits := binary.LittleEndian.Uint32(data[1:])
			size(1+int(bits&0x3fff), 1+int(bits>>14&0x3fff))
		case name == "ALPH":
			lossless = true // it is packed the same way
		case name == "ICCP" && h.colors == nil:
			h.colors = iccColors(data)
		case name == "EXIF":
			h.orientation = exifOrientation(bytes.TrimPrefix(data, []byte("Exif\x00\x00")))
		}
		if n >= int64(len(b)-i-8) {
			break
		}
		i += 8 + int(n+(n&1))
	}
	h.memory = int64(h.width) * int64(h.height) * 2
	if lossless {
		// Two copies of the pixels while they are unpacked, and code tables.
		h.memory = h.memory*4 + 100<<20
	}
	return h, animated, ok
}

// exifOrientation reads tag 0x0112 of the first directory, or 0.
func exifOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder = binary.BigEndian
	if tiff[0] == 'I' {
		order = binary.LittleEndian
	}
	at := int64(order.Uint32(tiff[4:]))
	if at+2 > int64(len(tiff)) {
		return 0
	}
	count := int(order.Uint16(tiff[at:]))
	for entries := tiff[at+2:]; count > 0 && len(entries) >= 12; count, entries = count-1, entries[12:] {
		if order.Uint16(entries) == 0x0112 && order.Uint16(entries[2:]) == 3 {
			return int(order.Uint16(entries[8:]))
		}
	}
	return 0
}
