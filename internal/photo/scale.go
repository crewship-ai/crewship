package photo

import (
	"context"
	"image"
	"image/color"
)

// pixelRows returns a reader of one row as red, green, blue and alpha, not
// multiplied. Reading by rows keeps a second copy of a large picture out of
// memory.
func pixelRows(img image.Image, videoRange bool) func(y int, row []uint8) {
	b := img.Bounds()
	switch m := img.(type) {
	case *image.NRGBA:
		return func(y int, row []uint8) { copy(row, m.Pix[y*m.Stride:]) }
	case *image.RGBA: // the decoders use it for opaque pictures only
		return func(y int, row []uint8) { copy(row, m.Pix[y*m.Stride:]) }
	case *image.Gray:
		return func(y int, row []uint8) {
			for x, v := range m.Pix[y*m.Stride:][:b.Dx()] {
				row[4*x], row[4*x+1], row[4*x+2], row[4*x+3] = v, v, v, 255
			}
		}
	case *image.YCbCr:
		return yCbCrRows(m, videoRange)
	case *image.NYCbCrA:
		colors := yCbCrRows(&m.YCbCr, videoRange)
		return func(y int, row []uint8) {
			colors(y, row)
			for x, a := range m.A[y*m.AStride:][:b.Dx()] {
				row[4*x+3] = a
			}
		}
	}
	return func(y int, row []uint8) {
		for x := range b.Dx() {
			c := color.NRGBAModel.Convert(img.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
			row[4*x], row[4*x+1], row[4*x+2], row[4*x+3] = c.R, c.G, c.B, c.A
		}
	}
}

func yCbCrRows(m *image.YCbCr, videoRange bool) func(y int, row []uint8) {
	convert := color.YCbCrToRGB
	if videoRange {
		convert = videoToRGB
	}
	left, top := m.Rect.Min.X, m.Rect.Min.Y
	return func(y int, row []uint8) {
		for x := range m.Rect.Dx() {
			c := m.COffset(left+x, top+y)
			row[4*x], row[4*x+1], row[4*x+2] = convert(m.Y[m.YOffset(left+x, top+y)], m.Cb[c], m.Cr[c])
			row[4*x+3] = 255
		}
	}
}

// videoToRGB: a lossy WebP keeps black at 16 and white at 235, as video does,
// while the decoder's image type stands for JPEG's full range.
func videoToRGB(y, cb, cr uint8) (r, g, b uint8) {
	l, u, v := 76309*(int32(y)-16), int32(cb)-128, int32(cr)-128
	clamp := func(v int32) uint8 { return uint8(min(max((v+1<<15)>>16, 0), 255)) }
	return clamp(l + 104597*v), clamp(l - 25675*u - 53279*v), clamp(l + 132201*u)
}

// scale converts a picture of w x h to sRGB with its longer side at most limit.
// Every pixel of the result is the mean of the area it covers, in linear light
// and weighted by alpha. Each source row is read once.
func scale(ctx context.Context, w, h, limit int, read func(int, []uint8), c *colors) (*image.NRGBA, error) {
	dw, dh := w, h
	if longer := max(w, h); longer > limit {
		dw, dh = max(1, (w*limit+longer/2)/longer), max(1, (h*limit+longer/2)/longer)
	}
	curves := [3]*[256]float32{&linear, &linear, &linear}
	if c != nil {
		curves = c.curve
	}
	out := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	pixels := make([]uint8, 4*w)
	across := make([]float32, 4*dw)                           // one source row, already dw wide
	sum, next := make([]float32, 4*dw), make([]float32, 4*dw) // this row of the result and the one after
	parts := spread(w, dw)
	for y, rows := 0, spread(h, dh); y < h; y++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		read(y, pixels)
		clear(across)
		for x := range w {
			p, part := pixels[4*x:4*x+4:4*x+4], parts[x]
			alpha := float32(p[3]) / 255
			r, g, b := curves[0][p[0]]*alpha, curves[1][p[1]]*alpha, curves[2][p[2]]*alpha
			to := across[4*part.at:]
			to[0] += r * part.here
			to[1] += g * part.here
			to[2] += b * part.here
			to[3] += alpha * part.here
			if part.after > 0 {
				to[4] += r * part.after
				to[5] += g * part.after
				to[6] += b * part.after
				to[7] += alpha * part.after
			}
		}
		row := rows[y]
		for i, v := range across {
			sum[i] += v * row.here
		}
		if row.after > 0 {
			for i, v := range across {
				next[i] += v * row.after
			}
		}
		if y+1 == h || rows[y+1].at != row.at {
			writeRow(out.Pix[row.at*out.Stride:][:4*dw], sum, c)
			sum, next = next, sum
			clear(next)
		}
	}
	return out, nil
}

// share is how much one source pixel adds to the pixel at of the result and to
// the one after it.
type share struct {
	at          int
	here, after float32
}

func spread(n, dn int) []share {
	out := make([]share, n)
	for i := range out {
		// In units where a source pixel is dn long and one of the result n.
		from, to := i*dn, (i+1)*dn
		at := from / n
		after := max(0, to-(at+1)*n)
		out[i] = share{at, float32(dn-after) / float32(n), float32(after) / float32(n)}
	}
	return out
}

func writeRow(row []uint8, sum []float32, c *colors) {
	for i := 0; i < len(sum); i += 4 {
		alpha := uint8(min(sum[i+3], 1)*255 + 0.5)
		if alpha == 0 {
			continue // no colour under full transparency
		}
		r, g, b := sum[i]/sum[i+3], sum[i+1]/sum[i+3], sum[i+2]/sum[i+3]
		if c != nil {
			m := &c.matrix
			r, g, b = m[0][0]*r+m[0][1]*g+m[0][2]*b, m[1][0]*r+m[1][1]*g+m[1][2]*b, m[2][0]*r+m[2][1]*g+m[2][2]*b
		}
		row[i], row[i+1], row[i+2], row[i+3] = toByte(r), toByte(g), toByte(b), alpha
	}
}

// upright applies an EXIF orientation.
func upright(m *image.NRGBA, orientation int) *image.NRGBA {
	if orientation == 1 {
		return m
	}
	w, h := m.Rect.Dx(), m.Rect.Dy()
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}
	out := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for y := range dh {
		for x := range dw {
			sx, sy := x, y
			if orientation >= 5 {
				sx, sy = y, x
			}
			switch orientation {
			case 2, 7, 8, 3:
				sx = w - 1 - sx
			}
			switch orientation {
			case 3, 4, 6, 7:
				sy = h - 1 - sy
			}
			copy(out.Pix[y*out.Stride+4*x:][:4], m.Pix[sy*m.Stride+4*sx:])
		}
	}
	return out
}
