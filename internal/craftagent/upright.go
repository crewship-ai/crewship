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

type jpegPhoto struct {
	data, profile []byte
	orientation   int
}

// cleanJPEG keeps only rendering segments, including between scans.
// Copy compressed data verbatim, including stuffed bytes and restart markers.
// Reject broken segment lengths instead of passing unchecked bytes through.
func cleanJPEG(b []byte) jpegPhoto {
	if len(b) < 2 || b[0] != 0xff || b[1] != 0xd8 {
		return jpegPhoto{}
	}
	var photo jpegPhoto
	var parts [256]bool
	var count, total int
	start := 0
	inScan, sawScan := false, false
	for i := 2; i < len(b); {
		if inScan {
			skip := bytes.IndexByte(b[i:], 0xff)
			if skip < 0 {
				break
			}
			i += skip
		}
		markerStart := i
		for i < len(b) && b[i] == 0xff {
			i++
		}
		if i == markerStart || i == len(b) {
			break
		}
		marker := b[i]
		i++
		if inScan && (marker == 0 || marker >= 0xd0 && marker <= 0xd7) {
			continue
		}
		if marker == 0xd9 {
			if !sawScan || count != total {
				break
			}
			photo.data = append(photo.data, b[start:i]...)
			photo.orientation = max(1, photo.orientation)
			return photo
		}
		if marker < 0xc0 || marker >= 0xd0 && marker <= 0xd8 || len(b)-i < 2 {
			break
		}
		n := int(binary.BigEndian.Uint16(b[i:]))
		if n < 2 || n > len(b)-i {
			break
		}
		content := b[i+2 : i+n]
		i += n
		inScan = marker == 0xda
		sawScan = sawScan || inScan
		switch marker {
		// Frames, coding tables, scans, quantization and restart intervals.
		case 0xc0, 0xc1, 0xc2, 0xc3, 0xc4, 0xc5, 0xc6, 0xc7, 0xc9, 0xca, 0xcb, 0xcc, 0xcd, 0xce, 0xcf, 0xda, 0xdb, 0xdd:
			continue
		case 0xe0:
			// Keep JFIF density and color interpretation without its thumbnail.
			if len(content) >= 14 && bytes.HasPrefix(content, []byte("JFIF\x00")) {
				photo.data = append(photo.data, b[start:markerStart]...)
				photo.data = append(photo.data, 0xff, marker, 0, 16)
				photo.data = append(photo.data, content[:12]...)
				photo.data = append(photo.data, 0, 0)
				start = i
				continue
			}
		case 0xee:
			if len(content) == 12 && bytes.HasPrefix(content, []byte("Adobe")) {
				continue
			}
		case 0xe1:
			if exif, ok := bytes.CutPrefix(content, []byte("Exif\x00\x00")); ok && photo.orientation == 0 {
				photo.orientation = exifOrientation(exif)
			}
		case 0xe2:
			if icc, ok := bytes.CutPrefix(content, []byte("ICC_PROFILE\x00")); ok {
				// A split profile needs exactly one copy of each numbered part.
				if len(icc) < 3 || icc[0] == 0 || icc[0] > icc[1] || parts[icc[0]] || count > 0 && int(icc[1]) != total {
					return jpegPhoto{}
				}
				parts[icc[0]] = true
				total = int(icc[1])
				count++
				photo.profile = append(photo.profile, b[markerStart:i]...)
				continue
			}
		}
		photo.data = append(photo.data, b[start:markerStart]...)
		start = i
	}
	return jpegPhoto{}
}

func exifOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var order binary.ByteOrder = binary.BigEndian
	if string(t[:4]) == "II\x2a\x00" {
		order = binary.LittleEndian
	} else if string(t[:4]) != "MM\x00\x2a" {
		return 1
	}
	at := int64(order.Uint32(t[4:]))
	if at < 8 || at+2 > int64(len(t)) {
		return 1
	}
	entries := t[at+2:]
	for n := int(order.Uint16(t[at:])); n > 0 && len(entries) >= 12; n, entries = n-1, entries[12:] {
		if order.Uint16(entries) == 0x0112 && order.Uint16(entries[2:]) == 3 && order.Uint32(entries[4:]) == 1 {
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
func uprightJPEG(ctx context.Context, photo jpegPhoto, limit int64) ([]byte, error) {
	select {
	case turning <- struct{}{}:
		defer func() { <-turning }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	decoded, err := jpeg.Decode(bytes.NewReader(photo.data))
	if err != nil {
		return nil, err
	}
	turned := turnedImage(decoded, photo.orientation)
	if turned == nil {
		return nil, errNotTurned
	}
	profile := photo.profile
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
