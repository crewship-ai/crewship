package craftagent

import (
	"context"
	"slices"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// PDFExporter is an adapter whose engine draws a saved document as a PDF.
type PDFExporter interface {
	ExportPDF(ctx context.Context, doc Document, saved []byte) (PDFExport, error)
}

// PDFExport is the PDF of a saved document and what the document holds that
// the PDF does not show as it is.
type PDFExport struct {
	PDF []byte
	// Text is the document's visible text in pieces, each of which one line or
	// several of the PDF show whole: its body, and with Pages its page header
	// and footer. Rest: it has other text, which is not in Text.
	Text        []string
	Pages, Rest bool
	// Comments are left out of the PDF, tracked Changes shown as accepted.
	Comments, Changes int
}

// ExportPDF draws the document with the bound engine; false when the adapter
// has no such thing.
func (s EngineScoped) ExportPDF(ctx context.Context, doc Document, saved []byte) (PDFExport, bool, error) {
	e, ok := s.Adapter.(PDFExporter)
	if !ok {
		return PDFExport{}, false, nil
	}
	out, err := e.ExportPDF(s.ctx(ctx), doc, saved)
	return out, true, err
}

// PDFTextFound is how the pieces of a document's text compare with its PDF.
// Checked is less than Total when the document was too long to look for all; a
// search that was not finished does not count.
type PDFTextFound struct{ Total, Checked, Found int }

// maxPDFTextScan bounds the bytes FindPDFText reads: a few seconds.
const maxPDFTextScan = 8 << 30

// FindPDFText looks for each piece in the text of the PDF's pages: the same
// characters in the same order, on a place of its own. Letter case and white
// space don't count, since a PDF breaks lines elsewhere. A piece may go on over
// the following pages.
func FindPDFText(pieces, pages []string) PDFTextFound {
	return findPDFText(pieces, pages, maxPDFTextScan)
}

func findPDFText(pieces, pages []string, left int) PDFTextFound {
	in := make([]*pdfText, len(pages))
	for i, p := range pages {
		in[i] = newPDFText(p)
		in[i].used, in[i].next = make([]bool, len(in[i].s)), map[string]int{}
	}
	want := make([]*pdfText, len(pieces))
	for i, p := range pieces {
		want[i] = newPDFText(p)
	}
	// The longest first: "12" is not to be found in "12 hours", which another
	// piece needs.
	slices.SortStableFunc(want, func(a, b *pdfText) int { return len(b.s) - len(a.s) })
	out := PDFTextFound{Total: len(want)}
	for _, w := range want {
		found := findPiece(in, w, &left)
		if !found && left <= 0 {
			break
		}
		out.Checked++
		if found {
			out.Found++
		}
	}
	return out
}

// findPiece is false too when left ran out before the end of the search.
func findPiece(in []*pdfText, w *pdfText, left *int) bool {
	if w.s == "" {
		return true
	}
	for _, p := range in {
		if at := p.find(w, 0, len(w.s), left); at >= 0 {
			p.take(at, len(w.s))
			return true
		}
		if *left <= 0 {
			return false
		}
	}
	for i := range in {
		if *left <= 0 {
			return false
		}
		if parts := acrossPages(in[i:], w, 0, left); parts != nil {
			for k, part := range parts {
				in[i+k].take(part[0], part[1])
			}
			return true
		}
	}
	return false
}

// acrossPages finds w from byte from on split between the first pages of in,
// at least two words on each, and returns each part's place and length.
func acrossPages(in []*pdfText, w *pdfText, from int, left *int) [][2]int {
	if len(in) == 0 || *left <= 0 {
		return nil
	}
	if from > 0 {
		if at := in[0].find(w, from, len(w.s), left); at >= 0 {
			return [][2]int{{at, len(w.s) - from}}
		}
	}
	// Where a word ends, two words after from and two before the end.
	first, _ := slices.BinarySearch(w.ends, from+1)
	ends := w.ends[first:]
	if len(ends) < 3 {
		return nil
	}
	ends = ends[1 : len(ends)-1]
	n := sort.Search(len(ends), func(i int) bool { return in[0].find(w, from, ends[i], left) < 0 })
	if n == 0 || *left <= 0 {
		return nil
	}
	rest := acrossPages(in[1:], w, ends[n-1], left)
	if rest == nil {
		return nil
	}
	at := in[0].find(w, from, ends[n-1], left)
	if at < 0 { // left ran out
		return nil
	}
	return append([][2]int{{at, ends[n-1] - from}}, rest...)
}

// pdfText is a text without its white space, in lower case and compatible
// characters.
type pdfText struct {
	s string
	// apart[i]: a word may begin or end at byte i.
	apart []bool
	// ends are the bytes inside s that white space stood before.
	ends []int
	used []bool         // bytes a piece was found on
	next map[string]int // where to look for a piece found before
}

func newPDFText(text string) *pdfText {
	var b strings.Builder
	t := &pdfText{}
	gap, last := true, rune(0)
	for _, r := range norm.NFKC.String(text) {
		switch {
		case unicode.IsSpace(r) || unicode.IsControl(r):
			gap = true
			continue
		case r == '\u00ad' || r == '\ufeff' || r >= '\u200b' && r <= '\u200f':
			continue
		case r == '\u2010': // and U+2011, which NFKC makes one
			r = '-'
		}
		r = unicode.ToLower(r)
		n := b.Len()
		b.WriteRune(r)
		if gap && n > 0 {
			t.ends = append(t.ends, n)
		}
		t.apart = append(t.apart, gap || wordsApart(last, r))
		for range b.Len() - n - 1 {
			t.apart = append(t.apart, false)
		}
		gap, last = false, r
	}
	t.s, t.apart = b.String(), append(t.apart, true)
	return t
}

// find is the first place of w's bytes from to to where no other piece was
// found, or -1. It has to stand apart there: 12 is neither in 112 nor in −12.
// It gives up, also with -1, when left runs out.
func (t *pdfText) find(w *pdfText, from, to int, left *int) int {
	s := w.s[from:to]
	for at := t.next[s]; *left > 0; at++ {
		*left -= 64
		i := strings.Index(t.s[min(at, len(t.s)):], s)
		if i < 0 {
			*left -= len(t.s) - min(at, len(t.s))
			return -1
		}
		*left -= i
		at += i
		if !t.apart[at] || !t.apart[at+len(s)] {
			continue
		}
		taken := slices.Index(t.used[at:at+len(s)], true)
		if taken < 0 {
			*left -= len(s)
			return at
		}
		*left -= taken
	}
	return -1
}

func (t *pdfText) take(at, n int) {
	for i := at; i < at+n; i++ {
		t.used[i] = true
	}
	t.next[t.s[at:at+n]] = at + n
}

// wordsApart: a word may end with a and another begin with b, without a space.
func wordsApart(a, b rune) bool {
	number := func(r rune) bool { return unicode.IsDigit(r) || strings.ContainsRune("+-−±", r) }
	word := func(r rune) bool { return unicode.IsLetter(r) || number(r) }
	return !number(a) && !number(b) && !(word(a) && word(b))
}
