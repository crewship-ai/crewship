package cadcraft

import (
	"encoding/json"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A stretch names an area, not objects, and the engine draws anew each
// dimension the area crosses. This file decides whether the new drawing of a
// dimension the call does not name is one the stretch can have made.

// stretchedDimension reports whether dimension h, which reaches into the area
// (reaches), was rightly drawn anew. One whose own points stayed has to be as
// before: its record, its look and its text. One whose points moved had them
// in the area and moved by the distance of the call, and shows the size
// between the new points; a text typed by hand stays.
func stretchedDimension(h string, params json.RawMessage, a, b *drawing) bool {
	ea, eb := a.Entities[h], b.Entities[h]
	before, after := definitionPoints(ea), definitionPoints(eb)
	moved := false
	for code, p := range before {
		q, ok := after[code]
		if !ok {
			return false
		}
		moved = moved || !near(p[0], q[0]) || !near(p[1], q[1])
	}
	if !sameRecord(ea, eb, moved) {
		return false
	}
	if !moved {
		return sameContent(a, dimensionBlock(ea), b, dimensionBlock(eb))
	}
	return stretchMoves(params, before, after) && showsItsSize(a, ea, b, eb)
}

// sameRecord compares the dimensions themselves, but for the name of the
// generated block. Points and the stored size (42) go with a move.
func sameRecord(a, b *entity, moved bool) bool {
	record := func(e *entity) []group {
		return slices.DeleteFunc(visible(e), func(g group) bool {
			point := g.Code >= 10 && g.Code <= 16 || g.Code >= 20 && g.Code <= 26 || g.Code >= 30 && g.Code <= 36
			return g.Code == 2 || moved && (point || g.Code == 42)
		})
	}
	return slices.EqualFunc(record(a), record(b), sameGroup)
}

func sameGroup(a, b group) bool {
	return a.Code == b.Code && (a.Value == b.Value || real(a.Code) && near(number(a.Value), number(b.Value)))
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-9*math.Max(1, math.Abs(a)) }

// definitionPoints are the points a dimension is made from, by group code: 10
// and 13 to 16, and 11, its text, only where a person put it. The engine
// computes any other text position.
func definitionPoints(e *entity) map[int][2]float64 {
	out := map[int][2]float64{}
	x := map[int]float64{}
	for _, g := range ownGroups(e) {
		if g.Code == 10 || g.Code == 11 || g.Code >= 13 && g.Code <= 16 {
			x[g.Code] = number(g.Value)
		} else if left, ok := x[g.Code-10]; ok && g.Code >= 20 && g.Code <= 26 {
			out[g.Code-10] = [2]float64{left, number(g.Value)}
		}
	}
	if kind, _ := strconv.Atoi(value(e, 70)); kind&128 == 0 {
		delete(out, 11)
	}
	return out
}

func number(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// ownGroups are the groups before the extended data.
func ownGroups(e *entity) []group {
	if i := slices.IndexFunc(e.Groups, func(g group) bool { return g.Code == 1001 }); i >= 0 {
		return e.Groups[:i]
	}
	return e.Groups
}

func value(e *entity, code int) string {
	for _, g := range ownGroups(e) {
		if g.Code == code {
			return g.Value
		}
	}
	return ""
}

// stretchMoves reports whether the points went as the stretch moves them: each
// one in the area by the distance of the call, and no other. A fence has no
// area: what it crosses moves whole (reaches tells whether it comes near).
func stretchMoves(params json.RawMessage, before, after map[int][2]float64) bool {
	var p struct {
		Fence           []callPoint `json:"fence"`
		Delta, From, To *callPoint
	}
	inside := stretchArea(params)
	if json.Unmarshal(params, &p) != nil || inside == nil && len(p.Fence) < 2 {
		return false
	}
	by := p.Delta
	if by == nil {
		if p.From == nil || p.To == nil {
			return false
		}
		by = &callPoint{p.To[0] - p.From[0], p.To[1] - p.From[1]}
	}
	for code, q := range before {
		mayMove, mayStay := true, false
		if inside != nil {
			mayMove, mayStay = false, false
			// On the edge the last digit decides, so there both will do.
			ex, ey := 1e-9*math.Max(1, math.Abs(q[0])), 1e-9*math.Max(1, math.Abs(q[1]))
			for _, d := range [][2]float64{{0, 0}, {ex, ey}, {ex, -ey}, {-ex, ey}, {-ex, -ey}} {
				if inside(q[0]+d[0], q[1]+d[1]) {
					mayMove = true
				} else {
					mayStay = true
				}
			}
			// The engine leaves the points of a radius, diameter or angle (15, 16).
			mayStay = mayStay || code == 15 || code == 16
		}
		r := after[code]
		moved := near(q[0]+by[0], r[0]) && near(q[1]+by[1], r[1])
		stayed := near(q[0], r[0]) && near(q[1], r[1])
		if !(mayMove && moved || mayStay && stayed) {
			return false
		}
	}
	return true
}

// sameContent compares two generated blocks entity by entity: type, geometry,
// text and look. Handles, owners and zeros, which a save may add, are left out.
func sameContent(a *drawing, blockA string, b *drawing, blockB string) bool {
	rest := blockContent(b, blockB)
	content := blockContent(a, blockA)
	if len(content) == 0 || len(content) != len(rest) {
		return false
	}
	for _, e := range content {
		i := slices.IndexFunc(rest, func(o *entity) bool {
			return e.Type == o.Type && slices.EqualFunc(visible(e), visible(o), sameGroup)
		})
		if i < 0 {
			return false
		}
		rest = slices.Delete(rest, i, i+1)
	}
	return true
}

func blockContent(d *drawing, block string) []*entity {
	var out []*entity
	for _, e := range d.Entities {
		if block != "" && e.Block == block {
			out = append(out, e)
		}
	}
	return out
}

func visible(e *entity) []group {
	var out []group
	for _, g := range e.Groups {
		if pointer(g.Code) || g.Code == 100 || g.Code == 102 || real(g.Code) && near(0, number(g.Value)) {
			continue
		}
		out = append(out, g)
	}
	return out
}

// showsItsSize reports whether the drawn dimension eb shows the size between
// its points, in the way ea showed its own.
func showsItsSize(a *drawing, ea *entity, b *drawing, eb *entity) bool {
	typed := value(ea, 1)
	was, is := shownText(a, dimensionBlock(ea)), shownText(b, dimensionBlock(eb))
	if typed != "" && !strings.Contains(typed, "<>") {
		return was == is
	}
	sizeA, okA := dimensionSize(a, ea)
	sizeB, okB := dimensionSize(b, eb)
	if !okA || !okB {
		return false
	}
	// Group 42, which other programs read, has the size too; angles in radians.
	stored := number(value(eb, 42))
	if angular(eb) {
		stored *= 180 / math.Pi
	}
	if math.Abs(stored-sizeB) > 1e-6*math.Max(1, math.Abs(sizeB)) {
		return false
	}
	f, ok := formatOf(a, ea)
	if !ok {
		return false
	}
	wordsA, numbersA := f.split(was)
	wordsB, numbersB := f.split(is)
	if !slices.Equal(wordsA, wordsB) || len(numbersA) != len(numbersB) {
		return false
	}
	// A number is the size, a limit that goes with it, the size in the
	// alternate unit, or one that does not depend on it (a tolerance).
	shown := false
	for i, y := range numbersB {
		x := numbersA[i]
		step := math.Max(f.step(x.text), f.step(y.text))
		follows := func(factor, step float64) bool {
			return math.Abs((y.value-factor*sizeB)-(x.value-factor*sizeA)) <= 2*step
		}
		switch {
		case math.Abs(y.value-sizeB) <= f.step(y.text) && math.Abs(x.value-sizeA) <= f.step(x.text), f.limits && follows(1, step):
			shown = true
		case y.text == x.text:
		case f.alternate != 0 && follows(f.alternate, f.alternateStep):
		default:
			return false
		}
	}
	return shown
}

func dimensionKind(e *entity) int {
	kind, _ := strconv.Atoi(value(e, 70))
	return kind & 7
}

func angular(e *entity) bool { return dimensionKind(e) == 2 || dimensionKind(e) == 5 }

// dimensionSize is what a dimension measures between its points, times the
// linear factor of its style; an angle in degrees. ok is false for a kind
// whose size its points alone do not give (an arc length).
func dimensionSize(d *drawing, e *entity) (size float64, ok bool) {
	p := definitionPoints(e)
	has := func(codes ...int) bool {
		return !slices.ContainsFunc(codes, func(c int) bool { _, ok := p[c]; return !ok })
	}
	dist := func(i, j int) float64 { return math.Hypot(p[j][0]-p[i][0], p[j][1]-p[i][1]) }
	towards := func(i, j int) float64 { return math.Atan2(p[j][1]-p[i][1], p[j][0]-p[i][0]) }
	switch kind := dimensionKind(e); {
	case kind == 0 && has(13, 14):
		angle := number(value(e, 50)) * math.Pi / 180
		size = math.Abs((p[14][0]-p[13][0])*math.Cos(angle) + (p[14][1]-p[13][1])*math.Sin(angle))
	case kind == 1 && has(13, 14) && !slices.Contains(e.Groups, group{1000, "ARCLEN"}):
		size = dist(13, 14)
	case (kind == 3 || kind == 4) && has(10, 15):
		size = dist(10, 15)
	case kind == 6 && has(10, 13) && near(0, number(value(e, 51))):
		axis := 1
		if flags, _ := strconv.Atoi(value(e, 70)); flags&64 != 0 {
			axis = 0
		}
		size = math.Abs(p[13][axis] - p[10][axis])
	case kind == 2 && has(10, 13, 14, 15), kind == 5 && has(13, 14, 15):
		between := towards(15, 13) - towards(15, 14)
		if kind == 2 {
			between = towards(13, 14) - towards(15, 10)
		}
		between = math.Abs(math.Remainder(between, 2*math.Pi)) * 180 / math.Pi
		// The same points make the angle and the ones that complete it; the
		// stored value says which one it is.
		stored := number(value(e, 42)) * 180 / math.Pi
		choices := []float64{between, 360 - between}
		if kind == 2 {
			choices = append(choices, 180-between, 180+between)
		}
		return slices.MinFunc(choices, func(x, y float64) int {
			return int(math.Copysign(1, math.Abs(x-stored)-math.Abs(y-stored)))
		}), true
	default:
		return 0, false
	}
	factor := number(dimensionVariable(d, e, 144, "1"))
	if factor < 0 { // for paper space only
		factor = -factor
		if value(e, 67) != "1" {
			factor = 1
		}
	}
	return size * factor, true
}

// dimensionVariable is a setting of a dimension's style by its group code, or
// the dimension's own (ACAD extended data, DSTYLE).
func dimensionVariable(d *drawing, e *entity, code int, missing string) string {
	if i := slices.Index(e.Groups, group{1000, "DSTYLE"}); i >= 0 {
		list := e.Groups[i+1:]
		for k := 0; k+1 < len(list) && list[k].Code != 1001; k++ {
			if list[k].Code == 1070 {
				if list[k].Value == strconv.Itoa(code) {
					return list[k+1].Value
				}
				k++
			}
		}
	}
	for _, g := range d.Tables["DIMSTYLE/"+strings.ToUpper(value(e, 3))] {
		if g.Code == code {
			return g.Value
		}
	}
	return missing
}

// numberFormat is how a dimension writes its size.
type numberFormat struct {
	pattern         *regexp.Regexp
	scientific      bool
	smallest, round float64 // the last place, DIMRND
	limits          bool
	// alternate is the factor of the alternate unit, 0 without one.
	alternate, alternateStep float64
}

var (
	decimalNumber    = regexp.MustCompile(`\d*[.,]?\d+(?:[Ee][+-]?\d+)?`)
	feetInchesNumber = regexp.MustCompile(`(?:(\d+)'[- ]?)?(?:(\d+)/(\d+)|(\d*[.,]?\d+)(?: +(\d+)/(\d+))?)?"?`)
)

func formatOf(d *drawing, e *entity) (numberFormat, bool) {
	setting := func(code int, missing string) int {
		n, _ := strconv.Atoi(dimensionVariable(d, e, code, missing))
		return n
	}
	f := numberFormat{pattern: decimalNumber}
	if angular(e) {
		unit := setting(275, "0")
		decimals := setting(179, "0")
		if decimals < 0 {
			decimals = setting(271, "4")
		}
		f.smallest = math.Pow(10, -float64(decimals))
		return f, unit == 0 // degrees; other angle units are not read
	}
	places := float64(setting(271, "4"))
	f.smallest, f.round = math.Pow(10, -places), number(dimensionVariable(d, e, 45, "0"))
	switch setting(277, "2") {
	case 1:
		f.scientific = true
	case 3:
		f.pattern = feetInchesNumber
	case 4, 5:
		f.pattern, f.smallest = feetInchesNumber, math.Pow(2, -places)
	}
	f.limits = setting(72, "0") == 1
	if setting(170, "0") == 1 {
		f.alternate = number(dimensionVariable(d, e, 143, "25.4"))
		f.alternateStep = math.Max(math.Pow(10, -float64(setting(171, "2"))), number(dimensionVariable(d, e, 148, "0")))
	}
	return f, true
}

// step is how far a written number can be from the size it stands for.
func (f numberFormat) step(text string) float64 {
	last := f.smallest
	if i := strings.IndexAny(text, "Ee"); f.scientific && i >= 0 {
		last *= math.Pow(10, number(text[i+1:]))
	}
	return max(last, f.round)/2*(1+1e-6) + 1e-9
}

type writtenNumber struct {
	text  string
	value float64
}

// split takes a text apart into its numbers and the words around them.
func (f numberFormat) split(text string) (words []string, numbers []writtenNumber) {
	decimal := func(s string) float64 { return number(strings.Replace(s, ",", ".", 1)) }
	last := 0
	for _, m := range f.pattern.FindAllStringSubmatchIndex(text, -1) {
		part := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return text[m[2*i]:m[2*i+1]]
		}
		n := writtenNumber{text: part(0)}
		if !strings.ContainsAny(n.text, "0123456789") {
			continue // every part of feetInchesNumber can be left out
		}
		if f.pattern == decimalNumber {
			n.value = decimal(n.text)
		} else {
			n.value = 12*decimal(part(1)) + decimal(part(4))
			for _, i := range []int{2, 5} {
				if over := decimal(part(i + 1)); over != 0 {
					n.value += decimal(part(i)) / over
				}
			}
		}
		words, numbers = append(words, text[last:m[0]]), append(numbers, n)
		last = m[1]
	}
	return append(words, text[last:]), numbers
}

var (
	stackedText = regexp.MustCompile(`\\S([^;^/#]*)([\^/#])([^;]*);`)
	textCode    = regexp.MustCompile(`\\[ACFHQTWacfhqtw][^;]*;|\\[LlOoKkNn]|[{}]`)
)

// shownText is the text a generated block shows, without formatting.
func shownText(d *drawing, block string) string {
	var texts []string
	for _, e := range blockContent(d, block) {
		if e.Type != "TEXT" && e.Type != "MTEXT" {
			continue
		}
		var s strings.Builder
		for _, g := range ownGroups(e) {
			if g.Code == 1 || g.Code == 3 && e.Type == "MTEXT" {
				s.WriteString(g.Value)
			}
		}
		text := stackedText.ReplaceAllStringFunc(s.String(), func(m string) string {
			p := stackedText.FindStringSubmatch(m)
			if p[2] == "^" {
				return " " + p[1] + " " + p[3]
			}
			return " " + p[1] + "/" + p[3]
		})
		texts = append(texts, strings.TrimSpace(textCode.ReplaceAllString(text, "")))
	}
	slices.Sort(texts)
	return strings.Join(texts, "\n")
}
