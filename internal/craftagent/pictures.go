package craftagent

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	_ "image/jpeg" // DecodeConfig
	_ "image/png"  // DecodeConfig
)

// The pictures one call may put into a document, for every application.
const (
	MaxPictureBytes  = 10 << 20
	MaxPicturesBytes = 24 << 20   // of one call
	MaxPicturePixels = 64_000_000 // of one call; an engine holds each picture unpacked
)

// PictureSource says in a tool's schema where a picture may come from. The
// host decides it (FileReader); every tool that takes a picture says the same.
const PictureSource = "attachment:<id> for a file the person attached to this chat, or the full path of a file in /output/<your agent>/ or /crew/shared/. PNG or JPEG, up to 10 MB and 64 million pixels; convert any other picture to one of them first. No web address: ask the person to attach the picture. When only workspace owners and administrators would newly see an attached file, the chat asks the person first (needs_confirmation). Never carry an attachment of a private chat to people who can't open the chat, not through a file of your own either"

// Picture is a PNG or JPEG file and its size in pixels.
type Picture struct {
	Data          []byte
	Width, Height int
}

// ReadPictures reads the pictures of one call through the host, in the order
// of sources. "" is no picture. What each file is, its content says, not its
// name.
func ReadPictures(ctx context.Context, sources []string) ([]Picture, error) {
	out, left, size := make([]Picture, len(sources)), int64(MaxPicturesBytes), int64(MaxPicturePixels)
	for i, source := range sources {
		if source == "" {
			continue
		}
		if left <= 0 {
			return nil, badPicture("the pictures of one call may have %d MB together", MaxPicturesBytes>>20)
		}
		b, err := ReadFile(ctx, source, min(MaxPictureBytes, left))
		if err != nil {
			return nil, err
		}
		header, format, err := image.DecodeConfig(bytes.NewReader(b))
		// Others can hold a picture larger than their header says.
		if err != nil || format != "png" && format != "jpeg" || header.Width < 1 || header.Height < 1 {
			return nil, badPicture("picture %d is not a PNG or JPEG picture. Convert it to PNG or JPEG first", i+1)
		}
		if int64(header.Width) > size/int64(header.Height) {
			return nil, badPicture("picture %d is %d × %d pixels; the pictures of one call may have %d million together. Make it smaller first", i+1, header.Width, header.Height, MaxPicturePixels/1_000_000)
		}
		if format == "png" && !wholePNG(b) || format == "jpeg" && !wholeJPEG(b) {
			return nil, badPicture("picture %d is damaged or cut short. Save it again first", i+1)
		}
		size -= int64(header.Width) * int64(header.Height)
		left -= int64(len(b))
		out[i] = Picture{Data: b, Width: header.Width, Height: header.Height}
	}
	return out, nil
}

func badPicture(format string, args ...any) error {
	return Refuse(ReasonInvalid, map[string]string{"error": fmt.Sprintf(format, args...)})
}

// wholePNG: every chunk up to the end mark is there and has its checksum.
func wholePNG(b []byte) bool {
	for i := 8; len(b)-i >= 12; {
		n := int64(binary.BigEndian.Uint32(b[i:]))
		if n > int64(len(b)-i-12) {
			return false
		}
		end := i + 8 + int(n)
		if crc32.ChecksumIEEE(b[i+4:end]) != binary.BigEndian.Uint32(b[end:]) {
			return false
		}
		if string(b[i+4:i+8]) == "IEND" {
			return true
		}
		i = end + 4
	}
	return false
}

// wholeJPEG: the picture's data is followed by the end mark.
func wholeJPEG(b []byte) bool {
	scan := bytes.LastIndex(b, []byte{0xff, 0xda})
	return scan > 0 && bytes.Contains(b[scan:], []byte{0xff, 0xd9})
}

// jpegTurned: the camera's note (EXIF orientation) says to show the JPEG
// turned or mirrored. The engines draw it as it is stored.
func jpegTurned(b []byte) bool {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return false
	}
	for i := 2; i+4 <= len(b) && b[i] == 0xff && b[i+1] != 0xda; {
		n := int(binary.BigEndian.Uint16(b[i+2:]))
		if n < 2 || i+2+n > len(b) {
			return false
		}
		if exif, ok := bytes.CutPrefix(b[i+4:i+2+n], []byte("Exif\x00\x00")); ok && b[i+1] == 0xe1 {
			return exifTurned(exif)
		}
		i += 2 + n
	}
	return false
}

func exifTurned(t []byte) bool {
	if len(t) < 8 {
		return false
	}
	var order binary.ByteOrder = binary.BigEndian
	if t[0] == 'I' {
		order = binary.LittleEndian
	}
	at := int64(order.Uint32(t[4:]))
	if at+2 > int64(len(t)) {
		return false
	}
	entries := t[at+2:]
	for n := int(order.Uint16(t[at:])); n > 0 && len(entries) >= 12; n, entries = n-1, entries[12:] {
		if order.Uint16(entries) == 0x0112 {
			v := order.Uint16(entries[8:])
			return v >= 2 && v <= 8
		}
	}
	return false
}
