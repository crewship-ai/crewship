package photo

import (
	"encoding/binary"
	"math"
)

// colors converts the 8-bit values of a picture to linear light and then to
// the primaries of sRGB.
type colors struct {
	curve  [3]*[256]float32
	matrix [3][3]float32
}

var (
	// linear is sRGB's own curve, encoded its inverse in 1/65535 steps, fine
	// enough that every 8-bit value comes back as it was.
	linear  [256]float32
	encoded [1 << 16]uint8
)

func init() {
	for i := range linear {
		linear[i] = float32(srgbToLinear(float64(i) / 255))
	}
	for i := range encoded {
		v := float64(i) / 65535
		if v <= 0.0031308 {
			v *= 12.92
		} else {
			v = 1.055*math.Pow(v, 1/2.4) - 0.055
		}
		encoded[i] = uint8(v*255 + 0.5)
	}
}

func srgbToLinear(v float64) float64 {
	if v <= 0.04045 {
		return v / 12.92
	}
	return math.Pow((v+0.055)/1.055, 2.4)
}

// toByte encodes linear light, clamping what sRGB cannot hold.
func toByte(v float32) uint8 {
	if !(v > 0) {
		return 0
	}
	if v >= 1 {
		return 255
	}
	return encoded[int(v*65535+0.5)]
}

// xyzToSRGB leads from the profile connection space (D50) to linear sRGB.
var xyzToSRGB = [3][3]float64{
	{3.1338561, -1.6168667, -0.4906146},
	{-0.9787684, 1.9161415, 0.0334540},
	{0.0719453, -0.2289914, 1.4052427},
}

func displayP3() *colors {
	c := newColors([3][3]float64{{0.515121, 0.241196, -0.001053}, {0.291977, 0.692245, 0.041885}, {0.157104, 0.066574, 0.784073}})
	c.curve = [3]*[256]float32{&linear, &linear, &linear}
	return c
}

// newColors takes the red, green and blue primaries as XYZ. It returns nil
// for primaries whose white is not white, which no real profile has.
func newColors(primaries [3][3]float64) *colors {
	c := &colors{}
	same := true
	for row := range 3 {
		var m [3]float64
		for col := range 3 {
			for k := range 3 {
				m[col] += xyzToSRGB[row][k] * primaries[col][k]
			}
		}
		white := m[0] + m[1] + m[2]
		if !(math.Abs(white-1) < 0.05) {
			return nil
		}
		for col := range 3 {
			c.matrix[row][col] = float32(m[col] / white) // greys stay grey
			want := 0.0
			if row == col {
				want = 1
			}
			same = same && math.Abs(m[col]/white-want) < 0.005
		}
	}
	if same { // sRGB's own primaries, rounded in the profile
		c.matrix = [3][3]float32{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}
	}
	return c
}

// iccColors reads a profile made of three primaries and curves, which those
// of cameras, phones and screens are (Display P3, Adobe RGB), or of one curve
// for greys. Any other is ignored, and the picture taken as sRGB.
func iccColors(p []byte) *colors {
	if len(p) < 132 || string(p[36:40]) != "acsp" || string(p[20:24]) != "XYZ " {
		return nil
	}
	tags := map[string][]byte{}
	count := binary.BigEndian.Uint32(p[128:])
	for entry := p[132:]; count > 0 && len(entry) >= 12; count, entry = count-1, entry[12:] {
		at, size := uint64(binary.BigEndian.Uint32(entry[4:])), uint64(binary.BigEndian.Uint32(entry[8:]))
		if at+size <= uint64(len(p)) {
			tags[string(entry[:4])] = p[at : at+size]
		}
	}
	switch string(p[16:20]) {
	case "GRAY":
		curve := iccCurve(tags["kTRC"])
		if curve == nil {
			return nil
		}
		return &colors{[3]*[256]float32{curve, curve, curve}, [3][3]float32{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}}
	case "RGB ":
		var primaries [3][3]float64
		var curves [3]*[256]float32
		for i, name := range []string{"r", "g", "b"} {
			xyz := tags[name+"XYZ"]
			if curves[i] = iccCurve(tags[name+"TRC"]); curves[i] == nil || len(xyz) < 20 {
				return nil
			}
			for k := range 3 {
				primaries[i][k] = fixed(xyz[8+4*k:])
			}
		}
		c := newColors(primaries)
		if c != nil {
			c.curve = curves
		}
		return c
	}
	return nil
}

func fixed(b []byte) float64 { return float64(int32(binary.BigEndian.Uint32(b))) / 65536 }

func iccCurve(tag []byte) *[256]float32 {
	if len(tag) < 12 {
		return nil
	}
	var f func(float64) float64
	switch string(tag[:4]) {
	case "curv":
		n := int64(binary.BigEndian.Uint32(tag[8:]))
		table := tag[12:]
		if n > int64(len(table)/2) {
			return nil
		}
		value := func(i int) float64 { return float64(binary.BigEndian.Uint16(table[2*i:])) }
		switch n {
		case 0:
			f = func(x float64) float64 { return x }
		case 1:
			gamma := value(0) / 256
			f = func(x float64) float64 { return math.Pow(x, gamma) }
		default:
			f = func(x float64) float64 {
				at := x * float64(n-1)
				i := min(int(at), int(n)-2)
				part := at - float64(i)
				return (value(i)*(1-part) + value(i+1)*part) / 65535
			}
		}
	case "para":
		kind := binary.BigEndian.Uint16(tag[8:])
		need := []int{1, 3, 4, 5, 7}
		if int(kind) >= len(need) || len(tag) < 12+4*need[kind] {
			return nil
		}
		var v [7]float64 // g a b c d e f
		for i := range need[kind] {
			v[i] = fixed(tag[12+4*i:])
		}
		g, a, b, c, d, e, h := v[0], v[1], v[2], v[3], v[4], v[5], v[6]
		switch kind {
		case 0:
			a, d = 1, math.Inf(-1)
		case 1:
			c, d = 0, -b/a
		case 2:
			e, h, c, d = c, c, 0, -b/a
		}
		f = func(x float64) float64 {
			if x >= d {
				return math.Pow(a*x+b, g) + e
			}
			return c*x + h
		}
	default:
		return nil
	}
	out := &[256]float32{}
	for i := range out {
		v := f(float64(i) / 255)
		if !(v > 0) {
			v = 0
		}
		out[i] = float32(min(v, 1))
	}
	return out
}
