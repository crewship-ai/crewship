package cadcraft

import (
	"context"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The engine works every dimension out again from its points and ignores the
// value stored with it. A wrong number is worse than a missing one, so the
// host compares three things for every dimension: its points with its stored
// value, and the text its own CAD drew for it with the text in the PDF.

// dimension is one DIMENSION record.
type dimension struct {
	kind         int
	at           map[int]float64 // coordinates, angles and the stored value, by group code
	text         string          // written by hand; "<>" stands for the measured value
	block, layer string          // the block its CAD drew it in
	hidden       bool
}

// measures reports whether the points of d give its stored value. A dimension
// without one passes: there is nothing to compare.
func (d dimension) measures() bool {
	stored, ok := d.at[42]
	if !ok || stored <= 0 {
		return true
	}
	x := func(code int) float64 { return d.at[code] }
	between := func(a, b int) float64 { return math.Hypot(x(b)-x(a), x(b+10)-x(a+10)) }
	angle := func(a, b, c, e int) float64 { // of a→b and c→e
		turn := math.Atan2(x(e+10)-x(c+10), x(e)-x(c)) - math.Atan2(x(b+10)-x(a+10), x(b)-x(a))
		return math.Abs(math.Remainder(turn, 2*math.Pi))
	}
	var values []float64
	switch d.kind & 7 {
	case 0:
		sin, cos := math.Sincos(x(50) * math.Pi / 180)
		values = []float64{math.Abs((x(14)-x(13))*cos + (x(24)-x(23))*sin)}
	case 1:
		values = []float64{between(13, 14)}
	case 2: // where the arc lies picks one of the angles two lines make
		a := angle(13, 14, 15, 10)
		values = []float64{a, math.Pi - a, math.Pi + a, 2*math.Pi - a}
	case 3, 4:
		values = []float64{between(10, 15)}
	case 5:
		a := angle(15, 13, 15, 14)
		values = []float64{a, 2*math.Pi - a}
	case 6:
		sin, cos := math.Sincos(-x(51) * math.Pi / 180)
		dx, dy := x(13)-x(10), x(23)-x(20)
		values = []float64{math.Abs(dy*cos - dx*sin)}
		if d.kind&64 != 0 {
			values[0] = math.Abs(dx*cos + dy*sin)
		}
	default:
		return false
	}
	for _, v := range values {
		if math.Abs(v-stored) <= 1e-6+1e-4*stored {
			return true
		}
	}
	return false
}

// shows is what a reader has to find in the PDF for d; drawn are the texts of
// the blocks the dimensions were drawn in.
func (d dimension) shows(drawn map[string][]string) []string {
	var out []string
	for _, s := range d.source(drawn) {
		for _, line := range plainLines(s) {
			if line = comparable(line); line != "" {
				out = append(out, line)
			}
		}
	}
	return out
}

// source are the texts shows reads, as the file has them.
func (d dimension) source(drawn map[string][]string) []string {
	if texts := drawn[strings.ToUpper(d.block)]; len(texts) > 0 {
		return texts
	}
	return strings.Split(d.text, "<>")
}

var (
	mtextCode   = regexp.MustCompile(`\\[ACcFfHQTWp][^;\\{}]*;|\\[LlOoKk]|\\U\+[0-9A-Fa-f]{4}|[{}]`)
	textSymbol  = regexp.MustCompile(`%%[A-Za-z%]`)
	plainNumber = regexp.MustCompile(`[0-9]*[.,]?[0-9]+`)
)

// plainLines are the lines of a TEXT or MTEXT without formatting. A stacked
// fraction ends the comparison: how it is set is up to who draws it.
func plainLines(s string) []string {
	s, _, _ = strings.Cut(s, `\S`)
	s = strings.NewReplacer(`\P`, "\n", `\X`, "\n", `\~`, " ").Replace(s)
	return strings.Split(textSymbol.ReplaceAllString(mtextCode.ReplaceAllString(s, ""), ""), "\n")
}

// comparable is s without spaces and signs outside ASCII, whose encoding and
// shape differ between programs, and with every number in one form: 100,50
// and 100.5 say the same.
func comparable(s string) string {
	s = strings.Map(func(r rune) rune {
		if r <= ' ' || r > '~' {
			return -1
		}
		return r
	}, s)
	return plainNumber.ReplaceAllStringFunc(s, func(n string) string {
		if v, err := strconv.ParseFloat(strings.Replace(n, ",", ".", 1), 64); err == nil {
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
		return n
	})
}

// lacking returns the wanted texts that are not among the lines as often as
// they are wanted. A number inside a longer one is another number. When ctx
// ends the result means nothing.
func lacking(ctx context.Context, lines, wanted []string) map[string]bool {
	need := map[string]int{}
	for _, w := range wanted {
		need[w]++
	}
	digit := func(c byte) bool { return c >= '0' && c <= '9' || c == '.' || c == ',' }
	out := map[string]bool{}
	for w, n := range need {
		if ctx.Err() != nil {
			return out
		}
		for _, line := range lines {
			for from := 0; n > 0; {
				i := strings.Index(line[from:], w)
				if i < 0 {
					break
				}
				start, end := from+i, from+i+len(w)
				if !(start > 0 && digit(line[start]) && digit(line[start-1])) && !(end < len(line) && digit(line[end-1]) && digit(line[end])) {
					n--
				}
				from = end
			}
		}
		if n > 0 {
			out[w] = true
		}
	}
	return out
}

// WrongDimension is a dimension the plot would show with another number than
// the drawing's own CAD gives it.
type WrongDimension struct {
	// Kind is length, angle, diameter, radius or ordinate.
	Kind string `json:"kind"`
	// Value is what the file says, for finding the dimension in the drawing.
	Value string `json:"value"`
	Layer string `json:"layer,omitempty"`
}

// maxWrongDimensions is how many are named; the first ones are enough to see
// what is the matter.
const maxWrongDimensions = 5

// DimensionError names the dimensions behind an ErrPlotDimension.
type DimensionError struct{ Dimensions []WrongDimension }

func (e *DimensionError) Error() string { return ErrPlotDimension.Error() }
func (e *DimensionError) Unwrap() error { return ErrPlotDimension }

func (e *DimensionError) add(d dimension, value string) {
	if len(e.Dimensions) < maxWrongDimensions {
		e.Dimensions = append(e.Dimensions, WrongDimension{Kind: d.name(), Value: short(value), Layer: short(d.layer)})
	}
}

// short keeps a text of the file to a size that can be shown in a sentence.
func short(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

func (d dimension) name() string {
	return [...]string{"length", "length", "angle", "diameter", "radius", "angle", "ordinate", "length"}[d.kind&7]
}

// stored is the value of d in the file as a person reads it.
func (d dimension) stored() string {
	v := d.at[42]
	if d.name() == "angle" {
		v *= 180 / math.Pi
	}
	return strconv.FormatFloat(math.Round(v*1e4)/1e4, 'f', -1, 64)
}

// unchecked reports whether the number of d could not be compared with
// anything: the file has neither a stored value nor a text of its own CAD.
func (d dimension) unchecked(drawn map[string][]string) bool {
	return !(d.at[42] > 0) && len(drawn[strings.ToUpper(d.block)]) == 0 && (d.text == "" || strings.Contains(d.text, "<>"))
}
