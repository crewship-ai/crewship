package craftagent

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
)

// A phone stores a photo as its sensor took it and notes in EXIF how to turn
// it. The engines draw it as it is stored, so it is turned here. The same file
// always gives the same bytes: a saved picture is compared with them.

// jpegSegments calls each for the segments before the picture's data.
func jpegSegments(b []byte, each func(marker byte, segment, content []byte)) {
	if len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
		return
	}
	for i := 2; i+4 <= len(b) && b[i] == 0xff && b[i+1] != 0xda; {
		n := int(binary.BigEndian.Uint16(b[i+2:]))
		if n < 2 || i+2+n > len(b) {
			return
		}
		each(b[i+1], b[i:i+2+n], b[i+4:i+2+n])
		i += 2 + n
	}
}

// jpegOrientation is the EXIF orientation, 1 to 8; 1 is upright, also without
// any note.
func jpegOrientation(b []byte) int {
	found := 0
	jpegSegments(b, func(marker byte, _, content []byte) {
		if exif, ok := bytes.CutPrefix(content, []byte("Exif\x00\x00")); ok && marker == 0xe1 && found == 0 {
			found = exifOrientation(exif)
		}
	})
	return max(found, 1)
}

func exifOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var order binary.ByteOrder = binary.BigEndian
	if t[0] == 'I' {
		order = binary.LittleEndian
	}
	at := int64(order.Uint32(t[4:]))
	if at+2 > int64(len(t)) {
		return 1
	}
	entries := t[at+2:]
	for n := int(order.Uint16(t[at:])); n > 0 && len(entries) >= 12; n, entries = n-1, entries[12:] {
		if order.Uint16(entries) == 0x0112 {
			if v := order.Uint16(entries[8:]); v >= 1 && v <= 8 {
				return int(v)
			}
			return 1
		}
	}
	return 1
}

// turning lets one photo at a time be held unpacked.
var turning = make(chan struct{}, 1)

var errNotTurned = errors.New("craftagent: the photo can't be turned")

// uprightJPEG is the photo turned as its orientation says, of at most limit
// bytes. Its colour profile stays; the camera's other notes, such as the place,
// do not.
func uprightJPEG(ctx context.Context, b []byte, orientation int, limit int64) ([]byte, error) {
	select {
	case turning <- struct{}{}:
		defer func() { <-turning }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	decoded, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	turned := turnedImage(decoded, orientation)
	if turned == nil {
		return nil, errNotTurned
	}
	var profile []byte
	jpegSegments(b, func(marker byte, segment, content []byte) {
		if marker == 0xe2 && bytes.HasPrefix(content, []byte("ICC_PROFILE\x00")) {
			profile = append(profile, segment...)
		}
	})
	for _, quality := range []int{92, 80} {
		var out bytes.Buffer
		if err := jpeg.Encode(&out, turned, &jpeg.Options{Quality: quality}); err != nil {
			return nil, err
		}
		if int64(out.Len()+len(profile)) <= limit {
			return append(append([]byte{0xff, 0xd8}, profile...), out.Bytes()[2:]...), nil
		}
	}
	return nil, errNotTurned
}

// turnedImage turns the planes of a photo; nil for a kind no camera writes.
func turnedImage(m image.Image, orientation int) image.Image {
	size := func(r image.Rectangle) image.Rectangle {
		if orientation >= 5 {
			return image.Rect(0, 0, r.Dy(), r.Dx())
		}
		return image.Rect(0, 0, r.Dx(), r.Dy())
	}
	switch m := m.(type) {
	case *image.Gray:
		out := image.NewGray(size(m.Rect))
		turnPlane(out.Pix, out.Stride, m.Pix, m.Stride, m.Rect.Dx(), m.Rect.Dy(), orientation)
		return out
	case *image.YCbCr:
		ratio := m.SubsampleRatio
		switch ratio {
		case image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio420:
		case image.YCbCrSubsampleRatio422:
			if orientation >= 5 {
				ratio = image.YCbCrSubsampleRatio440
			}
		case image.YCbCrSubsampleRatio440:
			if orientation >= 5 {
				ratio = image.YCbCrSubsampleRatio422
			}
		default:
			return nil
		}
		w, h := m.Rect.Dx(), m.Rect.Dy()
		cw, ch := w, h
		if m.SubsampleRatio == image.YCbCrSubsampleRatio420 || m.SubsampleRatio == image.YCbCrSubsampleRatio422 {
			cw = (w + 1) / 2
		}
		if m.SubsampleRatio == image.YCbCrSubsampleRatio420 || m.SubsampleRatio == image.YCbCrSubsampleRatio440 {
			ch = (h + 1) / 2
		}
		out := image.NewYCbCr(size(m.Rect), ratio)
		turnPlane(out.Y, out.YStride, m.Y, m.YStride, w, h, orientation)
		turnPlane(out.Cb, out.CStride, m.Cb, m.CStride, cw, ch, orientation)
		turnPlane(out.Cr, out.CStride, m.Cr, m.CStride, cw, ch, orientation)
		return out
	}
	return nil
}

// turnPlane copies the w × h samples of src to where the orientation shows them.
func turnPlane(dst []byte, dstStride int, src []byte, srcStride, w, h, orientation int) {
	for y := range h {
		row := src[y*srcStride : y*srcStride+w]
		for x, v := range row {
			tx, ty := x, y
			switch orientation {
			case 2:
				tx = w - 1 - x
			case 3:
				tx, ty = w-1-x, h-1-y
			case 4:
				ty = h - 1 - y
			case 5:
				tx, ty = y, x
			case 6:
				tx, ty = h-1-y, x
			case 7:
				tx, ty = h-1-y, w-1-x
			case 8:
				tx, ty = y, w-1-x
			}
			dst[ty*dstStride+tx] = v
		}
	}
}
