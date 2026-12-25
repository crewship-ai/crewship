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
const PictureSource = "attachment:<id> for a file the person attached to this chat, or the full path of a file in /output/<your agent>/ or /crew/shared/. PNG or JPEG, up to 10 MB and 64 million pixels; convert any other picture to one of them first. Location and camera data are removed. No web address: ask the person to attach the picture. When only workspace owners and administrators would newly see an attached file, the chat asks the person first (needs_confirmation). Never carry an attachment of a private chat to people who can't open the chat, not through a file of your own either"

// Picture is a PNG or JPEG file and its size in pixels. A photo that its file
// says to show turned is turned already.
type Picture struct {
	Data          []byte
	Width, Height int
}

// ReadPictures reads the pictures of one call through the host, in the order
// of sources. "" is no picture. What each file is, its content says, not its
// name.
func ReadPictures(ctx context.Context, sources []string) ([]Picture, error) {
	out := make([]Picture, len(sources))
	inputLeft, outputLeft := int64(MaxPicturesBytes), int64(MaxPicturesBytes)
	size := int64(MaxPicturePixels)
	for i, source := range sources {
		if source == "" {
			continue
		}
		if inputLeft <= 0 || outputLeft <= 0 {
			return nil, badPicture("the pictures of one call may have %d MB together", MaxPicturesBytes>>20)
		}
		limit := min(MaxPictureBytes, inputLeft)
		b, err := ReadFile(ctx, source, limit)
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > limit {
			return nil, badPicture("picture %d exceeds the remaining input size limit", i+1)
		}
		inputLeft -= int64(len(b))
		header, format, err := image.DecodeConfig(bytes.NewReader(b))
		// Others can hold a picture larger than their header says.
		if err != nil || format != "png" && format != "jpeg" || header.Width < 1 || header.Height < 1 {
			return nil, badPicture("picture %d is not a PNG or JPEG picture. Convert it to PNG or JPEG first", i+1)
		}
		if int64(header.Width) > size/int64(header.Height) {
			return nil, badPicture("picture %d is %d × %d pixels; the pictures of one call may have %d million together. Make it smaller first", i+1, header.Width, header.Height, MaxPicturePixels/1_000_000)
		}
		size -= int64(header.Width) * int64(header.Height)
		if format == "png" {
			b = cleanPNG(b)
		} else {
			photo := cleanJPEG(b)
			b = photo.data
			if photo.orientation > 1 {
				b, err = uprightJPEG(ctx, photo, min(MaxPictureBytes, outputLeft))
				if err != nil {
					if ctx.Err() != nil {
						return nil, Refuse(ReasonBusy, nil)
					}
					return nil, badPicture("picture %d is a photo stored turned that can't be turned upright here. Save an upright copy first", i+1)
				}
				if photo.orientation >= 5 {
					header.Width, header.Height = header.Height, header.Width
				}
			}
		}
		if b == nil {
			return nil, badPicture("picture %d is damaged or cut short. Save it again first", i+1)
		}
		outputLeft -= int64(len(b))
		if outputLeft < 0 {
			return nil, badPicture("the pictures of one call may have %d MB together", MaxPicturesBytes>>20)
		}
		out[i] = Picture{Data: b, Width: header.Width, Height: header.Height}
	}
	return out, nil
}

func badPicture(format string, args ...any) error {
	return Refuse(ReasonInvalid, map[string]string{"error": fmt.Sprintf(format, args...)})
}

// cleanPNG checks chunk boundaries and checksums before copying the chunks
// that belong in the document. Never edit the host's source buffer.
func cleanPNG(b []byte) []byte {
	var out []byte
	start := 0
	for i := 8; len(b)-i >= 12; {
		n := int64(binary.BigEndian.Uint32(b[i:]))
		if n > int64(len(b)-i-12) {
			return nil
		}
		end := i + 8 + int(n)
		if crc32.ChecksumIEEE(b[i+4:end]) != binary.BigEndian.Uint32(b[end:]) {
			return nil
		}
		switch string(b[i+4 : i+8]) {
		case "IHDR", "PLTE", "IDAT", "tRNS", "gAMA", "cHRM", "sRGB", "iCCP", "sBIT", "bKGD", "pHYs", "cICP":
			// Keep image data and the information needed to display it.
		case "IEND":
			if n != 0 {
				return nil
			}
			return append(out, b[start:end+4]...)
		default:
			if b[i+4]&0x20 == 0 {
				return nil // An unknown critical chunk cannot safely be ignored.
			}
			out = append(out, b[start:i]...)
			start = end + 4
		}
		i = end + 4
	}
	return nil
}
