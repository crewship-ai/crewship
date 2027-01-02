package wordcraft

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// The engine runs the pairs of one replace_text call one after another, each
// on the text the one before left. The caller looked for all of them in the
// document it read. Here the call is run on that text first, by the engine's
// rules, and refused when the two readings differ.

// deletedText stands in a text for what tracked changes deleted: the engine
// finds nothing across it.
const deletedText = '\uffff'

// finder finds one literal text as the engine's Find does.
type finder struct {
	re        *regexp.Regexp
	wholeWord bool
}

func newFinder(find string, matchCase, wholeWord bool) finder {
	pattern := regexp.QuoteMeta(find)
	if !matchCase {
		pattern = "(?i)" + pattern
	}
	return finder{regexp.MustCompile(pattern), wholeWord}
}

// in returns where the text is found, as byte ranges from left to right.
func (f finder) in(text string) [][2]int {
	var out [][2]int
	for from := 0; from < len(text); {
		at := f.re.FindStringIndex(text[from:])
		if at == nil {
			break
		}
		start, end := from+at[0], from+at[1]
		if f.wholeWord && !(wordEdge(text, start) && wordEdge(text, end)) {
			_, size := utf8.DecodeRuneInString(text[start:])
			from = start + size
			continue
		}
		out = append(out, [2]int{start, end})
		from = end
	}
	return out
}

// wordEdge is \b of the engine's regular expressions, which knows the letters
// of every language (Go's knows only ASCII).
func wordEdge(text string, at int) bool {
	before, _ := utf8.DecodeLastRuneInString(strings.TrimRight(text[:at], string(deletedText)))
	after, _ := utf8.DecodeRuneInString(strings.TrimLeft(text[at:], string(deletedText)))
	return wordRune(before) != wordRune(after)
}

func wordRune(r rune) bool {
	return r != utf8.RuneError && (r == '\u200c' || r == '\u200d' ||
		unicode.In(r, unicode.L, unicode.M, unicode.Nd, unicode.Nl, unicode.Pc, unicode.Other_Alphabetic))
}

type replacement struct {
	find, with string
	finder     finder
}

// maxTracedText bounds one paragraph while its replacements are traced: state
// holds two numbers for each byte, and a short text found often can become a
// long one each time.
const maxTracedText = 1 << 20

// size is how long the text gets when what is found becomes with.
func (s state) size(found [][2]int, with string) int {
	n := len(s.text)
	for _, f := range found {
		n += len(with) - (f[1] - f[0])
	}
	return n
}

func tooLong(size, limit int) error {
	r := craftagent.Refuse(craftagent.ReasonTooLarge, map[string]int{"bytes": size, "max_bytes": limit})
	r.Message = "These replacements make one paragraph too long for one call. Nothing was changed."
	r.Hint = "Split them into several calls, and read the document again between them."
	return r
}

// original marks a byte of the document's own text in state.from.
const original = -1

// state is a text part way through the call. For each byte, from is the pair
// that put it in, or original, and at its place in the original text.
type state struct {
	text     string
	from, at []int
}

func (s state) replace(found [][2]int, pair int, with string) state {
	var out state
	var b strings.Builder
	keep := func(a, z int) {
		b.WriteString(s.text[a:z])
		out.from, out.at = append(out.from, s.from[a:z]...), append(out.at, s.at[a:z]...)
	}
	last := 0
	for _, f := range found {
		keep(last, f[0])
		b.WriteString(with)
		for range len(with) {
			out.from, out.at = append(out.from, pair), append(out.at, original)
		}
		last = f[1]
	}
	keep(last, len(s.text))
	out.text = b.String()
	return out
}

// conflict refuses pairs that can't run in one call on this text, which may
// get limit bytes long.
func conflict(text string, pairs []replacement, limit int) error {
	name := func(i int) string { return strconv.Quote(cut(pairs[i].find, 80)) }
	const apart = "; send them in separate calls, and read the document between them"
	found := make([][][2]int, len(pairs))
	owner := make([]int, len(text)) // the pair, from 1, that found the byte
	var run []int                   // the pairs with something to replace here
	for i, p := range pairs {
		found[i] = p.finder.in(text)
		if len(found[i]) > 0 {
			run = append(run, i)
		}
		for _, f := range found[i] {
			for b := f[0]; b < f[1]; b++ {
				if owner[b] != 0 {
					return invalid(name(owner[b]-1) + " and " + name(i) + " overlap in " + strconv.Quote(cut(text, 80)) + apart)
				}
				owner[b] = i + 1
			}
		}
	}
	if len(run) == 0 {
		return nil
	}
	if len(text) > limit {
		return tooLong(len(text), limit)
	}
	now := state{text: text, from: slices.Repeat([]int{original}, len(text)), at: make([]int, len(text))}
	for i := range now.at {
		now.at[i] = i
	}
	for _, step := range run {
		here := pairs[step].finder.in(now.text)
		if size := now.size(here, pairs[step].with); size > limit {
			return tooLong(size, limit)
		}
		now = now.replace(here, step, pairs[step].with)
		for i, p := range pairs {
			var left [][2]int // what the pair still has to replace, in the original
			for _, f := range p.finder.in(now.text) {
				from := now.from[f[0]:f[1]]
				switch {
				case !slices.ContainsFunc(from, func(by int) bool { return by != original }):
					left = append(left, [2]int{now.at[f[0]], now.at[f[1]-1] + 1})
				case i > step || slices.ContainsFunc(from, func(by int) bool { return by != original && by != i }):
					return invalid("replacing " + name(step) + " makes " + name(i) + " appear where the document does not have it" + apart)
				}
			}
			var want [][2]int
			if i > step {
				want = found[i]
			}
			if !slices.Equal(left, want) {
				return invalid("replacing " + name(step) + " changes where " + name(i) + " is found" + apart)
			}
		}
	}
	return nil
}

// liveText is a paragraph's text with deletedText for each part that tracked
// changes deleted.
func liveText(text string, runs any) string {
	list, _ := runs.([]any)
	var b strings.Builder
	off := 0
	for _, r := range list {
		run, _ := r.(map[string]any)
		n, ok := run["len"].(json.Number)
		size, err := strconv.Atoi(n.String())
		if !ok || err != nil || size < 0 || size > len(text)-off {
			return text
		}
		if props, _ := run["props"].(map[string]any); props["del"] != nil {
			b.WriteRune(deletedText)
		} else {
			b.WriteString(text[off : off+size])
		}
		off += size
	}
	return b.String() + text[off:]
}
